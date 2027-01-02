# Contributing to GG Scale

*Note: We are not accepting external pull requests at this time due to PR spam, but please feel free to file an issue or request a feature in our discussion board. The workflow below is for maintainers.*

GG Scale is GNU GPL v3 licensed; by contributing you agree your contribution
is licensed under the same terms.

## Local development

All make targets use plain `docker` / `docker compose`; any Docker engine works
(Docker Desktop, a Linux daemon, Colima).

1. Install Go 1.27.5+, Docker and `golangci-lint`.
2. `cp .env.example .env`
3. `make test-integration` runs the fast Testcontainers suite.
4. `make up` brings the basic stack up.
5. `curl localhost:8080/v1/healthz` should return `200`.
6. `make test-e2e` runs the exhaustive and live-stack suite.

The fleet feature (beta) has its k3s + Agones dev stack in a separate repo;
this repo's tooling covers GA features only. The Agones backend is the plugin
binary `ggscale-fleet-agones` (`FLEET_BACKEND=plugin:agones`), built from
`cmd/ggscale-fleet-agones`. `make build-agones-plugin` builds it into `bin/`.
`make test-plugins` runs it and the example plugin under the server's plugin
host, with a fake Kubernetes API. The server binary must not link the Agones
client, and a test in `cmd/ggscale-server` checks that.

The [docs](https://docs.ggscale.com/wiki/Home/) cover the architecture.

## Workflow

- Branch from `main`.
- Tests first: write a failing test before implementation. Use `testify/assert`,
  AAA pattern, table-driven tests where they fit. Test names describe behavior:
  `should_return_empty_when_no_items`.
- Run `make check` (lint + unit tests, the same gate as CI).
- Run `make templ-generate` and commit the regenerated `*_templ.go` files
  after changing a `.templ` file, and whenever the `github.com/a-h/templ`
  version in `go.mod` changes. Dependabot bumps it without regenerating, so
  regenerate on its branch before merging. CI fails when they are out of date.
- Open a PR. CI runs lint and unit tests, then integration and e2e tests.

## Database migrations

Migrations run when the server starts. During a deploy the release that prod
runs and the new release run against the same schema, and the release that prod
runs is also the rollback. So every migration must keep that release working.
In these rules, "the previous release" means the release that prod runs. Prod
can skip tags, so it is not always the tag before yours.

- Expand, then contract. Add new tables, columns, indexes and functions in one
  release. Remove the old ones in a later release, after no supported release
  uses them.
- A new column is nullable or has a default, so the previous release can still
  insert rows without it.
- Do not rename or drop a table, column or SQL function that the previous
  release reads, writes or calls. Add the new one, write to both (or keep both
  functions), and drop the old one in a later release. A function with a new
  argument list or return shape is a new function: keep the old signature until
  no supported release calls it (see `0054` and `0055`, which replaced one in
  place).
- New enum values and values that a wider `CHECK` constraint allows are added in
  one release and written only in a later release, after every supported
  release can read them. Otherwise a rollback reads rows it cannot parse.
- Build indexes on tables that can have traffic with
  `CREATE INDEX CONCURRENTLY IF NOT EXISTS` (and drop them with
  `DROP INDEX CONCURRENTLY`). A plain `CREATE INDEX` blocks writes to the table
  until the build ends. A migration file with several statements runs as one
  transaction and `CONCURRENTLY` cannot run in one, so the statement is the
  only one in its migration (see `0021`).
- Do not add a constraint or unique index that rows written by the previous
  release can break. First make every supported release write rows that meet
  the new rule, and clean up existing rows (`0018` removed duplicates before
  `0021` built its unique index). Otherwise the build fails, or the previous
  release gets errors for writes that used to work.
- To change a column's type or move data to a new column:
  1. Release N adds the new column and writes both columns.
  2. Backfill existing rows in small batches, each in its own short
     transaction. Do not backfill a large table in the startup migration: one
     transaction locks every row it touches until it commits, and it misses
     rows that the previous release writes while it runs.
  3. Check that no row is missing the new value before reads switch to it in
     release N+1. Drop the old column in a later release.
- A contract migration (one that drops or renames what an older release uses)
  also raises the release floor:
  `UPDATE schema_compat SET min_bundled_version = GREATEST(min_bundled_version, <N>);`.
  N is the newest migration in release R. R is the oldest release that does not
  use what you drop, and no release after R uses it. If a release before R has
  the same newest migration as R, set N to the number of your contract
  migration instead. A release that bundles less than N then
  refuses to start against the database, so a rollback past the contract fails
  at boot and not at runtime. Say so in the PR description. When only a new
  feature writes data that an earlier release handles wrongly, the server can
  raise the floor at startup when the feature switch is on (`RaiseFloor` in
  `internal/migrate`), so a rollback stays possible until the operator turns
  the feature on.
- Other contracts between releases follow the same rule. River job arguments
  only get new optional fields. A new job kind ships its worker one release
  before the first insert of that kind. A removed job kind keeps a worker that
  does nothing for one release, so queued jobs finish. NOTIFY payloads and
  advisory-lock keys change only by adding. A River upgrade that changes the
  River tables is a contract migration.
- If a change cannot follow these rules, it takes two releases. Say so in the
  PR description.

## Reporting issues

Use GitHub Issues. Include reproduction steps, the version (`git rev-parse HEAD`),
and relevant sanitized logs (`docker compose logs ggscale-server`).
