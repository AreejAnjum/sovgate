package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

const valid = `{
  "backends": [
    {"name": "stackit", "base_url": "https://api.openai-compat.model-serving.eu01.onstackit.cloud/v1", "api_key_env": "STACKIT_TOKEN"},
    {"name": "local", "base_url": "http://vllm:8000/v1", "header_timeout": "5s"}
  ],
  "models": [
    {"name": "qwen", "routes": [{"backend": "stackit", "model": "Qwen/Qwen3-VL-235B-A22B-Instruct-FP8"}, {"backend": "local", "model": "qwen-small"}]}
  ]
}`

func TestParseValid(t *testing.T) {
	cfg, err := Parse([]byte(valid), env(map[string]string{
		"SOVGATE_ADMIN_TOKEN": "0123456789abcdef",
		"STACKIT_TOKEN":       "tok",
		"DATABASE_URL":        "postgres://x",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != ":8080" || cfg.OpsAddr != ":8081" || cfg.DefaultRPM != 600 || cfg.AuthCacheTTL.Duration != 30*time.Second {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
	if cfg.Backends[0].APIKey != "tok" || cfg.Backends[0].HeaderTimeout.Duration != time.Minute || cfg.Backends[1].HeaderTimeout.Duration != 5*time.Second {
		t.Fatalf("backends: %+v", cfg.Backends)
	}
	if cfg.DatabaseURL != "postgres://x" {
		t.Fatal("env not read")
	}
}

func TestParseErrors(t *testing.T) {
	good := map[string]string{"SOVGATE_ADMIN_TOKEN": "0123456789abcdef", "STACKIT_TOKEN": "tok"}
	tests := []struct {
		name, cfg string
		env       map[string]string
		want      string
	}{
		{"no admin token", valid, map[string]string{"STACKIT_TOKEN": "tok"}, "SOVGATE_ADMIN_TOKEN must be set"},
		{"short admin token", valid, map[string]string{"SOVGATE_ADMIN_TOKEN": "short", "STACKIT_TOKEN": "t"}, "at least 16"},
		{"missing backend key", valid, map[string]string{"SOVGATE_ADMIN_TOKEN": "0123456789abcdef"}, "STACKIT_TOKEN is empty"},
		{"unknown field", `{"listen": ":1"}`, good, "unknown field"},
		{"unknown backend", `{"backends":[{"name":"a","base_url":"http://a"}],"models":[{"name":"m","routes":[{"backend":"b","model":"x"}]}]}`, good, "unknown backend"},
		{"bad url", `{"backends":[{"name":"a","base_url":"ftp://a"}],"models":[{"name":"m","routes":[{"backend":"a","model":"x"}]}]}`, good, "http(s) URL"},
		{"duplicate model", `{"backends":[{"name":"a","base_url":"http://a"}],"models":[{"name":"m","routes":[{"backend":"a","model":"x"}]},{"name":"m","routes":[{"backend":"a","model":"x"}]}]}`, good, "defined twice"},
		{"bad duration", `{"auth_cache_ttl":"soon"}`, good, "invalid duration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.cfg), env(tt.env))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("want error containing %q, got %v", tt.want, err)
			}
		})
	}
}
