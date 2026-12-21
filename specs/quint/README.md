# Quint models

[Quint](https://quint-lang.org) is a specification language with a model
checker. A model is a small state machine: the state, the steps that change
it, and the properties that must hold in each state. The checker tries every
order of the steps, including the orders that tests almost never hit: a
request that stops between two statements, a response that is lost after a
commit, a lease that ends while a call is open.

This directory has three models of gg-scale protocols. Each model follows the
Go and SQL code step by step and names the function that each step comes from.
`WORKFLOW.md` gives the steps to model another protocol, and `template.qnt`
is a small model to start from.

| Model | Code | Scope |
| --- | --- | --- |
| `connection_cap.qnt` | `internal/ratelimit/leased_connection_cap.go`, `postgres_connection_cap.go` | Two processes share a CCU ceiling through leased grants in Postgres. |
| `player_sessions.qnt` | `internal/httpapi/auth.go`, `auth_account.go`, `auth_password_reset.go`, `internal/db/queries/auth.sql` | Login, refresh-token rotation, logout and the paths that revoke every session, as interleaved READ COMMITTED transactions. |
| `matchmaker.qnt` | `internal/matchmaker/worker.go`, `pgqueue.go`, `internal/db/queries/matchmaker.sql`, `internal/jobs/matchmaker_gc.go`, `matchmaker_resolutions.go` | Two workers claim tickets, start a server and commit a match, with cancel, the claim sweeper, crashes and the two cleanup jobs. |

## Run

```sh
make quint
```

This runs `specs/quint/check.sh`. It needs Node.js and Java 21 or later. The
first run downloads Quint 0.35.0 and the Apalache distribution, which contains
the TLC model checker. A full run takes about 4 minutes on 4 cores.
`make quint-docker` runs the same checks in Docker, on a computer that has no
Node.js and no Java.
`./check.sh matchmaker` runs only the modules whose name contains that word.

Each line of `check.sh` has an expected result. `ok` means that TLC visited
every reachable state of the model and the invariants hold. `violation` means
that TLC must find a counterexample: these lines record the open findings
below. When a finding is fixed in Go, change the constant of the `_current`
module and change the line to `ok`.

To see a counterexample:

```sh
npx @informalsystems/quint@0.35.0 verify connection_cap.qnt \
  --main=connection_cap_current --invariant=leaseCoversLocalGrant \
  --backend=tlc --verbosity=3
```

TLC prints the shortest sequence of steps that breaks the invariant, with the
full state after each step.

## Findings

Each finding has a test in Go that replays the counterexample against the
real code. The tests fail today, so they are skipped with a `known gap`
message. This is the same convention as the skipped tests for the open email
takeover paths.

### 1. A lost `Sync` response leaves the local allocation above the store row

`LeasedConnectionCap` keeps `grant.allocated` when `store.Sync` returns an
error. If the transaction committed and only the response was lost (the 500 ms
operation timeout, or a dropped connection after `COMMIT`), the store row now
has a smaller allocation than the process. The store gives the difference to
other processes, and the first process continues to admit from its old
allocation. A later `Renew` extends the stale local grant, because `Renew`
does not compare allocations.

TLC finds two paths:

- `reclaim` in `Release` (8 steps).
- `Sync` in `Acquire` after the local grant expired, then a good renewal
  (12 steps). The first version of the proposed fix covered only `reclaim`,
  and TLC found this second path in the fixed model.

Effect: the region admits more than the ceiling, by about one grant block for
each process and tenant. It does not correct itself until the process uses
all of the stale headroom.

Test: `TestLeasedConnectionCap_region_stays_under_the_ceiling_when_a_sync_response_is_lost`
admits 233 and 226 connections against a ceiling of 200.

Proposed fix (`SYNC_ERROR_DROPS_HEADROOM`): when `Sync` returns an error, set
`grant.allocated = grant.used`. The store never allocates less than `used`,
so this is safe for each outcome. The cost is one more `Sync` on the next
admission.

### 2. `Renew` does not restore a grant that expired in the store

`postgresGrantStore.Renew` updates only rows with `expires_at > now`. If a
process could not reach the store for longer than the lease (45 s), its row
is expired, `Renew` returns no row for it, and `renewAll` does nothing. The
next `Sync` of another process deletes the row. From then on the store does
not count the connections of the first process, and other processes can admit
up to the full ceiling again. The row comes back only when the first process
runs `Acquire` for that tenant.

Test: `TestLeasedConnectionCap_renewal_restores_a_grant_that_expired_in_the_store`
admits 300 connections against a ceiling of 200.

Proposed fix (`RENEW_RESYNCS`): in `renewAll`, for each tenant that `Renew`
did not return, call `Sync` with `Requested: 0` and take its result. The
`partial` label of `ggscale_connection_cap_grant_sync_total` already counts
this case.

### 3. Logout with a rotated refresh token leaves the successor token live

`RevokeSessionByRefreshHash` matches only a row with `revoked_at IS NULL`. For
a token that rotation already revoked it changes 0 rows, and `authLogout`
answers 204. The successor token stays usable. Refresh treats the same token
as theft and revokes every session; logout does not. If a thief rotates a
stolen token and the owner then logs out, the owner gets a success answer and
the thief keeps a live session.

Test: `TestAuthLogout_should_end_the_session_when_the_token_was_rotated`
(integration): the successor token still refreshes with 200.

Proposed fix (`LOGOUT_OF_ROTATED_IS_REUSE`): when logout gets a token with
`revoked_reason = 'rotated'`, run the reuse path of refresh
(`RevokeActivePlayerSessions` and the epoch bump).

### 4. A lost commit response makes the worker deallocate a live match server

In `commitFleetAllocation`, an error from the match commit runs
`discardOrphanMatch`: deallocate the server and delete the match row. If the
transaction committed and only the response was lost, the tickets are
`matched` with the address of the server that the worker now deallocates.

Test: `TestWorkerKeepsFleetAllocationWhenCommitResponseIsLost`.

Proposed fix (`VERIFY_BEFORE_DISCARD`): after a commit error, read the tickets
again. If they are matched with this match id, keep the server and continue
as for a good commit.

## Design decisions that the models record

- `revokeAllEndsOlderAccessTokens` fails for `player_sessions_current`.
  Change-password revokes refresh tokens but does not bump `session_epoch`,
  so each access token from before the change stays valid for up to 15
  minutes. `TestChangePassword_full_flow` requires this for the token of the
  caller. Password reset and reuse detection do bump the epoch.
- An established connection is never dropped to repair the count, so after a
  store outage the region can be above the ceiling. `noFaultNoOverAdmission`
  therefore claims the ceiling only while no store call has failed.

## What the models confirm

TLC visits every reachable state of each model (between 100 000 and 1.5
million states) and finds no violation of these properties in the current
code:

- Connection cap: with no store fault, the region never admits more than the
  ceiling; `localGrantValidity` always ends before the store lease
  (`leaseCoversLocalGrant`, once finding 1 is fixed); emergency admissions
  are bounded.
- Sessions: after a revoke-all commits, no session from before it can refresh,
  for every interleaving of login, refresh and the revoke. Rotation keeps at
  most one usable token for each login.
  `player_sessions_no_generation` is the code before sessions stored
  `session_generation`: TLC finds that race in 6 steps.
- Matchmaker: a match commits for its whole group or not at all; a matched
  ticket points to a running server while its match is live; each running
  server has an owner that will end it (a worker, a resolution row or a
  committed match), also when a worker crashes at any step; a ticket fails on
  the last attempt and not before.

## Limits

- A model is written by hand. A pass says that the model is correct for its
  small bounds (two processes, a ceiling of 4, three tickets). It does not
  prove the Go code. The replay tests are the link between the two.
- Each model lists at its top what it leaves out.
- When you change a function that a model names, change the model in the same
  pull request.
- `quint run` (random simulation) found only the shortest counterexample.
  Use `quint verify --backend=tlc`. The default Apalache backend did not
  finish on these models in 10 minutes.

## Candidates for more models

These have the same shape (leases, claims, or checks and writes in separate
statements) and are not modelled yet: party queue entries
(`internal/matchmaker/party_entries.go`), relay allocations
(`internal/relay/allocation.go`), email challenges, and quota counters.
