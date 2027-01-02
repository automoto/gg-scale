# Example fleet plugin

`ggscale-fleet-example` is the reference fleet plugin. Each start succeeds at
once with the address `127.0.0.1:7777`, and no game server runs. The
integration tests use it, and a plugin author can start from it.

The server starts the binary `ggscale-fleet-<name>` from `FLEET_PLUGIN_DIR`
for `FLEET_BACKEND=plugin:<name>` and for each name in
`FLEET_PROJECT_PLUGINS`.

## Plugin protocol version 2

Protocol version 2 lets a plugin serve project connections. A project
connection holds the address and the credentials of a cluster that a tenant
owns. The host sends the connection in each request, and the plugin runs the
call on that cluster and nowhere else.

The example is Go code in this module. It uses `internal/fleet/plugin`
(`ServeConfig`) and the types of `internal/fleet`, which Go code outside this
module cannot import. A plugin in another module or language implements the
gRPC service of `internal/fleet/plugin/proto/fleet.proto`, and it must also do
the work that the Go adapter in `internal/fleet/plugin/grpc.go` does for the
example. The text below says which parts the adapter does.

### Version negotiation

- The handshake is go-plugin over gRPC, with the magic cookie
  `GGSCALE_FLEET_PLUGIN=ggscale-v1`.
- The host offers versions 1 and 2, and go-plugin picks the highest version
  that both sides offer. `fleetplugin.ServeConfig(backend)` offers both.
  `fleetplugin.ServeConfig(backend, fleetplugin.ProtocolV1)` offers version 1
  only.
- A plugin at version 1 serves the platform default backend
  (`FLEET_BACKEND`) and nothing else. The host never sends it a connection. A
  call with a connection fails in the host before the host builds the
  request, and the caller gets "the fleet backend is not available".
- A plugin in `FLEET_PROJECT_PLUGINS` must negotiate version 2 and give a
  valid field list. If it does not, the server does not start.
- A plugin in `FLEET_PROJECT_PLUGINS` that is not also `FLEET_BACKEND` gets
  `GGSCALE_PLATFORM_DEFAULT=false` in its environment. A name in both lists
  runs as one process.
- The Go adapter refuses a request with a connection at version 1, and at
  version 2 when the backend does not implement `fleet.ConnectionBackend`
  (`FailedPrecondition`).
- The optional sidecar file `<binary>.manifest.toml` can set
  `protocol_version` to 1 or 2. Another value stops the start of the plugin.
  When the value is not the version that the handshake chose, the host logs a
  warning and uses the version of the handshake.

### Field list

A Go plugin implements `fleet.ConnectionBackend`: `Fields`,
`TestConnection` and `ForgetConnection`. The adapter serves `Fields` as the
`GetManifest` RPC.

- The host calls `GetManifest` one time after each start of the plugin
  process, also after a restart. The call has a time limit of 10 seconds, and
  the answer can have at most 1048576 bytes.
- The host refuses the whole list when one of these rules fails:
  - The list has at most 32 fields.
  - Each key matches `^[a-z][a-z0-9_]{0,63}$` and is unique in the list.
  - Each type is TEXT, SECRET, URL, CERTIFICATE, CHOICE or KEY_PAIR.
  - Each label is UTF-8 text of 1 to 64 bytes. Each help text is UTF-8 text
    of at most 256 bytes.
  - `max_length` is 0 to 65536. The value 0 means the default of the type.
  - Only a CHOICE field has options. It has 1 to 64 options, and each option
    is UTF-8 text of 1 to 128 bytes.
  - No label, help text or option has a control character or a character
    that changes the direction of the text.
- An empty list means that the plugin cannot serve a project connection. A
  refused list has the same effect, and the host logs a short form of the
  cause. In both cases the plugin still serves the platform default.
- The type decides where the host keeps a value. TEXT, URL, CERTIFICATE and
  CHOICE values are in `settings`. SECRET values are in `secrets`. A KEY_PAIR
  field has the key id in `settings[key]` and the secret key in
  `secrets[key]`.
- Set `locked_while_active` on each field that decides where a game server
  runs, for example the address or the namespace.
