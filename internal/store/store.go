// Package store defines the gateway's persistent state: teams, their API keys,
// token budgets and the usage ledger. There is an in-memory implementation for
// tests and local runs and a PostgreSQL one for real deployments; both pass the
// same contract tests in storetest.
package store

import (
	"context"
	"errors"
	"time"

	"github.com/AreejAnjum/sovgate/internal/redact"
)

// Errors every implementation returns so callers can map them to HTTP codes.
var (
	ErrNotFound      = errors.New("not found")
	ErrConflict      = errors.New("already exists")
	ErrQuotaExceeded = errors.New("token quota exceeded")
)

// Team is the unit of access control and billing, usually one product team.
type Team struct {
	ID                string      `json:"id"`
	Name              string      `json:"name"`
	MonthlyTokenLimit int64       `json:"monthly_token_limit"` // 0 means unlimited
	RequestsPerMinute int         `json:"requests_per_minute"` // 0 means the gateway default
	RedactionMode     redact.Mode `json:"redaction_mode"`
	AllowedModels     []string    `json:"allowed_models"` // empty means every configured model
	CreatedAt         time.Time   `json:"created_at"`
}

// AllowsModel reports whether the team may call model.
func (t Team) AllowsModel(model string) bool {
	if len(t.AllowedModels) == 0 {
		return true
	}
	for _, m := range t.AllowedModels {
		if m == model {
			return true
		}
	}
	return false
}

// Key is an API key. Only the SHA-256 hash of the secret is stored.
type Key struct {
	ID        string     `json:"id"`
	TeamID    string     `json:"team_id"`
	Name      string     `json:"name"`
	Hash      []byte     `json:"-"`
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// Active reports whether the key can still be used.
func (k Key) Active() bool { return k.RevokedAt == nil }

// UsageEvent is one finished request in the audit ledger. It never contains
// prompt or completion text, only sizes and counters.
type UsageEvent struct {
	RequestID        string
	TeamID           string
	KeyID            string
	Model            string
	Backend          string
	Status           int
	PromptTokens     int64
	CompletionTokens int64
	Estimated        bool // true when the upstream sent no usage block
	Redactions       int
	Latency          time.Duration
	CreatedAt        time.Time
}

// ModelUsage is the per model part of a usage summary.
type ModelUsage struct {
	Requests         int64 `json:"requests"`
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

// Summary is a team's usage for one billing period.
type Summary struct {
	TeamID   string                `json:"team_id"`
	Period   string                `json:"period"`
	Limit    int64                 `json:"monthly_token_limit"`
	Used     int64                 `json:"used_tokens"`
	Reserved int64                 `json:"reserved_tokens"`
	ByModel  map[string]ModelUsage `json:"by_model"`
}

// Store is implemented by Memory and Postgres.
type Store interface {
	CreateTeam(ctx context.Context, t Team) (Team, error)
	GetTeam(ctx context.Context, id string) (Team, error)
	ListTeams(ctx context.Context) ([]Team, error)
	UpdateTeam(ctx context.Context, t Team) (Team, error)

	CreateKey(ctx context.Context, k Key) (Key, error)
	GetKey(ctx context.Context, id string) (Key, error)
	ListKeys(ctx context.Context, teamID string) ([]Key, error)
	RevokeKey(ctx context.Context, id string) error

	// ReserveTokens holds n tokens of the team's budget for period before a
	// request is forwarded. It fails with ErrQuotaExceeded if used plus
	// reserved plus n would pass limit. A limit of 0 never fails.
	ReserveTokens(ctx context.Context, teamID, period string, n, limit int64) error
	// SettleTokens releases a reservation and books the real usage. actual can
	// be larger than reserved: a request is never cut off half way.
	SettleTokens(ctx context.Context, teamID, period string, reserved, actual int64) error

	RecordUsage(ctx context.Context, e UsageEvent) error
	UsageSummary(ctx context.Context, teamID, period string) (Summary, error)

	Ping(ctx context.Context) error
}

// Period returns the billing period (calendar month, UTC) for t.
func Period(t time.Time) string { return t.UTC().Format("2006-01") }
