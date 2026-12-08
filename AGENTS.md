# coder agent notes

- `cmd/coder`: interactive launcher, headless JSONL v1 and exit codes.
- JSONL uses the run's parent `thread_id` throughout; delegated messages and tool events carry optional `subtask_id` and `agent` attribution.
- `internal/workspace`: per-task Git worktrees and base revision records.
- `internal/t3`: threads3 adapter. Only this package may import `github.com/threads3/threads3/x/*`; the boundary test checks production and test imports.
- Pin threads3 to an exact Go pseudo-version. Do not add a local replace directive.
- Preserve the user's checkout; use a worktree by default and keep tests in temporary repositories and state directories.
- Keep code and comments in English; tests must not need provider credentials or external model endpoints.

```sh
test -z "$(gofmt -l .)"
go vet ./...
staticcheck ./...
go test -race -count=1 ./...
```
