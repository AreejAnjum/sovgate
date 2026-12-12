package openai

import (
	"bytes"
	"encoding/json"
)

var (
	dataPrefix = []byte("data:")
	doneMarker = []byte("[DONE]")
)

// UsageFromSSELine looks at one line of a server-sent event stream and returns
// the usage block if the line carries one. With stream_options.include_usage
// the last chunk before [DONE] has an empty choices list and the totals.
func UsageFromSSELine(line []byte) (Usage, bool) {
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, dataPrefix) {
		return Usage{}, false
	}
	payload := bytes.TrimSpace(line[len(dataPrefix):])
	if len(payload) == 0 || bytes.Equal(payload, doneMarker) {
		return Usage{}, false
	}
	// Cheap check first: most chunks are content deltas without usage.
	if !bytes.Contains(payload, []byte(`"usage"`)) {
		return Usage{}, false
	}
	var chunk struct {
		Usage *Usage `json:"usage"`
	}
	if err := json.Unmarshal(payload, &chunk); err != nil || chunk.Usage == nil {
		return Usage{}, false
	}
	return *chunk.Usage, true
}

// CompletionCharsFromSSELine returns the length of generated text in a delta
// chunk. It is the fallback for upstreams that ignore include_usage.
func CompletionCharsFromSSELine(line []byte) int {
	line = bytes.TrimSpace(line)
	if !bytes.HasPrefix(line, dataPrefix) {
		return 0
	}
	payload := bytes.TrimSpace(line[len(dataPrefix):])
	if len(payload) == 0 || payload[0] != '{' {
		return 0
	}
	var chunk struct {
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return 0
	}
	n := 0
	for _, c := range chunk.Choices {
		n += len(c.Delta.Content)
	}
	return n
}

// UsageFromBody reads usage out of a non-streaming completion response.
func UsageFromBody(body []byte) (Usage, bool) {
	var resp struct {
		Usage *Usage `json:"usage"`
	}
	if err := json.Unmarshal(body, &resp); err != nil || resp.Usage == nil {
		return Usage{}, false
	}
	return *resp.Usage, true
}

// Error is the error envelope OpenAI clients expect, so SDKs surface our
// messages (quota exceeded, blocked content) the same way as upstream errors.
type Error struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
}

// ErrorBody marshals an error envelope.
func ErrorBody(typ, code, message string) []byte {
	b, _ := json.Marshal(struct {
		Error Error `json:"error"`
	}{Error{Message: message, Type: typ, Code: code}})
	return b
}
