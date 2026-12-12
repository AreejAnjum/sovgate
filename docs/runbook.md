# Runbook

What to do when sovgate alerts fire, plus the routine operations. Every alert
in `deploy/compose/alerts.yml` links to a section here.

Useful commands (inside the cluster, or with `kubectl port-forward svc/sovgate-ops 8081`):

```sh
export ADMIN="Authorization: Bearer $SOVGATE_ADMIN_TOKEN"
curl -s -H "$ADMIN" localhost:8081/admin/v1/backends      # breaker state per backend
curl -s -H "$ADMIN" localhost:8081/admin/v1/teams         # teams and their limits
kubectl -n sovgate logs deploy/sovgate | jq 'select(.status >= 500)'
```

## Backend circuit open

`SovgateBackendCircuitOpen`: a backend failed `breaker.threshold` times in a
row. Requests for its models now go to the next route. If a model has no
other route, its requests fail with 502 until the backend recovers.

1. Check which models are affected: every model with this backend as its
   only route returns 502 now.
2. Look at the reason in the logs: `kubectl logs ... | jq 'select(.msg=="upstream unavailable")'`.
   - `timeout waiting for response headers`: the backend is overloaded or
     hanging. Check its own status page (STACKIT status for Model Serving).
   - `connection refused` or DNS errors: network or the backend is down.
   - `status 401`: the token for this backend expired or was rotated.
     The Secret is managed by OpenTofu; run `tofu apply` and restart the pods.
3. Nothing to do on the gateway side once the backend is healthy again: the
   breaker sends one trial request every `breaker.cooldown` and closes on
   success.

## High error rate

`SovgateHighErrorRate`: more than 5% of chat requests end with 5xx.

1. `sum by (code, backend) (rate(sovgate_requests_total{code=~"5.."}[5m]))`
   tells you whether one backend or the gateway itself is the source.
2. Code 502 with an empty backend: no backend was available, see above.
3. Code 503 `store_unavailable`: PostgreSQL is unreachable. Readiness fails
   too, so Kubernetes stops sending traffic. Check PostgreSQL Flex in the
   STACKIT portal and `kubectl get pods` for crash loops.
4. Code 500 from the gateway: look for `panic in handler` in the logs, it
   comes with a stack trace.

## Slow responses

`SovgateSlowFirstToken`: p95 time to first token above 5s.

- Compare `sovgate_upstream_duration_seconds` per backend. The gateway adds
  single digit milliseconds; if upstream time explains the latency, the
  backend is the bottleneck.
- Long prompts make the first token slow by design. Check whether one team
  started sending much larger prompts (`sovgate_tokens_total{kind="prompt"}`).
- If one backend is slow but not failing, consider moving it down in the
  model's route list.

## Team out of quota

`SovgateQuotaRejections`: a team's monthly budget cannot cover new requests.
This is the system working as intended; the team gets 429 `quota_exceeded`.

- Usage: `GET /admin/v1/teams/{id}/usage`.
- Raise the budget if the owner agrees:
  `curl -X PATCH -H "$ADMIN" .../teams/{id} -d '{"monthly_token_limit": 5000000}'`.
  Takes effect on the next request (up to `auth_cache_ttl` on other replicas).
- A request reserves `prompt estimate + max_tokens` up front. Teams that do
  not send `max_tokens` reserve `default_max_tokens` each; a team close to its
  limit can get more requests through by setting a realistic `max_tokens`.

## Rotate a leaked key

1. `DELETE /admin/v1/keys/{id}`. Other replicas stop accepting it within
   `auth_cache_ttl`.
2. Issue a new key for the team: `POST /admin/v1/teams/{id}/keys`.
3. Find out what the key was used for: the audit log has `key_id` on every
   request.

## Rotate the admin token

The admin token lives in the `sovgate` Secret. With OpenTofu:
`tofu apply -replace=random_password.admin_token`, then
`kubectl -n sovgate rollout restart deploy/sovgate`.

## Deploy and roll back

Deployments go through Argo CD from `deploy/helm/sovgate`. Rollouts use
`maxUnavailable: 0` and a 45s grace period so streams in flight can finish.
To roll back, revert the commit in Git; Argo CD syncs the previous version.
`argocd app rollback sovgate` works too but is overwritten by the next sync.
