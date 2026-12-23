package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Config struct {
	Listen string `json:"listen"`
	Memcp  struct {
		Endpoint string `json:"endpoint"`
		Token    string `json:"token"`
		Role     string `json:"role"`
	} `json:"memcp"`
	Upstream struct {
		Proto   string `json:"proto"`
		BaseURL string `json:"baseUrl"`
		APIKey  string `json:"apiKey"`
		Model   string `json:"model"`
	} `json:"upstream"`
	Keep     int    `json:"keep"`
	StateDir string `json:"stateDir"`
}

type Server struct {
	cfg Config
	mem *Mem
	up  Upstream
	mu  sync.Mutex
	// 状态先落内存：即使凭证对 <land>/state 没有 w 权限，上下文治理照样生效；
	// memcp 写成功才跨重启。
	states map[string]*State
	// identity 缓存（role 的 inject 块 + land）
	id *Identity
}

func newID(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func main() {
	path := os.Getenv("ZERAGENT_CONFIG")
	if path == "" {
		path = "config.json"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		log.Fatalf("读配置 %s: %v", path, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		log.Fatalf("解析配置: %v", err)
	}
	if cfg.Keep <= 0 {
		cfg.Keep = 10
	}
	s := &Server{
		cfg: cfg, states: map[string]*State{},
		mem: &Mem{Endpoint: cfg.Memcp.Endpoint, Token: cfg.Memcp.Token, Role: cfg.Memcp.Role},
		up: newUpstream(upstreamCfg{
			Proto: cfg.Upstream.Proto, BaseURL: cfg.Upstream.BaseURL,
			APIKey: cfg.Upstream.APIKey, Model: cfg.Upstream.Model,
		}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/responses", s.handleResponses)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/", s.handleUI)
	mux.HandleFunc("/api/sessions", s.handleSessions)
	mux.HandleFunc("/api/sessions/", s.handleSessionDetail)
	addr := cfg.Listen
	if addr == "" {
		addr = "127.0.0.1:18080"
	}
	log.Printf("zeragent listening on %s (upstream %s %s)", addr, cfg.Upstream.Proto, cfg.Upstream.Model)
	log.Fatal(http.ListenAndServe(addr, mux))
}

// ── identity ─────────────────────────────────────────────────────────

func (s *Server) identity(ctx context.Context) *Identity {
	s.mu.Lock()
	if s.id != nil {
		id := s.id
		s.mu.Unlock()
		return id
	}
	s.mu.Unlock()
	// memcp 偶发很慢（升级 / 重建索引期间）：拿不到就当没有，下次再试。
	ictx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	id, err := s.mem.Identity(ictx)
	if err != nil {
		log.Printf("identity 取不到（人格块与落点不可用）: %v", err)
		return &Identity{}
	}
	s.mu.Lock()
	s.id = id
	s.mu.Unlock()
	return id
}

// ── state ────────────────────────────────────────────────────────────
//
// 状态落本地盘（<stateDir>/<sid>.json），不写 memcp：
// 实测 role 对落点只有 rx，write 会 403；而 put 只能往轮次目录写，
// 读回来还要扫目录。状态是热数据，本来就该在本地。

func (s *Server) statePath(sid string) string {
	return filepath.Join(s.stateDir(), sid+".json")
}

func (s *Server) loadState(ctx context.Context, sid string) *State {
	s.mu.Lock()
	if st, ok := s.states[sid]; ok {
		s.mu.Unlock()
		return st
	}
	s.mu.Unlock()
	st := &State{SID: sid, Keep: s.cfg.Keep}
	if b, err := os.ReadFile(s.statePath(sid)); err == nil {
		if err := json.Unmarshal(b, st); err != nil {
			log.Printf("状态解析失败 %s: %v", sid, err)
		} else {
			st.SID = sid
		}
	}
	if st.Keep <= 0 {
		st.Keep = s.cfg.Keep
	}
	s.mu.Lock()
	if s.states == nil {
		s.states = map[string]*State{}
	}
	if len(s.states) > 256 {
		clear(s.states)
	}
	s.states[sid] = st
	s.mu.Unlock()
	return st
}

func (s *Server) saveState(ctx context.Context, st *State) {
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.states == nil {
		s.states = map[string]*State{}
	}
	s.states[st.SID] = st
	s.mu.Unlock()
	p := s.statePath(st.SID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		log.Printf("状态目录建不了 %s: %v", p, err)
		return
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		log.Printf("状态写盘失败 %s: %v", p, err)
	}
}

// ── /v1/responses ────────────────────────────────────────────────────

type respReq struct {
	Model              string          `json:"model"`
	Input              json.RawMessage `json:"input"`
	Instructions       string          `json:"instructions"`
	PreviousResponseID string          `json:"previous_response_id"`
	PromptCacheKey     string          `json:"prompt_cache_key"`
	Tools              []Tool          `json:"tools"`
	Stream             bool            `json:"stream"`
	MaxOutputTokens    int             `json:"max_output_tokens"`
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req respReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	items, err := parseInput(req.Input)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid input: "+err.Error())
		return
	}

	// sid：previous_response_id > prompt_cache_key > session 头 > 新建
	sid := ""
	if req.PreviousResponseID != "" {
		sid = sidOfResponseID(req.PreviousResponseID)
	}
	if sid == "" {
		sid = sanitizeSID(req.PromptCacheKey)
	}
	if sid == "" {
		sid = sanitizeSID(r.Header.Get("session-id"))
	}
	if sid == "" {
		sid = sanitizeSID(r.Header.Get("x-client-request-id"))
	}
	if sid == "" {
		sid = newID("s_")
	}

	ctx := r.Context()
	st := s.loadState(ctx, sid)
	if req.PreviousResponseID != "" && sidOfResponseID(req.PreviousResponseID) == sid {
		st.Items = append(st.Items, items...)
	} else {
		// 下游发的是全量历史（pi 的做法）：以它为准
		st.Items = items
	}

	// 联想注入：条件式，命中才注入。只进这一轮的上下文，不进状态——
	// 否则下次再从状态里读出来，就变成自己喂自己。
	injected := []Item{}
	if q := lastUserText(st.Items); q != "" {
		if rec := s.mem.Recall(ctx, q, 3); rec != "" {
			injected = append(injected, Item{
				Type: "message", Role: "user", ID: newID("msg_"),
				Content: []Part{{Type: "input_text", Text: "<recalled_memories>\n" + rec + "\n</recalled_memories>"}},
			})
		}
	}

	tools := injectTools(req.Tools)
	model := req.Model
	if model == "" {
		model = s.cfg.Upstream.Model
	}

	out, usage, err := s.loop(ctx, st, injected, model, req.Instructions, tools, req.MaxOutputTokens)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}

	// 轮次结束：落盘 + 存状态
	st.Usage.add(usage)
	s.land(ctx, st, usage)
	s.saveState(ctx, st)

	respID := "resp_" + sid + "_" + strconv.Itoa(len(st.Items))
	writeResponse(w, respID, out, usage, req.Stream)
}

func parseInput(raw json.RawMessage) ([]Item, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, `"`) {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, err
		}
		return []Item{{Type: "message", Role: "user", Content: []Part{{Type: "input_text", Text: text}}}}, nil
	}
	var items []Item
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	for i := range items {
		items[i] = items[i].normalize()
	}
	return items, nil
}

