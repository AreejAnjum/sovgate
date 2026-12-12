// Package config loads the gateway configuration: a JSON file for the shape of
// the deployment (backends, models, limits) and environment variables for
// everything secret or environment specific.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"
)

// Duration is a time.Duration that reads "30s" style strings from JSON.
type Duration struct{ time.Duration }

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"30s\": %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// Backend is an OpenAI-compatible model server.
type Backend struct {
	Name          string   `json:"name"`
	BaseURL       string   `json:"base_url"`
	APIKeyEnv     string   `json:"api_key_env"` // name of the env var holding the token
	HeaderTimeout Duration `json:"header_timeout"`

	APIKey string `json:"-"`
}

// Route points a public model at a backend.
type Route struct {
	Backend string `json:"backend"`
	Model   string `json:"model"` // the model name the backend expects
}

// Model is a public model name and its routes in failover order.
type Model struct {
	Name   string  `json:"name"`
	Routes []Route `json:"routes"`
}

// Breaker configures every backend's circuit breaker.
type Breaker struct {
	Threshold int      `json:"threshold"`
	Cooldown  Duration `json:"cooldown"`
}

// Config is the whole gateway configuration.
type Config struct {
	ListenAddr       string    `json:"listen_addr"`
	OpsAddr          string    `json:"ops_addr"` // admin API, health and metrics
	DefaultRPM       int       `json:"default_rpm"`
	DefaultMaxTokens int       `json:"default_max_tokens"`
	AuthCacheTTL     Duration  `json:"auth_cache_ttl"`
	ShutdownTimeout  Duration  `json:"shutdown_timeout"`
	Breaker          Breaker   `json:"breaker"`
	Backends         []Backend `json:"backends"`
	Models           []Model   `json:"models"`

	// From the environment.
	AdminToken  string `json:"-"`
	DatabaseURL string `json:"-"`
	RedisURL    string `json:"-"`
	LogLevel    string `json:"-"`
}

// Load reads the file at path, applies defaults, reads the environment and
// validates the result. getenv is os.Getenv outside tests.
func Load(path string, getenv func(string) string) (*Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the operator chooses the config path
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(b, getenv)
}

// Parse is Load without the file system.
func Parse(b []byte, getenv func(string) string) (*Config, error) {
	cfg := &Config{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.defaults()

	cfg.AdminToken = getenv("SOVGATE_ADMIN_TOKEN")
	cfg.DatabaseURL = getenv("DATABASE_URL")
	cfg.RedisURL = getenv("REDIS_URL")
	cfg.LogLevel = getenv("LOG_LEVEL")
	for i := range cfg.Backends {
		if env := cfg.Backends[i].APIKeyEnv; env != "" {
			cfg.Backends[i].APIKey = getenv(env)
		}
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) defaults() {
	if c.ListenAddr == "" {
		c.ListenAddr = ":8080"
	}
	if c.OpsAddr == "" {
		c.OpsAddr = ":8081"
	}
	if c.DefaultRPM == 0 {
		c.DefaultRPM = 600
	}
	if c.DefaultMaxTokens == 0 {
		c.DefaultMaxTokens = 1024
	}
	if c.AuthCacheTTL.Duration == 0 {
		c.AuthCacheTTL.Duration = 30 * time.Second
	}
	if c.ShutdownTimeout.Duration == 0 {
		c.ShutdownTimeout.Duration = 30 * time.Second
	}
	if c.Breaker.Threshold == 0 {
		c.Breaker.Threshold = 5
	}
	if c.Breaker.Cooldown.Duration == 0 {
		c.Breaker.Cooldown.Duration = 30 * time.Second
	}
	for i := range c.Backends {
		if c.Backends[i].HeaderTimeout.Duration == 0 {
			c.Backends[i].HeaderTimeout.Duration = 60 * time.Second
		}
	}
}

func (c *Config) validate() error {
	var errs []error
	if c.AdminToken == "" {
		errs = append(errs, errors.New("SOVGATE_ADMIN_TOKEN must be set"))
	} else if len(c.AdminToken) < 16 {
		errs = append(errs, errors.New("SOVGATE_ADMIN_TOKEN must be at least 16 characters"))
	}
	if len(c.Backends) == 0 {
		errs = append(errs, errors.New("at least one backend is required"))
	}
	backends := map[string]bool{}
	for _, b := range c.Backends {
		if b.Name == "" {
			errs = append(errs, errors.New("backend without name"))
			continue
		}
		if backends[b.Name] {
			errs = append(errs, fmt.Errorf("backend %q defined twice", b.Name))
		}
		backends[b.Name] = true
		u, err := url.Parse(b.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, fmt.Errorf("backend %q: base_url must be an http(s) URL", b.Name))
		}
		if b.APIKeyEnv != "" && b.APIKey == "" {
			errs = append(errs, fmt.Errorf("backend %q: environment variable %s is empty", b.Name, b.APIKeyEnv))
		}
	}
	if len(c.Models) == 0 {
		errs = append(errs, errors.New("at least one model is required"))
	}
	models := map[string]bool{}
	for _, m := range c.Models {
		if m.Name == "" {
			errs = append(errs, errors.New("model without name"))
			continue
		}
		if models[m.Name] {
			errs = append(errs, fmt.Errorf("model %q defined twice", m.Name))
		}
		models[m.Name] = true
		if len(m.Routes) == 0 {
			errs = append(errs, fmt.Errorf("model %q has no routes", m.Name))
		}
		for _, r := range m.Routes {
			if !backends[r.Backend] {
				errs = append(errs, fmt.Errorf("model %q routes to unknown backend %q", m.Name, r.Backend))
			}
			if r.Model == "" {
				errs = append(errs, fmt.Errorf("model %q: route to %q needs the upstream model name", m.Name, r.Backend))
			}
		}
	}
	return errors.Join(errs...)
}
