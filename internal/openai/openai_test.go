package openai

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestParseChatRequestValidation(t *testing.T) {
	tests := []struct {
		name string
		body string
		ok   bool
	}{
		{"minimal", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`, true},
		{"not an object", `[1,2]`, false},
		{"no model", `{"messages":[{"role":"user","content":"hi"}]}`, false},
		{"no messages", `{"model":"m"}`, false},
		{"empty messages", `{"model":"m","messages":[]}`, false},
		{"message without role", `{"model":"m","messages":[{"content":"hi"}]}`, false},
		{"stream wrong type", `{"model":"m","stream":"yes","messages":[{"role":"user","content":"hi"}]}`, false},
		{"negative max_tokens", `{"model":"m","max_tokens":-1,"messages":[{"role":"user","content":"hi"}]}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseChatRequest([]byte(tt.body))
			if tt.ok && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tt.ok && !errors.Is(err, ErrBadRequest) {
				t.Fatalf("want ErrBadRequest, got %v", err)
			}
		})
	}
}

func TestMaxTokensPrefersNewName(t *testing.T) {
	req, err := ParseChatRequest([]byte(`{"model":"m","max_tokens":10,"max_completion_tokens":20,"messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.MaxTokens != 20 {
		t.Fatalf("MaxTokens = %d, want 20", req.MaxTokens)
	}
}

func TestBodyKeepsUnknownFields(t *testing.T) {
	in := `{"model":"alias","temperature":0.2,"tools":[{"type":"function"}],"messages":[{"role":"user","content":"hi","name":"bob"}]}`
	req, err := ParseChatRequest([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	req.Model = "real-model"
	if err := req.Set("stream_options", map[string]bool{"include_usage": true}); err != nil {
		t.Fatal(err)
	}
	out, err := req.Body()
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "real-model" || got["temperature"] != 0.2 || got["tools"] == nil || got["stream_options"] == nil {
		t.Fatalf("fields lost or not rewritten: %s", out)
	}
	msg := got["messages"].([]any)[0].(map[string]any)
	if msg["name"] != "bob" {
		t.Fatalf("message field lost: %s", out)
	}
}

func TestTextSegmentsStringAndParts(t *testing.T) {
	req, err := ParseChatRequest([]byte(`{"model":"m","messages":[
		{"role":"system","content":"keep calm"},
		{"role":"user","content":[{"type":"text","text":"hello"},{"type":"image_url","image_url":{"url":"http://x"}}]}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	for i := range req.Messages {
		if err := req.Messages[i].TextSegments(strings.ToUpper); err != nil {
			t.Fatal(err)
		}
	}
	out, _ := req.Body()
	s := string(out)
	if !strings.Contains(s, `"KEEP CALM"`) || !strings.Contains(s, `"HELLO"`) || !strings.Contains(s, `"http://x"`) {
		t.Fatalf("segments not rewritten correctly: %s", s)
	}
}

func TestPromptCharsAndEstimate(t *testing.T) {
	req, _ := ParseChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"12345678"}]}`))
	if got := req.PromptChars(); got != 8 {
		t.Fatalf("PromptChars = %d", got)
	}
	if EstimateTokens(0) != 0 || EstimateTokens(8) != 3 {
		t.Fatal("estimate changed")
	}
}

func TestUsageFromSSELine(t *testing.T) {
	cases := map[string]bool{
		`data: {"choices":[{"delta":{"content":"hi"}}]}`: false,
		`data: [DONE]`: false,
		`: keep-alive`: false,
		`data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":5,"total_tokens":8}}`: true,
		`data: {"usage":null}`: false,
	}
	for line, want := range cases {
		u, ok := UsageFromSSELine([]byte(line))
		if ok != want {
			t.Errorf("%q: ok = %v", line, ok)
		}
		if ok && u.TotalTokens != 8 {
			t.Errorf("%q: total = %d", line, u.TotalTokens)
		}
	}
}

func TestCompletionCharsFromSSELine(t *testing.T) {
	if n := CompletionCharsFromSSELine([]byte(`data: {"choices":[{"delta":{"content":"hello"}}]}`)); n != 5 {
		t.Fatalf("got %d", n)
	}
	if n := CompletionCharsFromSSELine([]byte(`data: [DONE]`)); n != 0 {
		t.Fatalf("got %d", n)
	}
}

func TestUsageFromBodyAndErrorBody(t *testing.T) {
	u, ok := UsageFromBody([]byte(`{"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`))
	if !ok || u.TotalTokens != 3 {
		t.Fatalf("usage = %+v ok=%v", u, ok)
	}
	if _, ok := UsageFromBody([]byte(`{}`)); ok {
		t.Fatal("expected no usage")
	}
	var env struct{ Error Error }
	if err := json.Unmarshal(ErrorBody("rate_limit_error", "quota_exceeded", "no tokens left"), &env); err != nil {
		t.Fatal(err)
	}
	if env.Error.Code != "quota_exceeded" {
		t.Fatalf("bad envelope %+v", env)
	}
}
