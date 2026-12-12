# sovgate

An OpenAI-compatible gateway, written in Go, that sits between internal teams
and sovereign model serving such as STACKIT AI Model Serving. Teams keep using
the OpenAI SDKs they already know; the platform team gets control over who
calls which model, how much they spend, and what data leaves the network.

```
 team apps (OpenAI SDK)                                       model backends
        |                                                  +------------------+
        |  Authorization: Bearer sg_...                    | STACKIT AI Model |
        v                                         +------->| Serving          |
 +--------------------------------------------+   |        +------------------+
 | sovgate                                    |   |  failover
 |  key -> rate limit -> model allowed?       |---+        +------------------+
 |  -> redact personal data -> reserve tokens |----------->| self hosted vLLM |
 |  -> route with circuit breakers -> stream  |            +------------------+
 +--------------------------------------------+
        |             |              |
   PostgreSQL       Redis      Prometheus / OTLP
   teams, keys,     shared       metrics, traces
   budgets, audit   rate limits
```

## Why

A company that moves to a sovereign cloud for AI still has to answer the same
questions as on a hyperscaler: which team is using how many tokens, is anyone
pasting customer data into prompts, and what happens when the model endpoint
has a bad hour. sovgate answers them in one place, without changing client
code.

## Features

- **Drop-in OpenAI API.** `POST /v1/chat/completions` (normal and streaming)
  and `GET /v1/models`. Unknown request fields pass through untouched.
- **Team API keys.** Keys look like `sg_<id>_<secret>`; only a SHA-256 hash of
  the secret is stored. Revocation through the admin API.
- **Monthly token budgets that hold under concurrency.** Tokens are reserved
  before a request is forwarded and settled with the real usage afterwards.
  For streams the gateway asks the backend for a final usage chunk.
- **Rate limits per key.** Token bucket in Redis, updated atomically by a Lua
  script, so the limit holds across all replicas.
- **Personal data redaction.** Emails, IBANs (mod 97 checked), card numbers
  (Luhn checked), phone numbers and IP addresses are replaced with
  placeholders like `[EMAIL_1]` before the prompt leaves, or the request is
  blocked. Per team: `off`, `redact` or `block`.
- **Failover and circuit breakers.** Each public model maps to an ordered
  list of backends. Connection errors, timeouts, 5xx and 429 move the request
  to the next backend before the client sees anything. A breaker per backend
  skips a dead backend instead of waiting for it to time out.
- **Model allow lists** per team.
- **Audit log without content.** One JSON line per request with team, key,
  model, backend, status, tokens, redaction counts and trace id. Prompt and
  completion text are never logged or stored.
- **Observability.** Prometheus metrics, alerts with a runbook, a Grafana
  dashboard, OpenTelemetry traces that continue into the backends.
- **Operable.** Separate port for admin, health and metrics; graceful
  shutdown that lets streams finish; readiness that depends only on the store.

## Quick start

Needs Docker.

```sh
make up      # gateway, 2 fake model servers, PostgreSQL, Redis, Prometheus, Grafana
make demo    # creates a team and a key, sends a normal and a streaming request
make chaos   # breaks the primary backend and checks that nothing fails
```

The chaos test kills the primary backend, sends 20 requests, expects all 20
to succeed through the fallback with the primary's breaker open, heals the
primary and expects traffic to return:

```
1. baseline
   5/5 served by primary
2. primary starts failing
3. traffic during the outage
   20/20 succeeded via fallback, breaker for primary is open
4. primary recovers
   traffic is back on primary, breaker closed
PASS
```

Grafana runs on http://localhost:3000, Prometheus on http://localhost:9090.

### Use it from the OpenAI SDK

```python
from openai import OpenAI

client = OpenAI(base_url="http://localhost:8080/v1", api_key="sg_...")
stream = client.chat.completions.create(
    model="assistant",
    messages=[{"role": "user", "content": "Summarise the mail from anna@example.de"}],
    stream=True,
)
for chunk in stream:
    print(chunk.choices[0].delta.content or "", end="")
```

The backend receives `Summarise the mail from [EMAIL_1]`.

### Manage teams

```sh
ADMIN="Authorization: Bearer dev-admin-token-change-me"

curl -X POST localhost:8081/admin/v1/teams -H "$ADMIN" \
  -d '{"name":"search","monthly_token_limit":2000000,"requests_per_minute":120,"redaction_mode":"redact"}'

curl -X POST localhost:8081/admin/v1/teams/<team-id>/keys -H "$ADMIN" -d '{"name":"prod"}'
curl localhost:8081/admin/v1/teams/<team-id>/usage -H "$ADMIN"
curl localhost:8081/admin/v1/backends -H "$ADMIN"     # breaker state per backend
```

