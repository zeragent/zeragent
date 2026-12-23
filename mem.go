package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// Mem 是 zero-memcp 的 MCP 客户端（http 传输，一个工具 mem + 动词空间）。
type Mem struct {
	Endpoint string
	Token    string
	Role     string // X-Memcp-Role：调用时声明的收窄档案
	Client   *http.Client
}

func (m *Mem) call(ctx context.Context, cmd string, vars map[string]any, args any) (string, error) {
	arguments := map[string]any{"cmd": cmd}
	if len(vars) > 0 {
		arguments["vars"] = vars
	}
	switch a := args.(type) {
	case []string:
		if len(a) > 0 {
			arguments["args"] = a
		}
	case map[string]string:
		if len(a) > 0 {
			arguments["args"] = a
		}
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "mem", "arguments": arguments},
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.Endpoint+"/mcp", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("content-type", "application/json")
	if m.Token != "" {
		req.Header.Set("Authorization", "Bearer "+m.Token)
	}
	if m.Role != "" {
		req.Header.Set("X-Memcp-Role", m.Role)
	}
	resp, err := m.httpClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return "", fmt.Errorf("memcp 凭证被拒 (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("memcp HTTP %d", resp.StatusCode)
	}
	var out struct {
		Error  *struct{ Message string } `json:"error"`
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	if out.Error != nil {
		return "", errors.New(out.Error.Message)
	}
	if out.Result == nil {
		return "", errors.New("memcp: 空响应")
	}
	text := ""
	if len(out.Result.Content) > 0 {
		text = out.Result.Content[0].Text
	}
	if out.Result.IsError {
		return "", errors.New(text)
	}
	return text, nil
}

func (m *Mem) httpClient() *http.Client {
	if m.Client != nil {
		return m.Client
	}
	return http.DefaultClient
}

// Recall 做一次联想查询，返回注入文本（没命中给空串）。
// 条件式：命中才注入；任何失败都当没命中（少一次联想不阻断会话）。
func (m *Mem) Recall(ctx context.Context, q string, limit int) string {
	ctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	out, err := m.call(ctx, "recall $Q", map[string]any{"Q": q}, nil)
	if err != nil {
		return ""
	}
	out = strings.TrimSpace(out)
	if out == "" || strings.HasPrefix(out, "no matches") {
		return ""
	}
	if limit > 0 {
		lines := strings.Split(out, "\n")
		if len(lines) > limit {
			out = strings.Join(lines[:limit], "\n")
		}
	}
	return out
}

// Read 读一个地址的正文（--bare：不带溯源行）。
func (m *Mem) Read(ctx context.Context, addr string) (string, error) {
	return m.call(ctx, "read $A --bare", map[string]any{"A": addr}, nil)
}

// PutRound 一次写完一轮：q.md / a.md / usage.json。
func (m *Mem) PutRound(ctx context.Context, branch, path, at, q, a string, pieces map[string]string) (string, error) {
	all := map[string]string{}
	if q != "" {
		all["q.md"] = q
	}
	if a != "" {
		all["a.md"] = a
	}
	for k, v := range pieces {
		all[k] = v
	}
	if len(all) == 0 {
		return "", errors.New("putRound: 空轮次")
	}
	head := "put"
	if path != "" {
		head += " " + strings.Trim(path, "/") + "/"
	}
	head += " --branch " + branch + " --at " + at
	// 整表走 args（对象形）：服务端 TakeFrame 把表本身当 payload，
	// cmd 里不写引用，片名与正文都不进语法。走 vars 会被判「传了没人用」。
	return m.call(ctx, head, nil, all)
}

// Write 写到精确路径（状态文件用；需要 w 权限）。
func (m *Mem) Write(ctx context.Context, addr, content string) error {
	_, err := m.call(ctx, "write $ADDR -- $TEXT", map[string]any{"ADDR": addr, "TEXT": content}, nil)
	return err
}

// identity 是 GET /identity 的返回：人格块（role 的 --inject）、land（落点）、roles。
type Identity struct {
	Blocks []struct {
		Addr string `json:"addr"`
		Text string `json:"text"`
	} `json:"blocks"`
	Inject bool     `json:"inject"`
	Land   string   `json:"land"`
	Roles  []string `json:"roles"`
}

func (m *Mem) Identity(ctx context.Context) (*Identity, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.Endpoint+"/identity", nil)
	if err != nil {
		return nil, err
	}
	if m.Token != "" {
		req.Header.Set("Authorization", "Bearer "+m.Token)
	}
	if m.Role != "" {
		req.Header.Set("X-Memcp-Role", m.Role)
	}
	resp, err := m.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("identity HTTP %d", resp.StatusCode)
	}
	var id Identity
	if err := json.NewDecoder(resp.Body).Decode(&id); err != nil {
		return nil, err
	}
	return &id, nil
}