- Set `not_address` only on a field that cannot change where the plugin
  connects or which server TLS trusts. Your code must never use its value to
  build an address, a host name, a port, a region or an endpoint that selects
  a server, or the TLS trust. By default a field counts as part of the
  address: when an owner changes its value, the host asks for each secret of
  the connection again, so a stored secret never goes to a new target. When
  a key id of a KEY_PAIR field changes, the host always asks for its secret
  key again. The Agones plugin sets `not_address` on `namespace` only: its
  client takes the address from `api_url` and the TLS trust from
  `ca_certificate`.
- Only a TEXT or CHOICE field can have `not_address`. The host refuses a
  field list that sets it on a URL, CERTIFICATE, SECRET or KEY_PAIR field,
  and it has no effect on secret fields. Never put an address inside a
  secret field, for example a kubeconfig or a connection string. When an
  owner changes one secret, the host keeps the other stored secrets, so an
  address in a secret could send them to a new target.
- Make each field that chooses where the plugin connects (an address, a
  namespace or an endpoint) a plain setting, not a secret field. The host
  binds the secret config values of a fleet to the plain settings of its
  connection, so it sees only a change of a plain setting.
- A project plugin must implement `CleanupResolution`, which finds and ends a
  game server by the label of its start. The host uses it to end a server
  whose start did not write its reference. The call can come with no fleet
  config, so find the server by the project and the label only. The Go
  adapter sets `label_search` in the `GetManifest` answer when the backend
  implements it.
  The host does not start a plugin in `FLEET_PROJECT_PLUGINS` that answers
  `label_search` false.
- The host sets `allowed_ports` from `FLEET_CONNECTION_ALLOWED_PORTS`. Dial
  only those ports. With an empty list, dial only 443 and 6443.

The example has two fields: `api_url` (URL, required, locked while active)
and `token` (SECRET, required). With `GGSCALE_EXAMPLE_OPTIONAL_FIELD=1` it
also has `region_key` (SECRET, not required), so that the tests can clear an
optional secret. A real plugin does not read such a switch.

### The connection in each request

- `Allocate`, `Deallocate`, `Status`, `Watch`, `HealthCheck`,
  `CleanupResolution`, `ListServers` and `TestConnection` carry a
  `Connection`. A request with no connection is for the platform default.
- A `Connection` has the id, the version, the tenant id and the project id of
  the stored connection, its `settings`, its `secrets`, and `allowed_cidrs`.
- The host sets `allowed_cidrs` from `FLEET_CONNECTION_ALLOWED_CIDRS`. Each
  connection gets the same list, and a tenant cannot change it. The server
  accepts only networks inside the private ranges. An empty list opens no
  private network.
- Before `Allocate` the host checks that the connection belongs to the tenant
  and the project of the request, and before `CleanupResolution` that it
  belongs to the project. The Go adapter checks it again and answers
  `FailedPrecondition`.
- The host does not send a connection that lacks a value for a required
  SECRET or KEY_PAIR field. The Go adapter refuses such a request with
  `Unauthenticated` and the reason `missing_secret`. A plugin in another
  language must refuse it in the same way.
- On a call with a connection, use only the values of the connection. Do not
  fall back to the credentials, the namespace, the kubeconfig or the
  in-cluster config of the plugin process.
- `TestConnection` checks a connection that can have the id 0, before its
  first save. It must not use or fill a client cache. The answer has
  `reachable`, `credentials_ok` and `missing_permissions`. The host keeps at
  most 32 permission names, and only names that match
  `^[A-Za-z0-9 ._:/*-]{1,128}$` and hold no secret value of the connection.
- `ForgetConnection` names a connection id, and the plugin drops its cached
  client of that connection. The request has no connection and no secret. A
  project plugin gets `GGSCALE_PLUGIN_CLIENT_CACHE_SIZE` and
  `GGSCALE_PLUGIN_CLIENT_IDLE_TTL` in its environment for the size and the
  idle time of its client cache.

### The echo of the connection

- Each answer to a request with a connection has a `ConnectionEcho` with the
  `connection_id` and the `connection_version` of the request. A `NotFound`
  or `Unimplemented` status for such a request has the same `ConnectionEcho`
  as a status detail. The Go adapter sets both.
- The host compares the echo with the request. When the echo is missing or
  different, the host logs a warning with both ids and versions, and the call
  fails with the `plugin` class.
- For `Allocate`, a missing echo means that the game server can run on a
  cluster that the host does not know. The host keeps the backend reference
  of the answer and marks the allocation failed. The row stays live, so it
  counts for the live limit of the project. The host makes no retry, no
  cleanup call and no stop call, and it logs an error for an operator.
