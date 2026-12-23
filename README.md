# zeragent

有治理的记忆网关。下游 agent（pi / dsh / 任何说 OpenAI Responses 的客户端）把 `base_url`
指向它，它负责：

- **人格**：zero-memcp 的 role `--inject` 块进系统提示（固定层）
- **上下文**：近期 N 轮 + 条件式联想注入 + 工作状态块 + pinned；轮次由它自己裁
- **记忆**：模型可直接调 `mem` 工具（zeragent 内部展开，下游看不见）
- **上下文治理**：模型可调 `agent ctx ...` 改自己的上下文布局
- **落盘**：每轮结束 `q.md` / `a.md` / `usage.json` 一次 `put` 进 zero-memcp
- **账本**：`usage.json` 记本轮与累计 token

存储归 zero-memcp，治理归 zeragent。

Go，纯标准库，零依赖。

## 跑起来

```
go build -o zeragent .
cp config.example.json config.json   # 改成你的配置
ZERAGENT_CONFIG=config.json ./zeragent
```

默认监听 `127.0.0.1:18080`。打开 <http://127.0.0.1:18080/> 是 WebUI。

### 配置

```json
{
  "listen": "127.0.0.1:18080",
  "memcp":   { "endpoint": "http://127.0.0.1:1729", "token": "<JWT>", "role": "zero-chat" },
  "upstream": { "proto": "openai", "baseUrl": "https://api.example.com/v1", "apiKey": "", "model": "gpt-5" },
  "keep": 10,
  "stateDir": "state"
}
```

| 字段 | 含义 |
|---|---|
| `memcp.endpoint` | zero-memcp 地址 |
| `memcp.token` | 凭证 JWT（`~/.zero-memcp.toml` 的 `[tokens]` 里那张） |
| `memcp.role` | `X-Memcp-Role`，决定人格注入块与落点（`--inject` / `--land`）；留空 = 用凭证的挂载表 |
| `upstream.proto` | `openai`（chat/completions）\| `anthropic`（/v1/messages）\| `responses`（/v1/responses） |
| `upstream.baseUrl` | 上游根地址（不含 `/chat/completions` 等路径；`anthropic` 会自动拼 `/messages`） |
| `upstream.model` | 默认模型；下游请求里带了 `model` 就用下游的 |
| `keep` | 上下文保留最近几轮对话（默认 10） |
| `stateDir` | 会话状态目录（默认 `state`） |

## 接下游

以 pi 为例，在 `~/.pi/agent/models.json` 加一个 provider：

```json
{
  "providers": {
    "zeragent": {
      "api": "openai-responses",
      "baseUrl": "http://127.0.0.1:18080/v1",
      "apiKey": "not-needed",
      "models": [{ "id": "gpt-5", "contextWindow": 200000 }]
    }
  }
}
```

然后把 pi 的模型切到 `zeragent/gpt-5`。pi 的 `api: openai-responses` 走的就是
`POST /v1/responses`，和 zeragent 的入口对齐。

### 入口

`POST /v1/responses`（OpenAI Responses 协议）

- `input`：字符串或 item 数组（`message` / `function_call` / `function_call_output`）
- `previous_response_id`：上一轮的 response id，带它就接着那份状态说话
- **不带 `previous_response_id` 时以下游发的全量历史为准**（pi 的做法：`store: false`，每轮发全量）
- `prompt_cache_key` / `session-id` / `x-client-request-id` 头 → 会话 id
- `stream: true` 走 SSE（`response.created` / `output_item.added` / `output_text.delta` /
  `output_item.done` / `completed`），`stream: false` 走整包 JSON
- `tools`：下游自己的工具，原样转发；zeragent 另注入 `mem` 与 `agent` 两个

### 两个注入的工具

```
mem    cmd + vars + args  → 直接透给 zero-memcp 的 mem 工具（同一套动词）
       recall <text> / read <addr> / put <tree> --as q.md $TEXT / grep / log / ls …
agent  cmd                → 改自己的上下文
       ctx keep <N>       近期保留 N 轮
       ctx drop <N>       再丢 N 轮（把 keep 调小）
       ctx note <text>    写/覆盖工作状态块
       ctx pin <text>     固定层加一条
       ctx show           看当前布局
```

两者的 tool_call 都由 zeragent 自己展开，**只有下游自己的工具的 tool_call 会返回给下游**。

## WebUI

<http://127.0.0.1:18080/>

- 会话列表：sid / 轮数 / keep / items / usage（in / cached / out）/ note / 更新时间
- 点进去看上下文布局：工作状态块、pinned、以及 `items` 里每一条（user / assistant /
  function_call / function_call_output）
- JSON 接口：`GET /api/sessions`、`GET /api/sessions/<sid>`

## 状态与落盘

- **状态**：`<stateDir>/<sid>.json`（本地磁盘）。会话热数据，按 sid 随机读写。
  不写 memcp——`put` 靠 `x`（自动落盘、路径服务端定），`write <addr>` 靠 `w`（自定路径），
  角色对落点常常只给 `rx`。
- **落盘**：每轮结束向 zero-memcp `put` 一片表
  `{q.md, a.md, usage.json}`，`--branch <land 的 proj@branch>`，`--at <时刻>`。
  `usage.json`：

```json
{"at":"2026-12-23T10:26:00Z","model":"gpt-5","input":12000,"cached":9000,"output":400,
 "total":{"input":350000,"cached":260000,"output":12000}}
```

  `input` 含 `cached`（未缓存 = input − cached）；`total` 是会话累计。

## 开发

```
go test ./...     # 假上游 + 假 memcp 的端到端测试
go vet ./...
```

`DESIGN.md` 是设计与实现决策记录（含实测踩到的坑）。

## 许可

MIT，见 [LICENSE](LICENSE)。
