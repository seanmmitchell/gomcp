# gomcp: notes for agents

- One binary: `cmd/gomcp` (CLI and flags), `internal/serve` (stdio and HTTP transports, bearer auth, Host allow-list), `internal/tools` (the 20 tools; one file per area; background jobs in `jobs.go`/`jobtools.go`, `wait_for` in `wait.go`, the `Audit` interface and `audit_log` in `audit.go`), `internal/audit` (the GORM audit store for SQLite and PostgreSQL, goose migrations embedded per dialect under `migrations/`), `internal/version`.
- Every tool is registered with `add()` in `internal/tools/tools.go`: it returns plain text, and an error becomes an MCP tool error. Keep the names in `Names` stable. New mutating tools go in `Mutating` so `--read-only` covers them. `add()` also writes every call to the audit store.
- External commands go through `run`/`output` in `internal/tools/exec.go`: no shell, values as `--opt=value`, a process group that is killed on timeout, and capped output. Never build a shell string from tool input outside the `bash` tool.
- The tools must build on linux, darwin and windows (`GOOS=... go vet ./...`). Linux-only behaviour has to degrade gracefully elsewhere.
- Prefer the standard library. Direct dependencies: the MCP Go SDK, GORM with pure-Go SQLite (glebarez, no cgo) and pgx Postgres drivers, goose, go-udiff. Keep builds `CGO_ENABLED=0`.
- Schema changes: add a new numbered goose file in both `internal/audit/migrations/sqlite` and `postgres`; never edit an applied one.
- Job tests need tmux for the tmux backend (skipped without it); `GOMCP_TEST_POSTGRES_DSN` enables the Postgres audit test.
- Branches: pull requests target `dev` (squash-merged); `main` only receives release merges from `dev`, and releases are `v*` tags on `main` (`docs/releasing.md`). The rulesets live in `.github/rulesets/`: renaming a CI job or changing its matrix means updating the required checks in `dev.json` and `main.json`.
- The repository is public: never commit secrets, hostnames, tokens or other private details in code, tests, docs or commit messages.
- Before you finish: `gofmt -w cmd internal`, `go vet ./...`, `go test -race ./...`.
