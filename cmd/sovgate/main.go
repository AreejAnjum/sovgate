// Command sovgate runs the gateway: the public OpenAI-compatible API on one
// port, and the admin API, health checks and metrics on another.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/AreejAnjum/sovgate/internal/admin"
	"github.com/AreejAnjum/sovgate/internal/auth"
	"github.com/AreejAnjum/sovgate/internal/config"
	"github.com/AreejAnjum/sovgate/internal/gateway"
	"github.com/AreejAnjum/sovgate/internal/metrics"
	"github.com/AreejAnjum/sovgate/internal/ratelimit"
	"github.com/AreejAnjum/sovgate/internal/store"
	"github.com/AreejAnjum/sovgate/internal/tracing"
	"github.com/AreejAnjum/sovgate/internal/upstream"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	configPath := flag.String("config", envOr("SOVGATE_CONFIG", "config.json"), "path to the JSON config file")
	flag.Parse()

	if err := run(*configPath); err != nil {
		fmt.Fprintln(os.Stderr, "sovgate:", err)
		os.Exit(1)
	}
}

func run(configPath string) error {
	cfg, err := config.Load(configPath, os.Getenv)
	if err != nil {
		return err
	}
	log := newLogger(cfg.LogLevel)
	log.Info("starting sovgate", "version", version, "models", len(cfg.Models), "backends", len(cfg.Backends))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, closeStore, err := openStore(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer closeStore()

	limiter, closeLimiter, err := openLimiter(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer closeLimiter()

	tracingOn, shutdownTracing, err := tracing.Setup(ctx, "sovgate", version)
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	defer func() { _ = shutdownTracing(context.WithoutCancel(ctx)) }()
	if tracingOn {
		log.Info("sending traces over OTLP")
	}

	obs := metrics.New()
	router := buildRouter(cfg, obs, log)
	authn := auth.NewAuthenticator(st, cfg.AuthCacheTTL.Duration)

	gw := gateway.New(authn, limiter, st, router, obs, log, gateway.Options{
		DefaultRPM:       cfg.DefaultRPM,
		DefaultMaxTokens: cfg.DefaultMaxTokens,
	})
	adminAPI := admin.New(st, authn, router, cfg.AdminToken, log)

	public := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           tracing.Handler(gw.Handler(), "sovgate"),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: streamed completions can legitimately run for minutes.
	}
	ops := &http.Server{
		Addr:              cfg.OpsAddr,
		Handler:           opsHandler(adminAPI.Handler(), st, obs.Handler()),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
	}

	errc := make(chan error, 2)
	for _, srv := range []*http.Server{public, ops} {
		go func(s *http.Server) {
			log.Info("listening", "addr", s.Addr)
			if err := s.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}(srv)
	}

	select {
	case <-ctx.Done():
		log.Info("shutting down, waiting for open requests", "timeout", cfg.ShutdownTimeout.Duration)
	case err := <-errc:
		return err
	}

	// Stop accepting, let running streams finish, then stop the ops server
	// last so health checks keep answering while we drain.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout.Duration)
	defer cancel()
	if err := public.Shutdown(shutdownCtx); err != nil {
		log.Warn("public server did not drain in time", "err", err)
	}
	if err := ops.Shutdown(shutdownCtx); err != nil {
		log.Warn("ops server shutdown", "err", err)
	}
	return nil
}

func buildRouter(cfg *config.Config, obs *metrics.Prometheus, log *slog.Logger) *upstream.Router {
	backends := map[string]*upstream.Backend{}
	for _, b := range cfg.Backends {
		breaker := upstream.NewBreaker(cfg.Breaker.Threshold, cfg.Breaker.Cooldown.Duration)
		name := b.Name
		breaker.OnChange(func(s upstream.State) {
			log.Warn("circuit breaker changed state", "backend", name, "state", s.String())
			obs.BreakerState(name, s)
		})
		obs.InitBackend(name)
		be := upstream.NewBackend(b.Name, b.BaseURL, b.APIKey, b.HeaderTimeout.Duration, breaker)
		be.Client.Transport = tracing.Transport(be.Client.Transport)
		backends[b.Name] = be
	}
	r := upstream.NewRouter()
	r.OnAttempt = obs.UpstreamAttempt
	for _, m := range cfg.Models {
		for _, rt := range m.Routes {
			r.Add(m.Name, upstream.Route{Backend: backends[rt.Backend], UpstreamModel: rt.Model})
		}
	}
	return r
}

func opsHandler(adminHandler http.Handler, st store.Store, metricsHandler http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/admin/", adminHandler)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	// Ready means we can authenticate and account requests. It deliberately
	// does not depend on the model backends: if they are down, restarting or
	// removing gateway pods would not help, and the breakers already fail fast.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := st.Ping(ctx); err != nil {
			http.Error(w, "store unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("GET /metrics", metricsHandler)
	return mux
}

func openStore(ctx context.Context, cfg *config.Config, log *slog.Logger) (store.Store, func(), error) {
	if cfg.DatabaseURL == "" {
		log.Warn("DATABASE_URL not set, using the in-memory store: teams and keys are lost on restart")
		return store.NewMemory(), func() {}, nil
	}
	pg, err := store.OpenPostgres(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, nil, err
	}
	log.Info("connected to PostgreSQL, migrations up to date")
	return pg, pg.Close, nil
}

func openLimiter(ctx context.Context, cfg *config.Config, log *slog.Logger) (ratelimit.Limiter, func(), error) {
	if cfg.RedisURL == "" {
		log.Info("REDIS_URL not set, rate limits are per replica")
		return ratelimit.NewMemory(), func() {}, nil
	}
	r, closeFn, err := ratelimit.OpenRedis(ctx, cfg.RedisURL)
	if err != nil {
		return nil, nil, err
	}
	log.Info("connected to Redis, rate limits are shared across replicas")
	return r, closeFn, nil
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		l = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
