# gomcp: notes for agents

- One binary: `cmd/gomcp` (CLI and flags), `internal/serve` (stdio and HTTP transports, bearer auth, Host allow-list), `internal/tools` (the 14 tools; one file per area), `internal/version`.
- Every tool is registered with `add()` in `internal/tools/tools.go`: it returns plain text, and an error becomes an MCP tool error. Keep the 14 names stable. New mutating tools must pass `mutating=true` so `--read-only` covers them.
- External commands go through `run`/`output` in `internal/tools/exec.go`: no shell, values as `--opt=value`, a process group that is killed on timeout, and capped output. Never build a shell string from tool input outside the `bash` tool.
- The tools must build on linux, darwin and windows (`GOOS=... go vet ./...`). Linux-only behaviour has to degrade gracefully elsewhere.
- Prefer the standard library; the only direct dependency is the MCP Go SDK.
- Before you finish: `gofmt -w cmd internal`, `go vet ./...`, `go test -race ./...`.
