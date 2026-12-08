## Summary

Explain why this change is needed in a few sentences.

## Checklist

- [ ] `gofmt -l .` prints nothing
- [ ] `go vet ./...`, `staticcheck ./...`, and `go test -race -count=1 ./...` pass
- [ ] Tests use disposable workspaces and no external model credentials
- [ ] The threads3 adapter boundary and exact dependency pin are preserved
- [ ] User-facing behavior and any JSONL compatibility changes are documented