The full API is in [`api/openapi.yaml`](api/openapi.yaml).

## Configuration

The shape of the deployment lives in a JSON file
([`config.example.json`](config.example.json)), secrets in the environment.

```json
{
  "breaker": { "threshold": 5, "cooldown": "30s" },
  "backends": [
    { "name": "stackit", "base_url": "https://api.openai-compat.model-serving.eu01.onstackit.cloud/v1",
      "api_key_env": "STACKIT_AI_TOKEN" },
    { "name": "vllm", "base_url": "http://vllm.ml.svc:8000/v1" }
  ],
  "models": [
    { "name": "assistant", "routes": [
      { "backend": "stackit", "model": "Qwen/Qwen3-VL-235B-A22B-Instruct-FP8" },
      { "backend": "vllm", "model": "qwen-small" } ] }
  ]
}
```

| Variable | Purpose |
| --- | --- |
| `SOVGATE_ADMIN_TOKEN` | Bearer token for the admin API (required, 16+ characters) |
| `DATABASE_URL` | PostgreSQL; without it an in-memory store is used |
| `REDIS_URL` | Redis for shared rate limits; without it limits are per replica |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OTLP/HTTP collector; tracing is off without it |
| `LOG_LEVEL` | `debug`, `info`, `warn`, `error` |
| any `api_key_env` | Token for that backend |

## Deploy on STACKIT

Infrastructure and application are split the usual GitOps way:

1. **OpenTofu** ([`deploy/terraform/stackit`](deploy/terraform/stackit))
   creates an SKE cluster across two zones on Flatcar, a replicated
   PostgreSQL Flex instance, a replicated Redis instance and a Model Serving
   token, and writes all credentials into a Kubernetes Secret. Database
   access is limited to the cluster's egress addresses, and credentials rotate
   every 80 days.

   ```sh
   cd deploy/terraform/stackit
   cp terraform.tfvars.example terraform.tfvars   # set project_id
   tofu init && tofu apply
   ```

2. **Argo CD** ([`deploy/argocd/application.yaml`](deploy/argocd/application.yaml))
   deploys the Helm chart in [`deploy/helm/sovgate`](deploy/helm/sovgate) and
   keeps it in sync with `main`.

The chart runs non-root with a read-only file system, spreads pods across
zones, scales on CPU, keeps at least one pod during node drains, rolls out
without dropping capacity, gives streams 45 seconds to finish on shutdown, and
uses a NetworkPolicy so only the monitoring namespace reaches the admin port.
The ingress only routes `/v1`.

## Tests

```sh
make test               # unit tests
make test-integration   # also runs the store and limiter against PostgreSQL and Redis
```

- The store has one contract test suite that both the in-memory and the
  PostgreSQL implementation pass, including 50 parallel reservations against
  a budget that fits exactly 10.
- The Redis limiter is tested with two limiter instances on one Redis, like two
  replicas, and must not let more than the limit through.
- The gateway tests run against a fake OpenAI-compatible server: streaming,
  usage booking, redaction, block mode, quota, rate limit, failover, and that
  a failed request costs no tokens.
- The redactor is fuzzed: no Luhn-valid card number may survive a pass.
- CI runs lint, `govulncheck`, the tests with PostgreSQL and Redis service
  containers, the compose stack with the chaos test, `helm lint` with
  kubeconform, and `tofu validate`. Images are pushed to GHCR from `main`.

## Operations

- [`docs/runbook.md`](docs/runbook.md): what to do for each alert, key and
  token rotation, rollbacks.
- [`docs/decisions.md`](docs/decisions.md): why budgets are reserved up front,
  why failover stops at the first byte, why redaction uses checksums instead
  of a model, and other trade-offs.

## Layout

```
cmd/sovgate        gateway binary
cmd/mockllm        fake OpenAI-compatible server with runtime fault injection
internal/gateway   public API: auth, limits, redaction, budgets, streaming
internal/upstream  routing, failover, circuit breakers
internal/redact    personal data detection
internal/store     teams, keys, budgets, audit ledger (memory and PostgreSQL)
internal/ratelimit token buckets (memory and Redis)
internal/admin     management API
internal/metrics   Prometheus
internal/tracing   OpenTelemetry
deploy/            compose, Helm, Argo CD, OpenTofu for STACKIT, Grafana
```

## Not done yet

- `/v1/embeddings` goes through the same pipeline in principle but is not
  wired up.
- Redaction does not find names or postal addresses in free text; that needs
  an entity recognition model (see decision 3).
- Usage events are one table; at high volume it should be partitioned by
  month.

## License

MIT