- For `Watch`, an update with a missing echo ends the stream with a failed
  update.
- The echo finds a plugin that never reads the connection field, for example
  a plugin built from a proto file without that field. It does not find a
  plugin that reads the field and then ignores it.

### Errors

For a call with a connection, the host never shows the text of a plugin
error. It maps the gRPC code, and for some codes an `ErrorReason` detail, to a
fixed class with a fixed text:

| gRPC code | `ErrorReason` | Class | Text |
| --- | --- | --- | --- |
| `PermissionDenied` | `address` | `address_refused` | The address of the backend is not allowed on this server. |
| `Unavailable` | | `unreachable` | The backend does not answer. |
| `Unauthenticated` | | `credentials` | The backend refused the credentials. |
| `Unauthenticated` | `missing_secret` | `credentials` | A required credential of the connection is missing. |
| `FailedPrecondition` | `permissions` | `permissions` | The credentials do not have the permissions that a game server start needs. |
| `FailedPrecondition` | `tls` | `tls` | The TLS check failed: check the CA certificate. |
| `DeadlineExceeded` | | `timeout` | The backend did not answer in time. |
| Each other code, and a reason that is not in this table | | `plugin` | The fleet plugin reported an error. The server log has the details. |

- `ResourceExhausted` means that the backend has no free game server now.
- When the deadline of the host call has passed, `DeadlineExceeded` and
  `Canceled` give the host its own context error.
- The host logs the plugin text with the connection id and version. It
  replaces each secret value of the connection with `[redacted]` and keeps at
  most 512 bytes. For a call on the platform default, the host keeps the
  plugin text.
- A Go plugin returns the errors `fleet.ErrConnectionAddressRefused`,
  `ErrConnectionUnreachable`, `ErrConnectionCredentials`,
  `ErrConnectionSecretMissing`, `ErrConnectionPermissions`,
  `ErrConnectionTLS` and `ErrConnectionTimeout`, also wrapped, and the
  adapter sets the code and the reason.

Do not use `NotFound` or `Unimplemented` for a problem of the connection, for
example a cluster that does not answer or credentials that do not work:

- `NotFound` on a stop (`Deallocate`, `CleanupResolution`) tells the host that
  the game server is gone. The host then ends the allocation row, and no
  later stop goes to a game server that still runs.
- `Unimplemented` tells the host that the plugin does not have the call. After
  a start whose answer was lost, an `Unimplemented` answer to
  `CleanupResolution` makes the host end the row, although the game server
  can run.
- On a call with a connection the host accepts these two codes only with the
  `ConnectionEcho` detail, and `NotFound` only on a stop. In each other case
  the call fails with the `plugin` class.

### Credentials

- Never write a credential to a log, to stderr, to a file, to the
  environment, to a command line, to an error text or to an answer. The
  values stay in the request and in the client that the plugin builds from
  it.
- Never log a request message or put it in an error. The generated messages
  print each field, also the secrets.
- The server does not start when `GRPC_BINARY_LOG_FILTER` is set together
  with `FLEET_PROJECT_PLUGINS`, because grpc-go would then write each message
  to a file.
- The host has a known limit here. When a plugin process stops, the host
  logs the last 4096 bytes that the plugin wrote to stderr, as they are. When a plugin fails at
  start, the start error has the last stderr line. The host removes no secret
  value from these lines, so a credential that a plugin prints to stderr can
  reach the server log.

### Network access

- Dial the cluster only through a dialer that checks each resolved address
  against the allow-list. In this module, parse `allowed_cidrs` with
  `netip.ParsePrefix` and set `net.Dialer.Control` to
  `netguard.Policy{Allowed: prefixes}.Control` (`internal/netguard`). The
  check runs for each connection after the name is resolved, so a name that
  resolves to another address at connect time is refused. A plugin in
  another module must make the same check.
- The policy always refuses cloud metadata, link-local, multicast,
  unspecified and broadcast addresses. It allows an address inside
  `allowed_cidrs`. It refuses each other private, loopback or reserved
  address, and it allows public unicast addresses.
- Do not use a proxy. Set `Proxy` of the HTTP transport to a function that
  returns nil: `http.DefaultTransport` reads `HTTPS_PROXY` from the
  environment. The check sees only the address that it dials, and through a
  proxy that is the address of the proxy. The host passes the proxy values to
  the Agones plugin.
- Report a refused address with the `address_refused` class.
