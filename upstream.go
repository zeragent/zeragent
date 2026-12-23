package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Upstream 是出向模型适配器：吃内部规范格式（Responses 语义），吐同一份。
// 三个实现：OpenAI 兼容（chat/completions）、Anthropic（/v1/messages）、
// OpenAI Responses（/v1/responses）。Gemini 不做——需要时在网关层。
type Upstream interface {
	Complete(ctx context.Context, req *ChapReq) (*ChapResp, error)
}

type ChapReq struct {
	Model  string
	System string
	Items  []Item
	Tools  []Tool
	MaxOut int
}

type ChapResp struct {
	Text  string
	Calls []Item // function_call items
	Usage Usage
}

type upstreamCfg struct {
	Proto   string // openai | anthropic | responses
	BaseURL string
	APIKey  string
	Model   string
	Client  *http.Client
}

func newUpstream(c upstreamCfg) Upstream {
	if c.Client == nil {
		c.Client = http.DefaultClient
	}
	switch c.Proto {
	case "anthropic":
		return &anthropicUp{c: c}
	case "responses":
		return &responsesUp{c: c}
	default:
		return &openaiUp{c: c}
	}
}

func postJSON(ctx context.Context, c *http.Client, url string, headers map[string]string, body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		var buf bytes.Buffer
		buf.ReadFrom(resp.Body)
		return nil, fmt.Errorf("%s %d: %s", url, resp.StatusCode, strings.TrimSpace(buf.String()))
	}
	return resp, nil
}

// ── OpenAI 兼容（chat/completions）───────────────────────────────────

type openaiUp struct{ c upstreamCfg }

func (u *openaiUp) Complete(ctx context.Context, req *ChapReq) (*ChapResp, error) {
	msgs := []map[string]any{}
	if req.System != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": req.System})
	}
	for _, it := range req.Items {
		switch it.Type {
		case "message":
			role := it.Role
			if role == "developer" {
				role = "system"
			}
			msgs = append(msgs, map[string]any{"role": role, "content": it.text()})
		case "function_call":
			msgs = append(msgs, map[string]any{
				"role": "assistant",
				"tool_calls": []map[string]any{{
					"id": it.CallID, "type": "function",
					"function": map[string]any{"name": it.Name, "arguments": it.Arguments},
				}},
			})
		case "function_call_output":
			msgs = append(msgs, map[string]any{
				"role": "tool", "tool_call_id": it.CallID, "content": it.Output,
			})
		}
	}
	body := map[string]any{"model": req.Model, "messages": msgs}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			if t.Type != "" && t.Type != "function" {
				continue
			}
			params := t.Parameters
			if len(params) == 0 {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name": t.Name, "description": t.Description, "parameters": params,
				},
			})
		}
		body["tools"] = tools
	}
	if req.MaxOut > 0 {
		body["max_tokens"] = req.MaxOut
	}
	body["stream"] = false

	resp, err := postJSON(ctx, u.c.Client, strings.TrimRight(u.c.BaseURL, "/")+"/chat/completions",
		map[string]string{"Authorization": "Bearer " + u.c.APIKey}, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int `json:"prompt_tokens"`
			CompletionTokens    int `json:"completion_tokens"`
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	r := &ChapResp{}
	r.Usage.Input = out.Usage.PromptTokens
	r.Usage.Output = out.Usage.CompletionTokens
	r.Usage.Cached = out.Usage.PromptTokensDetails.CachedTokens
	if r.Usage.Cached == 0 {
		r.Usage.Cached = out.Usage.PromptCacheHitTokens
	}
	if len(out.Choices) == 0 {
		return r, nil
	}
	r.Text = out.Choices[0].Message.Content
	for _, tc := range out.Choices[0].Message.ToolCalls {
		r.Calls = append(r.Calls, Item{
			Type: "function_call", ID: newID("fc_"), CallID: tc.ID,
			Name: tc.Function.Name, Arguments: tc.Function.Arguments,
		})
	}
	return r, nil
}

// ── Anthropic（/v1/messages）─────────────────────────────────────────

type anthropicUp struct{ c upstreamCfg }

