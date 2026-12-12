CREATE TABLE teams (
    id                  text PRIMARY KEY,
    name                text        NOT NULL,
    monthly_token_limit bigint      NOT NULL DEFAULT 0 CHECK (monthly_token_limit >= 0),
    requests_per_minute integer     NOT NULL DEFAULT 0 CHECK (requests_per_minute >= 0),
    redaction_mode      text        NOT NULL DEFAULT 'redact' CHECK (redaction_mode IN ('off', 'redact', 'block')),
    allowed_models      text[]      NOT NULL DEFAULT '{}',
    created_at          timestamptz NOT NULL DEFAULT now()
);

-- Team names are unique regardless of case.
CREATE UNIQUE INDEX teams_name_lower ON teams (lower(name));

CREATE TABLE api_keys (
    id         text PRIMARY KEY,
    team_id    text        NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    name       text        NOT NULL DEFAULT '',
    hash       bytea       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    revoked_at timestamptz
);

CREATE INDEX api_keys_team ON api_keys (team_id);

-- One row per team and month. reserved holds tokens of requests in flight.
CREATE TABLE token_budgets (
    team_id  text   NOT NULL REFERENCES teams (id) ON DELETE CASCADE,
    period   text   NOT NULL,
    used     bigint NOT NULL DEFAULT 0 CHECK (used >= 0),
    reserved bigint NOT NULL DEFAULT 0 CHECK (reserved >= 0),
    PRIMARY KEY (team_id, period)
);

-- Append only audit ledger. Never contains prompt or completion text.
-- At high volume this table would be partitioned by month; one index on
-- (team_id, created_at) covers the usage report for now.
CREATE TABLE usage_events (
    id                bigserial PRIMARY KEY,
    request_id        text        NOT NULL,
    team_id           text        NOT NULL,
    key_id            text        NOT NULL,
    model             text        NOT NULL,
    backend           text        NOT NULL DEFAULT '',
    status            integer     NOT NULL,
    prompt_tokens     bigint      NOT NULL DEFAULT 0,
    completion_tokens bigint      NOT NULL DEFAULT 0,
    estimated         boolean     NOT NULL DEFAULT false,
    redactions        integer     NOT NULL DEFAULT 0,
    latency_ms        integer     NOT NULL DEFAULT 0,
    created_at        timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX usage_events_team_time ON usage_events (team_id, created_at);
