# zeragent 设计（v2）

> 状态：**v1 已实现**（`main.go` / `mem.go` / `types.go` / `upstream.go` / `webui.go`，Go 纯标准库）。使用方法见 [README.md](README.md)。
> 来源：12-22 草案 + 12-23 修订（下游是普通 agent、上下文全归 zeragent、压缩改驱逐、账本 usage.json）。

## 0. 命名与叙事

zeragent = zero + agent。与 zerogent 只差一个字母，全库统一 `zeragent`。

**产品叙事**：卖的是「**有治理的云端记忆**」。记忆存储不是 zeragent 做的（zero-memcp 做），
zeragent 的增量是**治理**：人格、联想注入、落盘、上下文、状态——都长在 zeragent 里。

## 1. 定位与边界

**是什么**：LLM 网关（对外 OpenAI Responses 单口）+ 上下文与记忆治理 + 一张 MCP 脸。

**下游是普通 agent**（pi / dsh 这类），不是非智能执行体：
- 下游把 `base_url` 指向 zeragent，在它眼里 zeragent 就是 LLM；
- 下游只是**前端**：有工具、有砂箱、有循环，但**不持有上下文**，只发
  `previous_response_id` + 新消息；
- 上下文、状态、记忆全部由 zeragent 管。

**接口契约**：
- 对外只有一种协议：**OpenAI Responses**（有状态，`previous_response_id`）；
- 对内只有一种上游：**ai-gateway 的 Chat Completions**；
- 两者之间那一步 = 上下文构造（§3），不是一层独立适配器；
- 下游 / APP / 宿主连的都是同一个口，不必知道 zeragent 内部连了什么。

**不是什么**：不是 DSH 复刻；没有 plugin API、没有子 agent、没有技能目录注入、没有渠道适配器
（渠道事件进的是下游 agent 的会话）。

## 2. 一条请求的生命周期

```
下游 agent（base_url 指向 zeragent）
  │ Responses 请求：previous_response_id + 新消息 + 下游自己的 tools
  ▼
zeragent
  1. 取状态（sid ← previous_response_id / prompt_cache_key / session 头；存本地 `state/<sid>.json`）
  2. 组装上下文：固定层 + 近期轮次 + 联想注入（条件式）
  3. 转发上游模型（tools 里额外注入 mem 与 agent 两个工具）
  4. 看响应：
     ├─ tool_call = mem   → 自己展开（调 zero-memcp）→ 步骤 3 继续
     ├─ tool_call = agent → 自己展开（ctx 指令）→ 步骤 3 继续
     ├─ tool_call = 其他  → 原样返回下游执行；下游下次请求带结果回来
     └─ 无 tool_call     → 轮次结束
  5. 轮次结束：落盘（q.md / a.md / usage.json）→ 存状态 → 返回答案
```

**主循环由下游触发**（下游每次请求进来），zeragent 内部的循环只用来展开自己的两个工具。

## 3. 上下文构造（= 格式转换）

**只有一步，没有独立的「转换层」**：把状态（Responses 形状）拼成上游请求，
就是上下文构造。入向收 Responses（有状态，`previous_response_id`）、
出向按配置发 OpenAI 兼容 / Anthropic / Responses 三种之一，中间那一步 = 组装。

组装器干的事：

```
固定层（人格 role inject + 工作状态块 + pinned + 下游 instructions）
  + 近期轮次（keep N）+ 联想注入（条件式，仅本轮，不进状态）
  + 下游 tools + 注入的 mem / agent 两个工具
  → 上游请求
```

回流：上游响应 → Responses 响应给下游（同一层的事，
新增 tool_call 追加进轮次，usage 进账本）。流式按 Responses 事件发
（created / output_item.added / delta / output_item.done / completed），
pi 的 `processResponsesStream` 只吃这几个。

**上下文全归 zeragent**：状态 = 对话记录，**存本地磁盘** `state/<sid>.json`。

> 实测修正：原设计写「状态存进 zero-memcp（自动落盘，`x` cap）」，但实际 role
> （如 `zero-chat`）对落点只有 `rx`：`put` 能成功、`write <land>/state/x.json` 报 403。
> 状态是热数据、又要按 sid 随机读写，放本地本来就对。memcp 只存记忆。

**驱逐代替压缩**：
- memcp 里全量可 recall，**理论上全丢都可以**；留着近期轮次只是为了不花轮次去 recall；
- 不做摘要、不做对话内容压缩、不做 token 估算、没有 0.7 阈值；
- 多模态重资源直接走三级缓存（摘要 / 详情 / 原始本体），不进上下文。

**模型自己定制上下文**——用 `agent()` MCP 工具（唯一的 ctx 指令入口）：

```
agent ctx keep 10        近期保留 10 轮
agent ctx drop 3         提前丢最近 3 轮
agent ctx note <文本>    写/改工作状态块
agent ctx pin <文本>     固定层加一条
agent ctx show           看当前上下文布局
```

**工作状态块**（当前目标 / 刚做完什么 / 下一步）：模型自己从近期轮次里提炼，
写在固定层；驱逐时保留，下一轮直接续上。这是后续要着重设计的部分。

**固定层**：人格（role inject）+ 工作状态块 + pinned。稳定前缀，cache 友好。

## 4. 记忆治理（zero-memcp）

- **存储归 memcp，治理归 zeragent**。memcp 对 Agent 侧只提供一个接口（`mem()` 一个工具 + 动词）。
- **人格 = zero-memcp 的 role / personas 配置**：
  - 哪些文件夹可读（r）/ 可写（w）/ 可自动落盘（x），由 role 的 cap 与挂载表决定；
  - `--inject` 点名的文件夹进系统提示（固定层）；
  - 落点（recordScope / `--land`）由 personas 配置。
  - zeragent 只读这份配置，不发明新的人格概念。
