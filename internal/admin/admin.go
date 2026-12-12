// Package admin is the management API for platform operators: create teams,
// set their budgets and policies, issue and revoke keys, read usage.
//
// It listens on its own port so it can stay inside the cluster while the
// public API is exposed through an ingress.
package admin

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/AreejAnjum/sovgate/internal/auth"
	"github.com/AreejAnjum/sovgate/internal/redact"
	"github.com/AreejAnjum/sovgate/internal/store"
	"github.com/AreejAnjum/sovgate/internal/upstream"
)

// API serves /admin/v1.
type API struct {
	store  store.Store
	auth   *auth.Authenticator
	router *upstream.Router
	token  string
	log    *slog.Logger
}

// New returns the admin API. token is compared in constant time against the
// bearer token of every request.
func New(s store.Store, a *auth.Authenticator, r *upstream.Router, token string, log *slog.Logger) *API {
	return &API{store: s, auth: a, router: r, token: token, log: log}
}

// Handler returns the admin routes.
func (a *API) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /admin/v1/teams", a.createTeam)
	mux.HandleFunc("GET /admin/v1/teams", a.listTeams)
	mux.HandleFunc("GET /admin/v1/teams/{id}", a.getTeam)
	mux.HandleFunc("PATCH /admin/v1/teams/{id}", a.updateTeam)
	mux.HandleFunc("POST /admin/v1/teams/{id}/keys", a.createKey)
	mux.HandleFunc("GET /admin/v1/teams/{id}/keys", a.listKeys)
	mux.HandleFunc("GET /admin/v1/teams/{id}/usage", a.usage)
	mux.HandleFunc("DELETE /admin/v1/keys/{id}", a.revokeKey)
	mux.HandleFunc("GET /admin/v1/backends", a.backends)
	return a.requireToken(mux)
}