func sanitizeSID(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 48 {
		out = out[:48]
	}
	return out
}

func sidOfResponseID(id string) string {
	// resp_<sid>_<n>
	if !strings.HasPrefix(id, "resp_") {
		return ""
	}
	rest := strings.TrimPrefix(id, "resp_")
	i := strings.LastIndex(rest, "_")
	if i <= 0 {
		return ""
	}
	return rest[:i]
}

func lastUserText(items []Item) string {
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Type == "message" && items[i].Role == "user" {
			t := strings.TrimSpace(items[i].text())
			if t != "" && !strings.HasPrefix(t, "<recalled_memories>") {
				return t
			}
		}
	}
	return ""
}

// systemPrompt = 人格块（role inject）+ 工作状态块 + pinned + 下游 instructions。
func (s *Server) systemPrompt(ctx context.Context, st *State, instructions string) string {
	var b strings.Builder
	id := s.identity(ctx)
	for _, blk := range id.Blocks {
		b.WriteString(strings.TrimSpace(blk.Text))
		b.WriteString("\n\n")
	}
	if st.Note != "" {
		b.WriteString("<work_state>\n" + st.Note + "\n</work_state>\n\n")
	}
	for _, p := range st.Pins {
		b.WriteString("<pin>" + p + "</pin>\n")
	}
	if instructions != "" {
		b.WriteString(strings.TrimSpace(instructions))
	}
	return strings.TrimSpace(b.String())
}

