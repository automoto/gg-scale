# Repository Instructions

## Code Quality

- Use early returns and keep nesting shallow.
- Write idiomatic Go.
- Keep code simple and concise. Avoid clever abstractions unless they remove real complexity.
- Handle errors explicitly. Avoid panics unless failure is truly unrecoverable at startup.
- Add comments only where extra context is useful.
- Prefer standard-library helpers such as `unicode.IsControl`, `unicode.IsSpace`, and `net/mail.ParseAddress` over bare ASCII numeric literals or hex constants like `0x20`.
- Write sizes and limits as whole numbers, for example `65536` or `int64(1073741824)`. Do not use bit-shift expressions such as `64 << 10` or `1 << 20`. Do not use string tricks such as `note[1:]` to reuse a constant. Write the plain value.
- Run `make lint` (`golangci-lint`) after significant new code. All code must pass it.

## Testing Conventions

- Write failing tests before implementation for new features, then write the minimal code to pass.
- Use Arrange-Act-Assert structure.
- Prefer one assertion per test when practical.
- Name tests for behavior, for example `should_return_empty_when_no_items`.
- Use `github.com/stretchr/testify/assert` for test assertions.
- Use table-driven tests where they keep coverage concise.
- Testing: `make test` for unit tests, `make test-integration` for the fast Testcontainers suite, `make test-e2e` for the full suite against `make up`. End to end tests take longer to run so don't run them as frequently as unit tests.
- Browser tests: `make test-ui` (Playwright in Docker, Chromium desktop and phone only). While you iterate, narrow the run with `UI_ARGS='--grep <pattern>'` and one `--project`. Run the full set once before you report. Screenshot baselines are not committed: on a new clone, run `make test-ui-update` once before you change the UI, so later runs compare against them. CI runs only the `@smoke` tests (`make e2e-ui`), which take no screenshots.

## Long-running Commands

- Do not wait for a command with a shell loop that checks `pgrep -f` or `pkill -f` for a pattern that is also in the loop's own command line, for example `until ! pgrep -f "make test-ui"; do sleep 5; done`. The loop finds itself and never ends.
- Run long commands (`make test-ui`, integration suites, Docker builds) in the background and wait for the completion notification. Or write output to a log file and wait for its final line.
- Give every wait loop a limit, for example a maximum number of tries. macOS has no `timeout` command.
- Do not wait by running `sleep` commands (for example `sleep 890`). They can be moved to the background and keep running after you stop.
- Before you report, make sure that no wait loop or background command that you started is still running.

## Repository Rules

- Match the Go version declared in `go.mod`. Do not bump it without asking.
- Never edit an applied migration. Add a forward migration instead.
- Migrations must keep the previous release working (expand now, contract in a later release). See "Database migrations" in `CONTRIBUTING.md`.
- Do not put milestone, phase, or task numbers in code, identifiers, comments, or file names. They belong in docs only.
- Features must work with minimal config for self-hosters.
- Maintain derived and counter state in the Go write paths, not in database triggers.
- `make openapi` regenerates `openapi.yaml`. Do not edit it by hand.
- `make templ-generate` regenerates the `*_templ.go` files. Do not edit them by hand. Run it and commit the output after changing a `.templ` file and whenever the `github.com/a-h/templ` version in `go.mod` changes, including Dependabot bumps. CI fails when they are out of date.
- Frontend (control panel and player UI): self-hosted assets only. No CDN, no Tailwind or Alpine, no inline `<script>` or `<style>`. One exception: when `TURNSTILE_SITE_KEY` and `TURNSTILE_SECRET_KEY` are set, the four public forms that mail a typed address and the two login forms load the Cloudflare Turnstile script (`webassets.TurnstileWidget`, CSP opened by `webutil.AllowTurnstile` on those routes only).
- After completing a task, update the planning document that tracks it so completed work is marked done.

## Formal Models

- `specs/quint` has Quint models of protocols that check and write in separate steps. `specs/quint/README.md` lists them. `make quint` checks them (needs Node.js and Java 21 or later; a full run with the default of 4 jobs took 38 minutes, measured while integration tests ran on the same computer). `make quint-docker` runs the same checks in Docker. `QUINT_JOBS=<n>` sets the checks that run at the same time (each uses 2 cores), and `QUINT_FILTER=<part of a module name>` runs only those modules.
- When you change a function that a model names, change the model in the same pull request.
- To model another protocol, follow `specs/quint/WORKFLOW.md`.

## Cloud Agent Environment

- `.cursor/Dockerfile` provides pinned Go, Docker Engine/CLI, and `golangci-lint` versions plus Compose. It configures the `fuse-overlayfs` storage driver and Docker access for the Cloud Agent user.
- `.cursor/install.sh` creates `.env` and warms Go caches during environment builds. `.cursor/start.sh` boots `dockerd` (there is no systemd), opens the legacy iptables `FORWARD` policy so container-to-container traffic works, and prepares `./data` for the server bind mount.
- The start hook leaves the Docker daemon ready. Use `make up`, `make test-integration`, `make test-e2e`, etc.
- The server container runs as the distroless `nonroot` uid, so the control-panel bootstrap token is written `0600` as uid 65532 and stays owned by that uid so the server can overwrite it on restart. Read it with `make bootstrap-token`. With the `file` output (the compose default), the server logs show the token file path, not the token. With `CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log`, there is no file and the server logs show the token.