- **联想注入**：pre-step，每问题一次，命中才注入；问题哈希去重，300ms 超时，失败放行。
- **落盘**：turn-stopping，响应无 tool_calls 即结束；q 取最后一条真实用户消息
  （跳过自注入，需标记）；答全文哈希去重；piece 表一次 put。
- **账本**：每轮一片 `usage.json`，英文 JSON，机读：

```json
{"at":"2026-12-23T10:26:00Z","model":"deepseek-chat","input":12000,"cached":9000,"output":400,"total":{"input":350000,"cached":260000,"output":12000}}
```

  `input` 含 `cached`（未缓存 = input − cached）；`total` 是会话累计，读最后一个就知道总数。

## 5. LLM 网关

- 语言：**Go**（纯标准库，不 import 任何东西）。
- 对外：**OpenAI Responses 单口**，有状态（状态存本地，见 §3）。
- 上游：**三个出向适配器，都直接发 HTTP**（`proto`: `openai` | `anthropic` | `responses`）：
  - OpenAI 兼容（默认）：`base_url + key + model` → `POST /v1/chat/completions`。
    DeepSeek / Qwen / Moonshot / vLLM / Ollama / 网关……全部走这一个，换家只改 `base_url`。
  - Anthropic 原生：`POST /v1/messages`（system 提顶层、content 转块数组、
    `tool_result` 包进 user、tools 转 `input_schema`、
    `cache_read_input_tokens` 进账本）。
  - OpenAI Responses：`POST /v1/responses`（内部形状本来就是 Responses，只组装不翻译）。
    必须——`api.kimi.com/coding/v1` 这类只给 Responses 的上游。
  - Gemini 不做：需要时在网关层。
- 入向 Responses → 上游请求的翻译就是 §3 那一步（上下文构造）。
- **不 import ai-gateway**：它整套嵌进来 41 MB / 677 包（aws-sdk、sqlite、grpc、prometheus、otel），
  只作参考手册：字段映射看 `providers/capabilities/matrix.go`，Anthropic 翻译看
  `providers/core/anthropicwire/`，usage 提取看 `newResponsesUsageReader`。
- 上游无状态：zeragent 每轮自己发全量，状态只存本地。
- 概念底线：API 不是聊天是「递剧本」——每次把整份对话递给模型接着写，剧本由 zeragent 维护。

## 6. MCP 脸

zeragent 的 MCP 脸 = **一个工具 `agent`**（形状对齐 memcp 的 `mem`：一个工具 + 动词空间），
里面是 ctx 指令（§3）。模型用它改自己的上下文；抽屉档宿主也可以用它。

`mem` 不经过 zeragent：下游 / 宿主直接挂 zero-memcp 的 MCP。

## 7. 两层拓扑

```
      下游 agent（pi / dsh）· 宿主 APP
           │ Responses（base_url）
           ▼
  ┌────────────── zeragent（大脑）──────────────┐
  │ Responses 入 · 上下文构造 · 记忆治理         │
  │ 状态 · 人格(role) · 账本 · MCP 脸   (Go)    │
  └───────┬──────────────────────┬─────────────┘
          │ mem()                │ 出向：OpenAI 兼容 / Anthropic / Responses
     zero-memcp（记忆）          上游模型（或中转网关）
```

## 8. v1 范围

含：Responses 入口（有状态）+ `mem`/`agent` 工具注入与内部展开 + 上下文构造
（固定层 + 近期轮次 + 联想 + 三个出向适配器）+ 落盘（q/a/usage.json）
+ 状态存本地 + Go 纯标准库（`go.mod` 零依赖）。

不做：GUI、子 agent / 委派、技能路由器、多租户、渠道适配器、对话内容摘要、
token 估算 / 阈值、MCP 之外的对外协议、Gemini 出向、上游流式（出向非流式，入向 SSE 由 zeragent 自己发）。

### 实测记下的坑（实现时踩到的）

- **`x` ≠ `w`**：`put` 靠 `x`（自动落盘，路径服务端定），`write <addr>` 靠 `w`（自定路径）。
  角色对落点只给 `rx` 时 `put` 能成、`write` 403——写状态文件属于后者。
- **`put` 整表只能走 `args`（对象形）**，不能走 `vars`：服务端 `TakeFrame` 把表本身当 payload，
  走 `vars` 会因「传了没人用」被拒。
- **memcp 偶尔会很慢**（升级 / 语义层重建期间）：identity 3s、落盘异步，不卡答案。
- **downstream 的 system 放在 items 里**（pi 那样），`content` 可能是字符串而非部件数组：
  两种情况都要抬到顶层 system，否则 Anthropic / Responses 上游当它是一句 user 文本。
- **联想注入只活在这一轮**：不能写回状态，否则下次从状态里读出来就是自己喂自己。
- **内部调用不能怼给下游**：`mem`/`agent` 的 tool_call 自己展开，只把文本 + 外部 tool_call 返回去。

## 9. 待拍板

1. 工作状态块的具体设计（写多长、何时覆盖、是否带时间戳）。

已定：v1 起在自己设备（只要能连上 memcp）；语言 Go（纯标准库）；
上游三个适配器（OpenAI 兼容 + Anthropic 原生 + Responses），不 import ai-gateway；
状态存本地磁盘（`<stateDir>/<sid>.json`）。
