# GG Scale
[![DeepWiki](https://deepwiki.com/badge.svg)](https://deepwiki.com/automoto/gg-scale)

GG Scale is an open source platform for multiplayer games. It provides the features you need to build an online game:

1. Authentication and social - player accounts, friends, game sessions, lobbies, matchmaking, parties and chat (coming soon)
2. Networking - peer-to-peer relays, robust APIs, real-time connections using WebSockets
3. Data storage - game project settings, cloud saves, leaderboards, object storage (coming soon)
4. Management - a control panel, API and MCP for managing your projects and the platform itself
5. Dedicated servers (beta) - a flexible fleet backend that allows you to provision and manage virtual machines or containers using Agones on Kubernetes, or a plugin interface for other backend providers such as OpenStack (planned) and AWS (planned)

<img src="docs/dashboard.png" alt="GG Scale control panel" width="600">

## GG Scale Cloud

If you prefer a managed service, run your game on GG Scale Cloud and leave the hosting to us.

**[Try GG Scale Cloud →](https://ggscale.com)**

## Documentation

Full documentation is at [docs.ggscale.com](https://docs.ggscale.com/wiki/Home/): architecture, features, API routes, and onboarding guides.

The [HTTP API reference](https://docs.ggscale.com/api/) is generated from our OpenAPI Specification [`openapi.yaml`](openapi.yaml).

Connect your coding agent to the public docs MCP server so it can read the guides and the API reference:

```sh
claude mcp add --transport http ggscale-docs https://docs.ggscale.com/mcp
```

## SDKs

GG Scale provides a robust API that you can use from your preferred programming language or game engine. We also provide SDKs for convenience:

- Go: [ggscale-go](https://github.com/automoto/ggscale-go)
- C# (Unity, MonoGame, Godot): [gg-scale-sdk-C-Sharp](https://github.com/automoto/gg-scale-sdk-C-Sharp)

## Local development and quickstart

You need Docker and make. The tests also need Go 1.27.5 or later, the version in `go.mod`.

```bash
git clone https://github.com/automoto/gg-scale.git
cd gg-scale
cp .env.example .env
make up
curl -s localhost:8080/v1/healthz
```

The health check returns `"status": "ok"` with the server version and commit, and the header `X-API-Version: v1`.

`make up` starts the basic stack: `ggscale-server`, Postgres, and Mailpit, an SMTP catcher with a web UI at `http://localhost:8025`. If the Mailpit ports are already in use, set `MAILPIT_SMTP_PORT` and `MAILPIT_HTTP_PORT`.

## Control panel setup

1. Read the one-time token with `make bootstrap-token`. The compose stack writes the token to `./data/bootstrap.token`. The server logs show the file path, not the token.
   - `CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT` selects where the token goes: `file` or `log`. With `log`, the server prints the token to its logs, and each person who can read the logs can create the first admin. Read it with `docker compose logs ggscale-server | grep 'GG Scale bootstrap token'`.
   - Outside compose, the server writes the file only when `CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE` is set. With no file path, it prints the token to its logs.
   - Each app host makes its own token. Do first-run setup with one app host, then add the others.
2. Open `http://localhost:8080/v1/control-panel/setup`, create the first platform admin, and sign in.
3. Create an Account Tenant, a Game Project, and a publishable API key. Your game client sends the publishable key on every call as `Authorization: Bearer <api_key>`. Create a secret key only for a game server or backend, and never ship it in a game.

The [onboarding guide](https://docs.ggscale.com/wiki/onboarding/) has more information.

## Common commands

Run `make help` for the full list.

| Target | What it does |
|---|---|
| `make up` / `make down` / `make clean` | Basic dev stack (server, Postgres, SMTP). |
| `make bootstrap-token` | Print the control panel bootstrap token from `./data/bootstrap.token`. With the `log` output, it tells you to read the server logs. |
| `make test` | Unit tests with `-race`. |
| `make coverage` | Create `coverage/coverage.out` and `coverage/coverage.html`. |
| `make test-integration` | Integration tests (Postgres via Testcontainers). |
| `make test-e2e` | End-to-end suite against the running `make up` stack. |
| `make check` | Lint and unit tests, the same gate as CI. |

## Dedicated servers with Agones

The Agones backend runs as a plugin, a separate process named `ggscale-fleet-agones`. To use it, set `FEATURE_FLEET_ENABLED=true` and `FLEET_BACKEND=plugin:agones`.

- The official server image already has the plugin, in the default `FLEET_PLUGIN_DIR` (`/etc/ggscale/plugins`). If you run the server without the image, build the plugin with `make build-agones-plugin` and set `FLEET_PLUGIN_DIR=bin`. The group and others must not be able to write to that directory or to the binary.
- The old value `FLEET_BACKEND=agones` stops the server at start.
- The plugin name `agones` is reserved. Only that plugin gets the `AGONES_*` and `K3S_*` settings.
- A tenant needs the `fleet_plugin_backend` grant to use the cluster. Keep `AGONES_PROJECT_ISOLATION=true` when more than one Game Project shares it.
- The plugin can use the in-cluster config and a proxy. The server passes `KUBERNETES_SERVICE_HOST`, `KUBERNETES_SERVICE_PORT`, `KUBECONFIG` and the proxy variables (`HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY`, also in lowercase) to this plugin and to no other.
- The server puts the token from `K3S_SA_TOKEN` or `K3S_SA_TOKEN_FILE` in the environment of the plugin process.
- Exec credential plugins in a kubeconfig are not supported. Use a ServiceAccount token, or a kubeconfig with a static token or a client certificate.

`.env.example` lists all the cluster settings.

### Upgrade from the built-in Agones backend

Earlier releases ran Agones inside the server, with `FLEET_BACKEND=agones`. To upgrade:

- Put the plugin binary `ggscale-fleet-agones` in `FLEET_PLUGIN_DIR` before the first start of the new release. The server applies the migrations before it loads the plugin. If the binary is not there, the server applies the migrations and then does not start. The official image already has the binary.
- Change `FLEET_BACKEND=agones` to `FLEET_BACKEND=plugin:agones`. The server refuses the old value.
- Give `AGONES_PROJECT_ISOLATION` a value, `true` or `false`. If it has no value, the server does not start.
- The migrations rename the stored Agones fleets and servers to `plugin:agones`. They copy each enabled `fleet_agones_backend` grant to `fleet_plugin_backend`, at the same scope. They do not copy a disabled grant.
- The migrations do not change a `fleet_plugin_backend` grant that already exists. If such a grant is off at the same scope (tenant or project) as an enabled `fleet_agones_backend` grant, it stays off, and that tenant or project cannot use its Agones fleets until an operator turns it on. The server reads a project grant before the tenant grant, so a project with its own `fleet_plugin_backend` grant that is on can still use its fleets.
- There is no rollback. To go back, restore the backup from before the upgrade. The upgrade also needs the full stop of the [server encryption key upgrade](docs/server-encryption-key.md#upgrade-to-this-release): stop every host of the old release before the first host of the new release starts.

If a host of the old release still runs after the migrations, it can write a fleet or a server with the old backend name `agones`. Manual SQL can do the same. The new release does not use such a row. It does not start a server on that fleet or stop a server with that name, and the control panel and the management API refuse to change or delete it. To fix the rows, run this block as the migration role, which bypasses row level security. The block turns row level security off for its transaction, as the migrations do. A role without the bypass, such as the server role, gets an error and changes nothing.

```sql
BEGIN;
SET LOCAL row_security = off;
UPDATE fleets SET backend = 'plugin:agones', updated_at = now() WHERE backend = 'agones';
UPDATE game_server_allocations SET backend = 'plugin:agones' WHERE backend = 'agones';
COMMIT;
```

## Contributing and license

See [CONTRIBUTING.md](CONTRIBUTING.md). GG Scale is licensed under the [GNU GPL v3](LICENSE). See [NOTICE](NOTICE).