func injectTools(tools []Tool) []Tool {
	have := map[string]bool{}
	for _, t := range tools {
		have[t.Name] = true
	}
	if !have["mem"] {
		tools = append(tools, Tool{
			Type: "function", Name: "mem",
			Description: "This agent's persistent memory. One line of DSL: recall <text> | read <addr> | put [<tree>] $TEXT | log [N] | grep ... . Pass content through vars/args and reference it with $NAME.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"},"vars":{"type":"object"},"args":{"type":"array","items":{"type":"string"}}},"required":["cmd"]}`),
		})
	}
	if !have["agent"] {
		tools = append(tools, Tool{
			Type: "function", Name: "agent",
			Description: "Configure your own context. Commands: ctx keep <N> (recent turns to keep) | ctx drop <N> (drop N most recent turns) | ctx note <text> (write/replace the work-state block) | ctx pin <text> (add to the pinned layer) | ctx show (print the current context layout).",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}`),
		})
	}
	return tools
}

// loop 调模型，展开 mem / agent 两个内部工具，直到响应里没有内部调用。
// 返回值就是给下游的 output：文本 + 需要下游执行的外部 tool_call。
func (s *Server) loop(ctx context.Context, st *State, injected []Item, model, instructions string, tools []Tool, maxOut int) ([]Item, Usage, error) {
	var total Usage
	work := append([]Item{}, st.Items...)

	for i := 0; i < 8; i++ {
		// system 每轮重建：agent 工具可以改 note / pin / keep。
		sys := s.systemPrompt(ctx, st, instructions)
		body, extra := hoistSystem(trim(work, st.Keep))
		// 联想注入只活在这一轮：不进 st.Items，否则下次又从状态里读出来，
		// 变成自己喂自己。
		body = append(body, injected...)
		if extra != "" {
			sys = strings.TrimSpace(sys + "\n\n" + extra)
		}
		resp, err := s.up.Complete(ctx, &ChapReq{
			Model: model, System: sys, Items: body, Tools: tools, MaxOut: maxOut,
		})
		if err != nil {
			return nil, total, err
		}
		total.add(resp.Usage)

		var out []Item
		if resp.Text != "" {
			out = append(out, Item{
				Type: "message", Role: "assistant", ID: newID("msg_"),
				Content: []Part{{Type: "output_text", Text: resp.Text}},
			})
		}
		var internal, external []Item
		for _, c := range resp.Calls {
			if c.Name == "mem" || c.Name == "agent" {
				internal = append(internal, c)
			} else {
				external = append(external, c)
			}
		}
		out = append(out, resp.Calls...)
		work = append(work, out...)

		if len(internal) > 0 {
			// 内部调用自己展开，下游看不见它们。
			for _, c := range internal {
				work = append(work, Item{
					Type: "function_call_output", CallID: c.CallID,
					Output: s.runInternal(ctx, st, c),
				})
			}
		}
		if len(external) > 0 {
			// 交下游执行：只报它自己能跑的那些（文本 + 外部调用）。
			st.Items = work
			return append(append([]Item{}, textOnly(out)...), external...), total, nil
		}
		if len(internal) == 0 {
			// 轮次到底。
			st.Items = work
			return out, total, nil
		}
	}
	return nil, total, fmt.Errorf("内部工具调用超过 8 轮")
}

func textOnly(items []Item) []Item {
	var out []Item
	for _, it := range items {
		if it.Type == "message" {
			out = append(out, it)
		}
	}
	return out
}