func (a *API) requireToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || a.token == "" || subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) != 1 {
			writeError(w, http.StatusUnauthorized, "missing or invalid admin token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

var teamName = regexp.MustCompile(`^[a-z0-9][a-z0-9\-]{1,62}$`)

type teamInput struct {
	Name              *string   `json:"name"`
	MonthlyTokenLimit *int64    `json:"monthly_token_limit"`
	RequestsPerMinute *int      `json:"requests_per_minute"`
	RedactionMode     *string   `json:"redaction_mode"`
	AllowedModels     *[]string `json:"allowed_models"`
}

// apply copies the set fields onto t and validates the result.
func (in teamInput) apply(t *store.Team, models func(string) bool) error {
	if in.MonthlyTokenLimit != nil {
		if *in.MonthlyTokenLimit < 0 {
			return errors.New("monthly_token_limit must not be negative")
		}
		t.MonthlyTokenLimit = *in.MonthlyTokenLimit
	}
	if in.RequestsPerMinute != nil {
		if *in.RequestsPerMinute < 0 {
			return errors.New("requests_per_minute must not be negative")
		}
		t.RequestsPerMinute = *in.RequestsPerMinute
	}
	if in.RedactionMode != nil {
		m, err := redact.ParseMode(*in.RedactionMode)
		if err != nil {
			return err
		}
		t.RedactionMode = m
	}
	if in.AllowedModels != nil {
		for _, m := range *in.AllowedModels {
			if !models(m) {
				return errors.New("allowed_models contains unknown model " + m)
			}
		}
		t.AllowedModels = *in.AllowedModels
	}
	return nil
}

func (a *API) createTeam(w http.ResponseWriter, r *http.Request) {
	var in teamInput
	if !decode(w, r, &in) {
		return
	}
	if in.Name == nil || !teamName.MatchString(*in.Name) {
		writeError(w, http.StatusBadRequest, "name is required: 2 to 63 lowercase letters, digits or dashes")
		return
	}
	id, err := auth.NewID()
	if err != nil {
		a.internal(w, err)
		return
	}
	t := store.Team{ID: id, Name: *in.Name, RedactionMode: redact.ModeRedact}
	if err := in.apply(&t, a.router.Has); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	t, err = a.store.CreateTeam(r.Context(), t)
	if errors.Is(err, store.ErrConflict) {
		writeError(w, http.StatusConflict, "a team with this name already exists")
		return
	}
	if err != nil {
		a.internal(w, err)
		return
	}
	a.log.Info("team created", "team", t.Name, "team_id", t.ID)
	w.Header().Set("Location", "/admin/v1/teams/"+t.ID)
	writeJSON(w, http.StatusCreated, t)
}

func (a *API) listTeams(w http.ResponseWriter, r *http.Request) {
	teams, err := a.store.ListTeams(r.Context())
	if err != nil {
		a.internal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": teams})
}

func (a *API) getTeam(w http.ResponseWriter, r *http.Request) {
	t, err := a.store.GetTeam(r.Context(), r.PathValue("id"))
	if a.notFound(w, err, "team") {
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (a *API) updateTeam(w http.ResponseWriter, r *http.Request) {
	var in teamInput
	if !decode(w, r, &in) {
		return
	}
	if in.Name != nil {
		writeError(w, http.StatusBadRequest, "name cannot be changed")
		return
	}
	t, err := a.store.GetTeam(r.Context(), r.PathValue("id"))
	if a.notFound(w, err, "team") {
		return
	}
	if err := in.apply(&t, a.router.Has); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	t, err = a.store.UpdateTeam(r.Context(), t)
	if a.notFound(w, err, "team") {
		return
	}
	a.auth.ForgetTeam(t.ID)
	a.log.Info("team updated", "team", t.Name, "limit", t.MonthlyTokenLimit, "rpm", t.RequestsPerMinute, "redaction", t.RedactionMode)
	writeJSON(w, http.StatusOK, t)
}

func (a *API) createKey(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	plain, id, hash, err := auth.NewKey()
	if err != nil {
		a.internal(w, err)
		return
	}
	k, err := a.store.CreateKey(r.Context(), store.Key{ID: id, TeamID: r.PathValue("id"), Name: in.Name, Hash: hash})
	if a.notFound(w, err, "team") {
		return
	}
	a.log.Info("key created", "team_id", k.TeamID, "key_id", k.ID)
	// The plaintext key is shown exactly once.
	writeJSON(w, http.StatusCreated, struct {
		store.Key
		Secret string `json:"key"`
	}{k, plain})
}

func (a *API) listKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := a.store.ListKeys(r.Context(), r.PathValue("id"))
	if a.notFound(w, err, "team") {
		return
	}
	if keys == nil {
		keys = []store.Key{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": keys})
}

func (a *API) revokeKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if a.notFound(w, a.store.RevokeKey(r.Context(), id), "key") {
		return
	}
	a.auth.Forget(id)
	a.log.Info("key revoked", "key_id", id)
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) usage(w http.ResponseWriter, r *http.Request) {
	period := r.URL.Query().Get("period")
	if period == "" {
		period = store.Period(time.Now())
	} else if _, err := time.Parse("2006-01", period); err != nil {
		writeError(w, http.StatusBadRequest, "period must look like 2026-12")
		return
	}
	s, err := a.store.UsageSummary(r.Context(), r.PathValue("id"), period)
	if a.notFound(w, err, "team") {
		return
	}
	writeJSON(w, http.StatusOK, s)
}

func (a *API) backends(w http.ResponseWriter, _ *http.Request) {
	type backend struct {
		Name    string `json:"name"`
		BaseURL string `json:"base_url"`
		Breaker string `json:"breaker"`
	}
	out := []backend{}
	for _, b := range a.router.Backends() {
		out = append(out, backend{Name: b.Name, BaseURL: b.BaseURL, Breaker: b.Breaker.State().String()})
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": out})
}

// notFound writes 404 for ErrNotFound and 500 for other errors. It returns
// true if it wrote a response.
func (a *API) notFound(w http.ResponseWriter, err error, what string) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, what+" not found")
	default:
		a.internal(w, err)
	}
	return true
}

func (a *API) internal(w http.ResponseWriter, err error) {
	a.log.Error("admin request failed", "err", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
