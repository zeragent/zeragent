package main

import (
	"encoding/json"
	"strings"
)

// Item 是内部规范格式（Responses 语义）：状态、落盘、上游适配器都吃这一份。
type Item struct {
	Type      string `json:"type,omitempty"`
	ID        string `json:"id,omitempty"`
	Role      string `json:"role,omitempty"`
	Content   []Part `json:"content,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Output    string `json:"output,omitempty"`
	Status    string `json:"status,omitempty"`
}

type Part struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

// UnmarshalJSON 容忍 content 是字符串：下游（pi）发 system/user 时两种形状都有。
func (it *Item) UnmarshalJSON(b []byte) error {
	type raw Item
	aux := struct {
		*raw
		Content json.RawMessage `json:"content"`
		Output  json.RawMessage `json:"output"`
	}{raw: (*raw)(it)}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	it.Content = nil
	trimmed := strings.TrimSpace(string(aux.Content))
	switch {
	case trimmed == "" || trimmed == "null":
	case strings.HasPrefix(trimmed, `"`):
		var text string
		if err := json.Unmarshal(aux.Content, &text); err != nil {
			return err
		}
		it.Content = []Part{{Type: "text", Text: text}}
	default:
		if err := json.Unmarshal(aux.Content, &it.Content); err != nil {
			return err
		}
	}
	// output 同样：function_call_output 的正文可能是字符串或部件数组。
	if o := strings.TrimSpace(string(aux.Output)); strings.HasPrefix(o, "[") {
		var parts []Part
		if err := json.Unmarshal(aux.Output, &parts); err == nil {
			var sb strings.Builder
			for _, p := range parts {
				sb.WriteString(p.Text)
			}
			it.Output = sb.String()
		}
	}
	return nil
}

func (it Item) text() string {
	var b strings.Builder
	for _, p := range it.Content {
		b.WriteString(p.Text)
	}
	return b.String()
}

// normalize 补上 type / id：下游发来的 item 常常只有 role+content。
func (it Item) normalize() Item {
	if it.Type == "" {
		if it.Role != "" {
			it.Type = "message"
		} else if it.CallID != "" && it.Output != "" {
			it.Type = "function_call_output"
		} else if it.Name != "" {
			it.Type = "function_call"
		}
	}
	if it.Type == "message" && it.ID == "" {
		it.ID = newID("msg_")
	}
	if it.Type == "function_call" && it.ID == "" {
		it.ID = newID("fc_")
	}
	return it
}

type Tool struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type Usage struct {
	Input  int `json:"input"`
	Cached int `json:"cached"`
	Output int `json:"output"`
}

func (u *Usage) add(o Usage) {
	u.Input += o.Input
	u.Cached += o.Cached
	u.Output += o.Output
}

// State 是一个会话的全部状态，存进 zero-memcp（write 到 <land>/state/<sid>.json）。
type State struct {
	SID   string   `json:"sid"`
	Keep  int      `json:"keep"`
	Note  string   `json:"note"`
	Pins  []string `json:"pins"`
	Items []Item   `json:"items"`
	Usage Usage    `json:"usage"`
}