// hoistSystem 把 items 里的 system / developer 消息抬出来。
func hoistSystem(items []Item) ([]Item, string) {
	var out []Item
	var sys []string
	for _, it := range items {
		if it.Type == "message" && (it.Role == "system" || it.Role == "developer") {
			sys = append(sys, strings.TrimSpace(it.text()))
			continue
		}
		out = append(out, it)
	}
	return out, strings.Join(sys, "\n\n")
}

// trim 按 keep 保留最近 N 个轮次（一轮 = 一条 user 消息起到下一条 user 消息前）。
// 固定层（system）不进 items，所以裁掉的就是旧对话。
func trim(items []Item, keep int) []Item {
	if keep <= 0 {
		return items
	}
	// 从后往前数 user 消息
	seen := 0
	cut := 0
	for i := len(items) - 1; i >= 0; i-- {
		if items[i].Type == "message" && items[i].Role == "user" {
			seen++
			if seen == keep {
				cut = i
				break
			}
		}
	}
	if cut == 0 {
		return items
	}
	return items[cut:]
}

// runInternal 执行 mem / agent 工具，返回给模型的文本结果。
func (s *Server) runInternal(ctx context.Context, st *State, call Item) string {
	var args struct {
		Cmd  string          `json:"cmd"`
		Vars map[string]any  `json:"vars"`
		Args json.RawMessage `json:"args"`
	}
	if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
		return "error: bad arguments: " + err.Error()
	}
	if call.Name == "mem" {
		out, err := s.mem.call(ctx, args.Cmd, args.Vars, decodeArgs(args.Args))
		if err != nil {
			return "error: " + err.Error()
		}
		return out
	}
	return s.runAgentCmd(st, args.Cmd)
}

// decodeArgs 把模型传的 args 转成 []string（位置）或 map[string]string（具名）。
// 不认识的形状当没传：memcp 自己会报「传了没人用」。
func decodeArgs(raw json.RawMessage) any {
	trimmed := strings.TrimSpace(string(raw))
	switch {
	case trimmed == "" || trimmed == "null":
		return nil
	case strings.HasPrefix(trimmed, "["):
		var list []string
		if json.Unmarshal(raw, &list) == nil {
			return list
		}
	case strings.HasPrefix(trimmed, "{"):
		var obj map[string]string
		if json.Unmarshal(raw, &obj) == nil {
			return obj
		}
	}
	return nil
}

func (s *Server) runAgentCmd(st *State, cmd string) string {
	f := strings.Fields(cmd)
	if len(f) == 0 {
		return "error: empty cmd"
	}
	if f[0] == "ctx" {
		f = f[1:]
	}
	if len(f) == 0 {
		return "error: ctx needs a subcommand (keep|drop|note|pin|show)"
	}
	switch f[0] {
	case "keep":
		n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(cmd, "ctx keep")))
		if err != nil || n < 1 {
			return "error: keep needs a positive integer"
		}
		st.Keep = n
		return fmt.Sprintf("ok: keep %d turns", n)
	case "drop":
		n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(cmd, "ctx drop")))
		if err != nil || n < 1 {
			return "error: drop needs a positive integer"
		}
		st.Keep = max(1, countTurns(st.Items)-n)
		return fmt.Sprintf("ok: keep %d turns (dropped %d most recent)", st.Keep, n)
	case "note":
		body := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(cmd, "ctx"), "note"))
		if body == "" {
			return "error: note needs text"
		}
		st.Note = body
		return "ok: work state updated"
	case "pin":
		body := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(cmd, "ctx"), "pin"))
		if body == "" {
			return "error: pin needs text"
		}
		st.Pins = append(st.Pins, body)
		return fmt.Sprintf("ok: pinned (%d total)", len(st.Pins))
	case "show":
		return fmt.Sprintf("keep=%d note=%q pins=%d items=%d turns=%d",
			st.Keep, st.Note, len(st.Pins), len(st.Items), countTurns(st.Items))
	}
	return "error: unknown ctx subcommand " + f[0]
}