func (u *anthropicUp) Complete(ctx context.Context, req *ChapReq) (*ChapResp, error) {
	type block = map[string]any
	msgs := []map[string]any{}
	appendMsg := func(role string, blocks []block) {
		if len(msgs) > 0 && msgs[len(msgs)-1]["role"] == role {
			msgs[len(msgs)-1]["content"] = append(msgs[len(msgs)-1]["content"].([]block), blocks...)
			return
		}
		msgs = append(msgs, map[string]any{"role": role, "content": blocks})
	}
	for _, it := range req.Items {
		switch it.Type {
		case "message":
			role := it.Role
			if role == "developer" || role == "system" {
				role = "user" // Anthropic 的 system 只走顶层；中途的当 user 文本
			}
			if it.Role == "assistant" {
				appendMsg("assistant", []block{{"type": "text", "text": it.text()}})
			} else {
				appendMsg("user", []block{{"type": "text", "text": it.text()}})
			}
		case "function_call":
			var input any = map[string]any{}
			_ = json.Unmarshal([]byte(it.Arguments), &input)
			appendMsg("assistant", []block{{
				"type": "tool_use", "id": it.CallID, "name": it.Name, "input": input,
			}})
		case "function_call_output":
			appendMsg("user", []block{{
				"type": "tool_result", "tool_use_id": it.CallID, "content": it.Output,
			}})
		}
	}
	body := map[string]any{
		"model":      req.Model,
		"max_tokens": max(req.MaxOut, 4096),
		"messages":   msgs,
	}
	if req.System != "" {
		body["system"] = req.System
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			if t.Type != "" && t.Type != "function" {
				continue
			}
			schema := t.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, map[string]any{
				"name": t.Name, "description": t.Description, "input_schema": schema,
			})
		}
		body["tools"] = tools
	}
	resp, err := postJSON(ctx, u.c.Client, strings.TrimRight(u.c.BaseURL, "/")+"/messages", map[string]string{
		"x-api-key":         u.c.APIKey,
		"anthropic-version": "2023-06-01",
	}, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Content []struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			ID       string          `json:"id"`
			Name     string          `json:"name"`
			Input    json.RawMessage `json:"input"`
			Thinking string          `json:"thinking"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	r := &ChapResp{}
	r.Usage.Input = out.Usage.InputTokens + out.Usage.CacheReadInputTokens + out.Usage.CacheCreationInputTokens
	r.Usage.Cached = out.Usage.CacheReadInputTokens
	r.Usage.Output = out.Usage.OutputTokens
	for _, b := range out.Content {
		switch b.Type {
		case "text":
			r.Text += b.Text
		case "tool_use":
			r.Calls = append(r.Calls, Item{
				Type: "function_call", ID: newID("fc_"), CallID: b.ID,
				Name: b.Name, Arguments: string(b.Input),
			})
		}
	}
	return r, nil
}

// ── OpenAI Responses（/v1/responses）────────────────────────────────

type responsesUp struct{ c upstreamCfg }

func (u *responsesUp) Complete(ctx context.Context, req *ChapReq) (*ChapResp, error) {
	input := make([]map[string]any, 0, len(req.Items))
	for _, it := range req.Items {
		switch it.Type {
		case "message":
			if it.Role == "system" || it.Role == "developer" {
				input = append(input, map[string]any{"role": "system", "content": it.text()})
				continue
			}
			partType := "input_text"
			content := []map[string]any{{"type": partType, "text": it.text()}}
			input = append(input, map[string]any{"role": it.Role, "content": content})
		case "function_call":
			input = append(input, map[string]any{
				"type": "function_call", "call_id": it.CallID, "name": it.Name, "arguments": it.Arguments,
			})
		case "function_call_output":
			input = append(input, map[string]any{
				"type": "function_call_output", "call_id": it.CallID, "output": it.Output,
			})
		}
	}
	body := map[string]any{"model": req.Model, "input": input, "stream": false}
	if req.System != "" {
		body["instructions"] = req.System
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			if t.Type != "" && t.Type != "function" {
				continue
			}
			schema := t.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, map[string]any{
				"type": "function", "name": t.Name, "description": t.Description, "parameters": schema,
			})
		}
		body["tools"] = tools
	}
	if req.MaxOut > 0 {
		body["max_output_tokens"] = req.MaxOut
	}
	resp, err := postJSON(ctx, u.c.Client, strings.TrimRight(u.c.BaseURL, "/")+"/responses",
		map[string]string{"Authorization": "Bearer " + u.c.APIKey}, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out struct {
		Output []struct {
			Type      string `json:"type"`
			ID        string `json:"id"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
			Content   []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		Usage struct {
			InputTokens        int `json:"input_tokens"`
			OutputTokens       int `json:"output_tokens"`
			InputTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	r := &ChapResp{}
	r.Usage.Input = out.Usage.InputTokens
	r.Usage.Output = out.Usage.OutputTokens
	r.Usage.Cached = out.Usage.InputTokensDetails.CachedTokens
	for _, o := range out.Output {
		switch o.Type {
		case "message":
			for _, c := range o.Content {
				if c.Type == "output_text" || c.Type == "text" {
					r.Text += c.Text
				}
			}
		case "function_call":
			r.Calls = append(r.Calls, Item{
				Type: "function_call", ID: o.ID, CallID: o.CallID, Name: o.Name, Arguments: o.Arguments,
			})
		}
	}
	return r, nil
}
