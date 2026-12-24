# Contributing to Coder

Start with [the quickstart](docs/quickstart.md) and [repository conventions](AGENTS.md). Please describe the user problem, expected outcome and a small reproduction. Replace real projects with disposable fixtures. Exclude credentials, operator tokens, private prompts, and customer files from issues and logs.

## Where to make changes

| Area | Entry point |
| --- | --- |
| CLI, local service and console | [cmd/coder](cmd/coder) |
| Task worktrees, patches and cleanup | [internal/workspace](internal/workspace) |
| Framework adapter and model settings | [internal/t3](internal/t3) |
| Desktop host | [desktop](desktop) |

Keep Coder-specific choices in this repository. Reusable capabilities can be proposed separately in [threads3](https://github.com/threads3/threads3). Only the adapter imports framework `x/*` packages. Pin a reviewed framework revision in go.mod and avoid local replace directives.

## Test your change

Use Go 1.26. Run the relevant packages first, then the repository checks before submitting. For macOS, use a temporary directory whose path contains no symbolic links.

```sh
export TMPDIR="$(cd "$(mktemp -d)" && pwd -P)"
export THREADS3_CONFIG_DIR="$TMPDIR/config"
export CODER_HOME="$TMPDIR/coder"
gofmt -l .
go vet ./...
go test -race -count=1 ./...
```

For console changes, use Node.js 22.12+ and Chrome or Chromium. Set CHROME_PATH if the browser is outside PATH. The browser harness starts an isolated service, a worker and a local model fixture. It needs no personal model credentials.

```sh
npm ci --prefix desktop --ignore-scripts
npm test --prefix desktop
node --test cmd/coder/console_i18n_test.js cmd/coder/console_markdown_test.js
node cmd/coder/console_e2e.js --no-baseline
```

The local command checks interactions and accessibility. CI also checks Linux screenshots and Electron packaging. Include screenshots in English and Simplified Chinese for visual changes, describe keyboard and phone behavior, and keep user text and tool output unchanged across language switches. State which checks passed, failed or were skipped.
