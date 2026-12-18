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

Console (`cmd/coder/console*.js|css|html`) changes:

```sh
node --test cmd/coder/console_i18n_test.js cmd/coder/console_markdown_test.js
npm ci --prefix desktop   # once; provides axe-core for the browser harness
CHROME_PATH="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" node cmd/coder/console_e2e.js --no-baseline
```

- Every new `t('...')` string needs a zh-CN entry in `console_i18n.js`.
- The dark-shell visual baseline is rendered on Linux CI; use `--no-baseline` on macOS (font rasterization differs). When the empty-home look changes intentionally, regenerate `cmd/coder/testdata/console-empty-dark.png` with `node cmd/coder/console_e2e.js --write-baseline` in a Linux environment matching CI. Validated regeneration recipe (arm64 podman machine works): debian:bookworm + chromium + xvfb + gcc + fonts-liberation(2)/dejavu/noto-cjk/noto-color-emoji — but NOT fonts-noto-core. Noto Sans otherwise wins fontconfig resolution for system-ui while CI renders DejaVu Sans, which skews every text edge past the 2% pixel tolerance (measured 27955 vs 7985 differing pixels on the same DOM). Before trusting a regeneration environment, replay the committed baseline against unmodified HEAD console code (`git checkout -- .` in a scratch copy); only write the new baseline if that validation passes. Rootless podman containers cannot create the user namespaces bubblewrap needs, so the harness's sandboxed tool steps exit 1 unless the container runs with `--privileged` (a local, throwaway test container); the pixel comparison itself is unaffected. Caveat measured on the dense redesign: the recipe reproduces sparse pages within tolerance, but glyph-edge rasterization drift between the container Chromium and CI's newer Chrome scales with text coverage (40523 vs 27648 allowed differing pixels on the denser empty home). For text-dense pages prefer CI-native capture instead: the harness prints the mismatching shot as ACTUALSHOTB64 in the failure log; decode it, verify the layout is visually identical, and adopt it as the baseline.
- Known issue (threads3 `x/code`): the offline (non-read-restricted) sandbox only redirects `GOCACHE` into task scratch when reads are restricted, so on macOS sandboxed `go test` fails writing `~/Library/Caches/go-build` and `TestServiceControlScanAndIntake` fails locally. Planned fix: in offline mode redirect only `GOCACHE` when the effective cache is not sandbox-writable, then bump the threads3 pin.
- Known issue (patch hygiene): untracked Python bytecode caches (`__pycache__/*.pyc`) produced by verification commands are included in `patch.diff` as binary files; hygiene currently excludes only virtualenv trees.
- On macOS, run Go tests with a symlink-free temp dir (`TMPDIR=/private/tmp/<dir>`); `/var` -> `/private/var` breaks workspace path identity checks. Non-UTF-8 filename tests still fail on APFS.
