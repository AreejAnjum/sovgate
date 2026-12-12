ADMIN_TOKEN ?= dev-admin-token-change-me
ADMIN       := http://localhost:8081/admin/v1
API         := http://localhost:8080/v1

.PHONY: build test test-integration lint vuln up down logs demo chaos fmt

build:
	go build -o bin/ ./cmd/...

test:
	go test -race -count=1 ./...

# Needs PostgreSQL and Redis, for example from `docker compose up -d postgres redis`.
test-integration:
	SOVGATE_TEST_DATABASE_URL=postgres://sovgate:sovgate@localhost:5432/sovgate?sslmode=disable \
	SOVGATE_TEST_REDIS_URL=redis://localhost:6379/1 \
	go test -race -count=1 ./...

lint:
	golangci-lint run ./...

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

fmt:
	gofmt -w .
	tofu fmt -recursive deploy/terraform

up:
	docker compose up -d --build

down:
	docker compose down -v

logs:
	docker compose logs -f sovgate

# Creates a team and a key, then sends one normal and one streaming request.
demo:
	@./scripts/demo.sh "$(ADMIN)" "$(API)" "$(ADMIN_TOKEN)"

# Breaks the primary model server and checks that traffic fails over.
chaos:
	@./scripts/chaos.sh "$(ADMIN)" "$(API)" "$(ADMIN_TOKEN)"
