// Command mockllm is a fake OpenAI-compatible model server for local runs,
// tests and chaos experiments. It answers chat completions with canned text,
// streams word by word, reports usage, and can be told to fail or slow down
// at runtime:
//
//	curl -X POST localhost:9000/chaos -d '{"fail_rate":1}'   # every request 503
//	curl -X POST localhost:9000/chaos -d '{"latency":"2s"}'  # slow first byte
//	curl -X POST localhost:9000/chaos -d '{}'                # back to normal
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type chaos struct {
	FailRate float64 `json:"fail_rate"` // 0..1
	Latency  string  `json:"latency"`   // added before the first byte
}

type server struct {
	name  string
	token string

	mu    sync.Mutex
	chaos chaos
	delay time.Duration
}

func main() {
	addr := flag.String("addr", envOr("MOCK_ADDR", ":9000"), "listen address")
	name := flag.String("name", envOr("MOCK_NAME", "mock"), "name reported in responses")
	token := flag.String("token", os.Getenv("MOCK_TOKEN"), "required bearer token, empty for none")
	flag.Parse()

	s := &server{name: *name, token: *token}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.chat)
	mux.HandleFunc("GET /v1/models", s.models)
	mux.HandleFunc("POST /chaos", s.setChaos)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })

	slog.Info("mockllm listening", "addr", *addr, "name", *name)
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

func (s *server) setChaos(w http.ResponseWriter, r *http.Request) {
	var c chaos
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var d time.Duration
	if c.Latency != "" {
		var err error
		if d, err = time.ParseDuration(c.Latency); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	s.mu.Lock()
	s.chaos, s.delay = c, d
	s.mu.Unlock()
	slog.Info("chaos settings changed", "fail_rate", c.FailRate, "latency", d)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) models(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"object":"list","data":[{"id":"mock-model","object":"model","owned_by":%q}]}`, s.name)
}

func (s *server) chat(w http.ResponseWriter, r *http.Request) {
	if s.token != "" && r.Header.Get("Authorization") != "Bearer "+s.token {
		http.Error(w, `{"error":{"message":"bad token"}}`, http.StatusUnauthorized)
		return
	}
	var req struct {
		Model    string `json:"model"`
		Stream   bool   `json:"stream"`
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":{"message":"invalid json"}}`, http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	c, delay := s.chaos, s.delay
	s.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
			return
		}
	}
	if c.FailRate > 0 && rand.Float64() < c.FailRate { //nolint:gosec // fault injection, not security
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"injected failure","type":"server_error"}}`))
		return
	}

	promptChars := 0
	for _, m := range req.Messages {
		promptChars += len(m.Content)
	}
	answer := fmt.Sprintf("Hello from %s. You asked model %s, this is a canned answer.", s.name, req.Model)
	words := strings.Fields(answer)
	usage := map[string]int{
		"prompt_tokens":     promptChars/4 + 1,
		"completion_tokens": len(words),
		"total_tokens":      promptChars/4 + 1 + len(words),
	}

	if !req.Stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-mock",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   req.Model,
			"choices": []any{map[string]any{
				"index":         0,
				"message":       map[string]string{"role": "assistant", "content": answer},
				"finish_reason": "stop",
			}},
			"usage": usage,
		})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	for i, word := range words {
		if i > 0 {
			word = " " + word
		}
		chunk, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-mock", "object": "chat.completion.chunk", "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": word}}},
		})
		if _, err := fmt.Fprintf(w, "data: %s\n\n", chunk); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		time.Sleep(20 * time.Millisecond)
	}
	if req.StreamOptions.IncludeUsage {
		chunk, _ := json.Marshal(map[string]any{"id": "chatcmpl-mock", "object": "chat.completion.chunk", "choices": []any{}, "usage": usage})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", chunk)
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
