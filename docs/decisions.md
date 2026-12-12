# Design decisions

Short notes on the choices that shaped sovgate, and what I would change if
the requirements changed.

## 1. Reserve tokens before forwarding, settle after

**Problem.** A team's budget has to hold even if it sends 50 requests at the
same moment. Counting tokens only after the response would let all 50
through, because each one sees the old total.

**Decision.** Before forwarding, the gateway reserves `prompt estimate +
max_tokens` in one atomic step (`used + reserved + n <= limit`). After the
response it releases the reservation and books the real usage from the
upstream's `usage` block. In PostgreSQL the check and the increment are one
statement (an upsert whose update has a `WHERE used + reserved + n <= limit`),
so concurrent requests cannot both squeeze into the last bit of budget. The contract test runs 50 parallel reservations against
a limit that fits exactly 10.

**Trade-off.** A request that does not set `max_tokens` reserves the default
(1024), which can refuse requests that would have fit. I prefer a slightly
too strict budget to an overspent one. Actual usage can exceed the
reservation (a model may ignore `max_tokens`), and that is booked anyway:
cutting a response off halfway is worse for the user than a small overrun.

## 2. Fail over only before the first byte

**Problem.** If the primary backend fails, clients should not notice.

**Decision.** The router tries backends in the configured order and moves on
after a connection error, a timeout before headers, a 5xx or a 429. It hands
the response to the client only once an upstream has sent acceptable
headers. After that, the stream belongs to that backend: there is no safe
way to splice a second model's answer into half of the first one.

A circuit breaker per backend stops wasting time on a backend that is known
to be down. Without it every request during an outage would first wait for
the dead backend to time out. 429 moves the request on but does not trip the
breaker, because an overloaded backend is not a broken one.

Client cancellations release a half-open trial instead of counting as a
failure, otherwise impatient clients could open the breaker of a healthy
backend.

## 3. Redaction with patterns and checksums, not a model

**Problem.** Teams must not send customer data to a model by accident, and
the check runs on every request.

**Decision.** Regular expressions for emails, IBANs, card numbers, phone
numbers and IP addresses, with the checksum where one exists (IBAN mod 97,
Luhn for cards). The checksum is what makes it precise: a random 16 digit
order number almost never passes Luhn. Same value, same placeholder
(`[EMAIL_1]` everywhere), so the prompt still makes sense to the model.

**What it does not catch.** Names and addresses in free text. That needs a
named entity model, which would add latency and a dependency to every
request. Redaction is one function applied to each text segment of a
message, so a model based detector can be added later for teams that need
it. The fuzz test checks the one
property that must never break: no Luhn-valid card number survives a pass.

## 4. Readiness does not depend on the model backends

**Problem.** What should `/readyz` check?

**Decision.** Only the store. If the model backends are down, taking gateway
pods out of the Service or restarting them would not help anyone, and the
breakers already answer fast. If PostgreSQL is down the gateway cannot
authenticate or account, so the pod should not get traffic.

## 5. Two ports

The OpenAI-compatible API is on 8080, the admin API, health checks and
metrics on 8081. The ingress only routes `/v1` to 8080 and the
NetworkPolicy limits 8081 to the monitoring namespace, so the admin API is
never on the internet even if the admin token leaks.

## 6. Prompts are never logged

The audit log has request id, team, key id, model, backend, status, token
counts and which kinds of personal data were removed, never the text. That
keeps the gateway out of scope for most data retention questions and is
enough to answer "who used what, when, and how much".