func countTurns(items []Item) int {
	n := 0
	for _, it := range items {
		if it.Type == "message" && it.Role == "user" {
			n++
		}
	}
	return n
}

// land 把这一轮落盘到 memcp：q.md / a.md / usage.json。
// usage.json 里 input/cached/output 是**本轮**，total 是会话累计。
func (s *Server) land(ctx context.Context, st *State, turn Usage) {
	land := s.identity(ctx).Land
	if land == "" {
		return
	}
	// land 形如 proj@branch[:tree]
	branch, path := land, ""
	if i := strings.Index(land, ":"); i >= 0 {
		branch, path = land[:i], land[i+1:]
	}
	q := lastUserText(st.Items)
	a := ""
	for i := len(st.Items) - 1; i >= 0; i-- {
		it := st.Items[i]
		if it.Type == "message" && it.Role == "assistant" {
			a = strings.TrimSpace(it.text())
			break
		}
	}
	if a == "" {
		return
	}
	usageJSON, _ := json.Marshal(map[string]any{
		"at": time.Now().UTC().Format(time.RFC3339), "model": s.cfg.Upstream.Model,
		"input": turn.Input, "cached": turn.Cached, "output": turn.Output,
		"total": map[string]any{
			"input": st.Usage.Input, "cached": st.Usage.Cached, "output": st.Usage.Output,
		},
	})
	at := time.Now().Format(time.RFC3339)
	// 落盘异步：memcp 慢时不能把答案卡在门口。
	go func() {
		lctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := s.mem.PutRound(lctx, branch, path, at, q, a, map[string]string{"usage.json": string(usageJSON)}); err != nil {
			log.Printf("落盘失败: %v", err)
		}
	}()
}

// ── 响应 ─────────────────────────────────────────────────────────────

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": "invalid_request_error"},
	})
}

func writeResponse(w http.ResponseWriter, id string, out []Item, usage Usage, stream bool) {
	output := make([]map[string]any, 0, len(out))
	for _, it := range out {
		output = append(output, itemJSON(it))
	}
	respObj := map[string]any{
		"id": id, "object": "response", "status": "completed", "output": output,
		"usage": map[string]any{
			"input_tokens": usage.Input, "output_tokens": usage.Output,
			"total_tokens":         usage.Input + usage.Output,
			"input_tokens_details": map[string]any{"cached_tokens": usage.Cached},
		},
	}
	if !stream {
		w.Header().Set("content-type", "application/json")
		json.NewEncoder(w).Encode(respObj)
		return
	}
	w.Header().Set("content-type", "text/event-stream")
	w.Header().Set("cache-control", "no-cache")
	flusher, _ := w.(http.Flusher)
	emit := func(event string, payload map[string]any) {
		b, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	emit("response.created", map[string]any{"type": "response.created", "response": map[string]any{"id": id, "status": "in_progress", "output": []any{}}})
	for i, it := range out {
		item := itemJSON(it)
		emit("response.output_item.added", map[string]any{"type": "response.output_item.added", "output_index": i, "item": item})
		switch it.Type {
		case "message":
			emit("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "output_index": i, "delta": it.text()})
		case "function_call":
			emit("response.function_call_arguments.delta", map[string]any{"type": "response.function_call_arguments.delta", "output_index": i, "delta": it.Arguments})
		}
		emit("response.output_item.done", map[string]any{"type": "response.output_item.done", "output_index": i, "item": item})
	}
	emit("response.completed", map[string]any{"type": "response.completed", "response": respObj})
}

func itemJSON(it Item) map[string]any {
	switch it.Type {
	case "message":
		content := make([]map[string]any, 0, len(it.Content))
		for _, p := range it.Content {
			content = append(content, map[string]any{"type": "output_text", "text": p.Text, "annotations": []any{}})
		}
		return map[string]any{
			"type": "message", "id": it.ID, "role": "assistant", "status": "completed", "content": content,
		}
	case "function_call":
		return map[string]any{
			"type": "function_call", "id": it.ID, "call_id": it.CallID,
			"name": it.Name, "arguments": it.Arguments, "status": "completed",
		}
	}
	return map[string]any{"type": it.Type}
}
