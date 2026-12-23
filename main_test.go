package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 一个假的 OpenAI 兼容上游：第一轮要求调 mem，第二轮给文本。
func TestResponsesBridge(t *testing.T) {
	turn := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn++
		if turn == 1 {
			w.Write([]byte(`{"choices":[{"message":{"content":"","tool_calls":[{"id":"c1","type":"function","function":{"name":"mem","arguments":"{\"cmd\":\"recall x\"}"}}]}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"prompt_tokens_details":{"cached_tokens":4}}}`))
			return
		}
		w.Write([]byte(`{"choices":[{"message":{"content":"done"}}],"usage":{"prompt_tokens":20,"completion_tokens":3}}`))
	}))
	defer up.Close()

	mem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/identity" {
			w.Write([]byte(`{"blocks":[],"land":"","roles":[]}`))
			return
		}
		var req struct {
			Params struct {
				Arguments struct {
					Cmd string `json:"cmd"`
				} `json:"arguments"`
			} `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		out := "no matches"
		if strings.HasPrefix(req.Params.Arguments.Cmd, "read") {
			out = `{"sid":"s1","items":[]}`
		}
		json.NewEncoder(w).Encode(map[string]any{
			"result": map[string]any{"content": []map[string]string{{"text": out}}},
		})
	}))
	defer mem.Close()

	s := &Server{
		cfg: Config{Keep: 10},
		mem: &Mem{Endpoint: mem.URL},
		up:  newUpstream(upstreamCfg{Proto: "openai", BaseURL: up.URL, Model: "m"}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/responses", s.handleResponses)
	gw := httptest.NewServer(mux)
	defer gw.Close()

	resp, err := http.Post(gw.URL+"/v1/responses", "application/json",
		strings.NewReader(`{"model":"m","stream":true,"input":"hi","prompt_cache_key":"sess1"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		body.Write(buf[:n])
		if err != nil {
			break
		}
	}
	got := body.String()
	if !strings.Contains(got, "response.completed") {
		t.Fatalf("没有终止事件: %s", got)
	}
	if !strings.Contains(got, "done") {
		t.Fatalf("没有最终文本: %s", got)
	}
	// 第一轮 usage 的 cached 被累加进来
	if !strings.Contains(got, `"cached_tokens":4`) {
		t.Fatalf("usage 丢了 cached: %s", got)
	}
}

func TestWebUI(t *testing.T) {
	dir := t.TempDir()
	s := &Server{cfg: Config{Keep: 5, StateDir: dir}}
	s.saveState(context.Background(), &State{
		SID: "s1", Keep: 5, Note: "doing x",
		Items: []Item{{Type: "message", Role: "user", Content: []Part{{Type: "input_text", Text: "hi"}}}},
		Usage: Usage{Input: 10, Cached: 4, Output: 2},
	})
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleUI)
	mux.HandleFunc("/api/sessions", s.handleSessions)
	mux.HandleFunc("/api/sessions/", s.handleSessionDetail)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	body, err := http.Get(srv.URL + "/api/sessions")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Body.Close()
	var rows []sessionRow
	if err := json.NewDecoder(body.Body).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].SID != "s1" || rows[0].Turns != 1 || rows[0].Usage.Cached != 4 {
		t.Fatalf("会话列表不对: %+v", rows)
	}
	detail, err := http.Get(srv.URL + "/api/sessions/s1")
	if err != nil {
		t.Fatal(err)
	}
	defer detail.Body.Close()
	if detail.StatusCode != 200 {
		t.Fatalf("详情 HTTP %d", detail.StatusCode)
	}
	page, _ := http.Get(srv.URL + "/")
	if page.StatusCode != 200 {
		t.Fatalf("页面 HTTP %d", page.StatusCode)
	}
	page.Body.Close()
}

func TestTrim(t *testing.T) {
	items := []Item{
		{Type: "message", Role: "user"}, {Type: "message", Role: "assistant"},
		{Type: "message", Role: "user"}, {Type: "message", Role: "assistant"},
		{Type: "message", Role: "user"},
	}
	if got := trim(items, 2); len(got) != 3 {
		t.Fatalf("keep 2 应保留最后两轮共 3 项，得到 %d", len(got))
	}
	if got := trim(items, 99); len(got) != 5 {
		t.Fatalf("keep 大于轮数时应原样返回，得到 %d", len(got))
	}
}
