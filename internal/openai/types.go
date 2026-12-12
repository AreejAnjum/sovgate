// Package openai holds the parts of the OpenAI chat API that the gateway needs to
// understand. Everything else in a request is passed through untouched, so new
// upstream fields keep working without a gateway release.
package openai

import (
	"encoding/json"
	"errors"
	"fmt"
)

// ChatRequest keeps the raw JSON and decodes only the fields the gateway acts on.
type ChatRequest struct {
	Model     string
	Stream    bool
	MaxTokens int
	Messages  []Message

	raw map[string]json.RawMessage
}

// Message content is either a string or a list of typed parts (text, image_url).
type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content,omitempty"`

	extra map[string]json.RawMessage
}

// Usage is the token accounting block returned by OpenAI-compatible servers.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ErrBadRequest wraps every validation failure so handlers can map it to 400.
var ErrBadRequest = errors.New("bad request")

func badRequest(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBadRequest, fmt.Sprintf(format, args...))
}

// ParseChatRequest decodes body and validates the fields the gateway relies on.
func ParseChatRequest(body []byte) (*ChatRequest, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, badRequest("body is not a JSON object")
	}
	req := &ChatRequest{raw: raw}

	if err := decodeField(raw, "model", &req.Model); err != nil {
		return nil, err
	}
	if req.Model == "" {
		return nil, badRequest("model is required")
	}
	if err := decodeField(raw, "stream", &req.Stream); err != nil {
		return nil, err
	}
	// max_completion_tokens is the newer name, max_tokens the older one.
	if err := decodeField(raw, "max_completion_tokens", &req.MaxTokens); err != nil {
		return nil, err
	}
	if req.MaxTokens == 0 {
		if err := decodeField(raw, "max_tokens", &req.MaxTokens); err != nil {
			return nil, err
		}
	}
	if req.MaxTokens < 0 {
		return nil, badRequest("max_tokens must not be negative")
	}

	msgs, ok := raw["messages"]
	if !ok {
		return nil, badRequest("messages is required")
	}
	var rawMsgs []map[string]json.RawMessage
	if err := json.Unmarshal(msgs, &rawMsgs); err != nil || len(rawMsgs) == 0 {
		return nil, badRequest("messages must be a non-empty array")
	}
	for i, m := range rawMsgs {
		msg := Message{extra: m}
		if err := decodeField(m, "role", &msg.Role); err != nil {
			return nil, err
		}
		if msg.Role == "" {
			return nil, badRequest("messages[%d].role is required", i)
		}
		msg.Content = m["content"]
		req.Messages = append(req.Messages, msg)
	}
	return req, nil
}

func decodeField(raw map[string]json.RawMessage, key string, dst any) error {
	v, ok := raw[key]
	if !ok || string(v) == "null" {
		return nil
	}
	if err := json.Unmarshal(v, dst); err != nil {
		return badRequest("field %q has the wrong type", key)
	}
	return nil
}

// Set overrides a top level field in the forwarded body.
func (r *ChatRequest) Set(key string, value any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	r.raw[key] = b
	return nil
}

// Body re-encodes the request with any changes to model, messages or other fields.
func (r *ChatRequest) Body() ([]byte, error) {
	out := make(map[string]json.RawMessage, len(r.raw))
	for k, v := range r.raw {
		out[k] = v
	}
	model, err := json.Marshal(r.Model)
	if err != nil {
		return nil, err
	}
	out["model"] = model

	msgs := make([]map[string]json.RawMessage, 0, len(r.Messages))
	for _, m := range r.Messages {
		obj := make(map[string]json.RawMessage, len(m.extra))
		for k, v := range m.extra {
			obj[k] = v
		}
		if m.Content != nil {
			obj["content"] = m.Content
		}
		msgs = append(msgs, obj)
	}
	encoded, err := json.Marshal(msgs)
	if err != nil {
		return nil, err
	}
	out["messages"] = encoded
	return json.Marshal(out)
}

// TextSegments calls fn for every piece of user supplied text in the message and
// writes back whatever fn returns. It is how redaction rewrites content without
// caring whether the content is a plain string or an array of parts.
func (m *Message) TextSegments(fn func(string) string) error {
	if len(m.Content) == 0 || string(m.Content) == "null" {
		return nil
	}
	switch m.Content[0] {
	case '"':
		var s string
		if err := json.Unmarshal(m.Content, &s); err != nil {
			return badRequest("message content is not a valid string")
		}
		b, err := json.Marshal(fn(s))
		if err != nil {
			return err
		}
		m.Content = b
		return nil
	case '[':
		var parts []map[string]json.RawMessage
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			return badRequest("message content array is invalid")
		}
		for _, p := range parts {
			var typ string
			_ = json.Unmarshal(p["type"], &typ)
			if typ != "text" {
				continue
			}
			var text string
			if err := json.Unmarshal(p["text"], &text); err != nil {
				return badRequest("text part has no text")
			}
			b, err := json.Marshal(fn(text))
			if err != nil {
				return err
			}
			p["text"] = b
		}
		b, err := json.Marshal(parts)
		if err != nil {
			return err
		}
		m.Content = b
		return nil
	default:
		return badRequest("message content must be a string or an array")
	}
}

// PromptChars is a cheap size measure used to estimate prompt tokens before the
// upstream tells us the real number.
func (r *ChatRequest) PromptChars() int {
	n := 0
	for i := range r.Messages {
		_ = r.Messages[i].TextSegments(func(s string) string {
			n += len(s)
			return s
		})
	}
	return n
}

// EstimateTokens is the usual "about four characters per token" rule. It only
// has to be good enough to reserve quota; real usage replaces it afterwards.
func EstimateTokens(chars int) int {
	if chars <= 0 {
		return 0
	}
	return chars/4 + 1
}
