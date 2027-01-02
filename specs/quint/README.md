# Quint models

[Quint](https://quint-lang.org) is a specification language with a model
checker. A model is a small state machine: the state, the steps that change
it, and the properties that must hold in each state. The checker tries every
order of the steps, including the orders that tests almost never hit: a
request that stops between two statements, a response that is lost after a
commit, a lease that ends while a call is open.

This directory has models of gg-scale protocols. Each model follows the
Go and SQL code step by step and names the function that each step comes from.
`WORKFLOW.md` gives the steps to model another protocol, and `template.qnt`
is a small model to start from.

| Model | Code | Scope |
| --- | --- | --- |
| `connection_cap.qnt` | `internal/ratelimit/leased_connection_cap.go`, `postgres_connection_cap.go` | Two processes share a CCU ceiling through leased grants in Postgres. |
| `player_sessions.qnt` | `internal/httpapi/auth.go`, `auth_account.go`, `auth_password_reset.go`, `internal/db/queries/auth.sql` | Login, refresh-token rotation, logout and the paths that revoke every session, as interleaved READ COMMITTED transactions. |
| `matchmaker.qnt` | `internal/matchmaker/worker.go`, `pgqueue.go`, `internal/db/queries/matchmaker.sql`, `internal/jobs/matchmaker_gc.go`, `matchmaker_resolutions.go` | Two workers claim tickets, start a server and commit a match, with cancel, a ban, the claim sweeper, crashes and the two cleanup jobs. |
| `credential_budget.qnt` | `internal/tenant/middleware.go`, `cache.go`, `internal/ratelimit/badkey.go`, `internal/httpapi/realtime_ticket.go` | The budget of one source address for API keys and realtime tickets that do not exist, with requests at the same time. |
| `two_factor_lock.qnt` | `internal/twofactor/verify.go`, `internal/controlpanel/twofactor.go`, `internal/players/twofactor.go`, `internal/db/queries/control_panel_totp.sql`, `player_totp.sql` | The count of wrong two-factor codes and the lock after it, with requests at the same time, the end of a lock, and a code that was used before. |
| `two_factor_setup.qnt` | `internal/controlpanel/twofactor.go`, `internal/players/twofactor.go`, `internal/db/queries/control_panel_totp.sql`, `player_totp.sql` | Setup, confirm, disable and new backup codes of two-factor sign-in, for the owner and a second person who has only the session. |
| `sign_in_epoch.qnt` | `internal/controlpanel/login.go`, `auth.go`, `twofactor.go`, `password_reset.go`, `account.go`, `users_admin.go`, `internal/players/account.go`, `twofactor.go`, `account_password_reset.go`, `internal/db/queries/control_panel_users.sql`, `control_panel_totp.sql`, `player_accounts.sql`, `player_totp.sql` | A sign-in to the control panel or the player website while a password reset, a password change, a disable or the start of two-factor sign-in runs. |
| `email_code_attempts.qnt` | `internal/controlpanel/verify.go`, `internal/players/account.go`, `internal/httpapi/auth.go`, `auth_password_reset.go`, `internal/db/queries/control_panel_users.sql`, `player_accounts.sql`, `email_challenges.sql`, `auth.sql` | The attempt counters of one email code (control panel, player website, game API, password reset), with requests at the same time, the end of a lock and a request for a new code. |
| `first_run_setup.qnt` | `internal/controlpanel/bootstrap.go`, `login.go`, `internal/db/queries/control_panel_users.sql` | First-run setup of the control panel: the start of two app hosts, each with its own bootstrap token, the setup page, and two setup requests, as interleaved READ COMMITTED transactions. |
| `secret_seal.qnt` | `internal/secretseal/store.go`, `datakey.go`, `internal/secretconvert/secretconvert.go`, `tables.go`, `internal/db/queries/server_secrets.sql`, `secret_conversion.sql` | The first start of the release that seals the secrets: two new hosts, one host of the old release, requests, crashes, a wrong root key and a backup. |
| `key_rotation.qnt` | `internal/secretseal/store.go` (`checkRootKey`, `reseal`), `internal/db/queries/server_secrets.sql` (`ResealServerSecret`) | A change of the root key in two deploys, with the same or another new key on the second host, and the design choices that the code did not take. |
| `account_link.qnt` | `internal/httpapi/auth.go`, `auth_link.go`, `auth_password_reset.go`, `internal/players/invite.go`, `account.go`, `internal/controlpanel/players.go`, `internal/db/queries/player_accounts.sql`, `player_bans.sql` | The link between a player and a player account for one address: the verify of a code in a game, the accept of an invite, the verify of the player website and a tenant ban, as interleaved READ COMMITTED transactions. |
| `fleet_connection.qnt` | `internal/fleet/manager.go` (`Allocate`, `endNotUsed`, `openForStart`, `cleanupTry`, `cleanupAfterMarkReadyFailure`, `markFailed`, `Deallocate`, `stopServer`, `release`), `target.go` (`startTarget`, `checkGrant`, `checkConnection`, `stopTarget`), `fleets.go` (`configAD`, `connectionSealTarget`), `store.go` (`InsertPending`, `recheckConnection`, `MarkFailed`, `MarkNotUsed`), `plugin/errors.go` (`checkEcho`), `internal/rbac/rbac.go` (`FeatureEnabled`, `FeatureGrantedTx`), `connection_admin.go` (`UpdateConnection`, `TestChangeValues`, `checkLockedFree`, `DeleteConnection`, `lockForChange`, `ConnectionGrantOff`), `admin.go` (`UpdateFleetWithConnection`, `setFleetConnectionTx`, `checkConnectionTarget`, `updateFleetTx`, `DeleteFleet`, `RestoreFleet`), `operator_release.go` (`OperatorRelease.Release`), `internal/jobs/fleet_connections.go` (`stopRevokedConnections`, `revokedRows`), `internal/db/queries/fleet.sql`, `fleet_connections.sql` | Two starts on a project fleet connection, the stop of the allocation row, lost and unnamed plugin answers, the two grants and their cache, the change and the delete of the connection, the move, delete and restore of the fleet, the seal of the fleet config to its target, the stop after the removal of either grant and the release of a row that did not use its connection. |
| `fleet_release.qnt` | `internal/fleet/manager.go` (`Deallocate`, `stopServer`, `release`), `store.go` (`Release`, `runCommitHook`), `admin.go` (`DeallocateServer`), `operator_release.go` (`OperatorRelease.Release`, `tryStop`, `stillUnstoppable`, `unstoppable`), `job_calls.go` (`noted`, `notePluginEnd`, `JobPluginCallFailed`), `internal/jobs/fleet_connections.go` (`stopRow`), `internal/db/queries/fleet.sql` (`ReleaseAllocation`, `MarkAllocationNotUsed`, `ReleaseAllocationByOperator`), `fleet_connections.sql` (`RecordAllocationStopFailure`, `ResetConnectionStopFailures`) | The end of one allocation row: two owners and the cleanup job stop it, a platform admin releases it, the cluster stops answering, and a plugin update makes the stored values unfit. |
| `connection_secret.qnt` | `internal/fleet/connection_admin.go` (`UpdateConnection`, `TestChangeValues`, `prepareChange`, `mergeConnectionValues`, `settingChanged`, `secretsForAddress`, `checkClearSecrets`), `internal/db/queries/fleet_connections.sql` (`UpdateFleetConnection`) | The secret rule of a change of a connection: two owners change one connection at the same time. |
| `fleet_lanes.qnt` | `internal/jobs/fleet_lanes.go` (`runLanes`, `pickTenant`, `othersWait`, `runLane`, `orderLanes`, `compareTurns`), `fleet_connections.go` (`sweepConnections`, `partEnds`), `tenants.go` (`shuffledTenantIDs`) | The order of the connection work of the cleanup job in one part, over three runs, with clusters that do not answer. |

## Run

```sh
make quint
```

This runs `specs/quint/check.sh`. It needs Node.js and Java 21 or later. The
first run downloads Quint 0.35.0 and the Apalache distribution, which contains
the TLC model checker. `check.sh` runs four checks at the same time, and
`tlc.json` gives each check a heap of 2 GB and 2 worker threads.
`make quint QUINT_JOBS=2` (or `JOBS=2`) runs two checks at the same time
(4 cores).
A full run (363 checks) took 38 minutes with the default of 4 jobs, on a
computer that ran integration tests at the same time, and about 45 minutes
with `QUINT_JOBS=2`. `account_link_current` alone takes about 7 minutes.
The 75 checks of the four fleet models take about 11 minutes with 2 jobs.
`make quint-docker` runs the same checks in Docker, on a computer that has no
Node.js and no Java. It takes `QUINT_JOBS` too.
`./check.sh matchmaker` runs only the modules whose name contains that word.

Each line of `check.sh` has an expected result. `ok` means that TLC visited
every reachable state of the model and the invariants hold. `violation` means
that TLC must find a counterexample: these lines record the open findings
below, the design decisions, the code before each fix, and the states that a
model must reach. When a finding is fixed in Go, change the constant of the
`_current` module and change the line to `ok`. Keep the code before the fix
as a module with the constant off, with its `violation` line.

To see a counterexample:

```sh
npx @informalsystems/quint@0.35.0 verify connection_cap.qnt \
  --main=connection_cap_before --invariant=leaseCoversLocalGrant \
  --backend=tlc --verbosity=3
```

TLC prints the shortest sequence of steps that breaks the invariant, with the
full state after each step.

## Findings

Each finding has a test in Go that replays the counterexample against the
real code, except finding 19. The tests of the open findings fail today,
so they are skipped with a `known gap` message. This is the same convention as the skipped tests
for the open email takeover paths. A fixed finding keeps its number and says
how it was fixed. Its test runs, and a module with the constant of the fix
off keeps the code before the fix.

### 1. Fixed: a lost `Sync` response left the local allocation above the store row

`LeasedConnectionCap` kept `grant.allocated` when `store.Sync` returned an
error. If the transaction committed and only the response was lost (the
operation timeout, or a dropped connection after `COMMIT`), the store row had a
smaller allocation than the process. The store gave the difference to other
processes, and the first process continued to admit from its old allocation.
TLC found two paths: the `Sync` in `Release` (8 steps), and the `Sync` in
`Acquire` after the local grant expired, then a good renewal (12 steps).

Effect: the region admitted more than the ceiling, by about one grant block for
each process and tenant.

Fix (`SYNC_ERROR_DROPS_HEADROOM`): when `Sync` returns an error, `sync` sets
`grant.allocated` to the used count. The store never allocates less than that,
so this is safe for each outcome. `connection_cap_before` is the code before
the fix.

Test: `TestLeasedConnectionCap_region_stays_under_the_ceiling_when_a_sync_response_is_lost`
runs. Before the fix it admitted 233 and 226 connections against a ceiling of
200.

### 2. Fixed: `Renew` did not restore a grant that expired in the store

`Renew` updates only a row that is still live. When the store was away for
longer than the lease (45 s), the row expired, `Renew` returned no row for it,
and `renewAll` did nothing. The next `Sync` of another process deleted the row.
From then on the store did not count the connections of the first process.

Fix (`RENEW_RESYNCS`): for each tenant that `Renew` did not return, `renewAll`
runs a full `Sync` (`restoreGrant`).

Test: `TestLeasedConnectionCap_renewal_restores_a_grant_that_expired_in_the_store`
runs. Before the fix it admitted 300 connections against a ceiling of 200.

### 3. Fixed: logout with a rotated refresh token left the successor token live

`RevokeSessionByRefreshHash` matches only a row with `revoked_at IS NULL`. For
a token that rotation already revoked it changed 0 rows, and `authLogout`
answered 204. The successor token stayed usable. Refresh treats the same token
as theft and revokes every session; logout did not. If a thief rotated a
stolen token and the owner then logged out, the owner got a success answer and
the thief kept a live session.

Fix (`LOGOUT_OF_ROTATED_IS_REUSE`): when the revoke changes 0 rows,
`authLogout` reads the session. For a token with `revoked_reason = 'rotated'`
it runs `endSessionsOnTokenReuse`, the reuse path of refresh
(`RevokeActivePlayerSessions` and the epoch bump). The answer is 204 for each
state of the token. `player_sessions_logout_before` is the code before the
fix.

Test: `TestAuthLogout_should_end_the_session_when_the_token_was_rotated`
(integration) runs. Before the fix, the successor token still refreshed with
200.

### 4. A lost commit response made the worker deallocate a live match server

In `commitFleetAllocation`, an error from the match commit ran
`discardOrphanMatch`: deallocate the server and delete the match row. If the
transaction committed and only the response was lost, the tickets were
`matched` with the address of the server that the worker then deallocated.
`matchmaker_no_verify` is the code before the fix.

After a commit error, the worker now reads the tickets again (`didCommit`,
`VERIFY_BEFORE_DISCARD`). If they are matched with this match id, it keeps the
server and continues as for a good commit.

Test: `TestWorkerKeepsFleetAllocationWhenCommitResponseIsLost`.

### 5. The budget for unknown credentials is exact only for one request at a time

`badKeyLimiter` checks the bucket of the source address before the database
lookup, and it charges the bucket after the lookup. With one request at a time
an address gets at most 60 lookups, and then one more in each second
(`credential_budget_serial`). When requests of one address run at the same
time, TLC finds four orders that give more lookups:

- Each request that is in flight while the bucket has a token gets a lookup.
  With no lost charge, the lookups stay below the budget plus the requests in
  flight (`lookupsInFlightBound`).
- A charge that arrives while the check of another request holds the last
  token is lost. In this order no bound holds (`neverFreeLookups`).
- A lookup that ends in an error is not charged. A client that leaves during
  the lookup gives such an error.
- The check takes a token for a moment. A valid key gets 429 when more than 60
  valid requests of its address are in the check at the same moment
  (`validKeyNotRefused`). A valid key comes to the check only when the key
  cache does not hold it.

Effect: more database work for a short time. An API key and a ticket have 256
random bits, so more lookups do not help to guess one.

Tests (skipped): `TestBadKeyBudget_should_hold_for_unknown_keys_that_arrive_at_the_same_time`,
`TestBadKeyBudget_should_hold_when_a_charge_arrives_during_the_check_of_another_request`,
`TestBadKeyBudget_should_hold_when_the_client_leaves_during_the_lookup`,
`TestBadKeyBudget_should_not_refuse_a_valid_key_when_its_address_sent_no_unknown_key`.

Decision: no change. A charge before the lookup would charge each valid key
that the cache does not hold for the failures of other clients.

Fixed: a wrong realtime ticket had no limit. The ticket route now uses the
same check and charge, on the same bucket (`TICKET_HAS_GATE`).
`credential_budget_open_tickets` is the code before. Test:
`TestRealtimeTicket_should_limit_the_lookups_for_unknown_tickets_from_one_address`.

### 6. Fixed: a session alone could turn on two-factor sign-in

The session was the only check of setup and confirm. A person who had the
session of an account (a stolen cookie) and did not know the password could:

- start a setup and see the new secret, or send a wrong code to confirm and
  see the pending secret of the owner again (status 422);
- turn on two-factor sign-in with a secret that the owner does not have, and
  see the new backup codes. The owner could then not sign in, and no step of
  the model gives the access back (`lostAccessStaysLost`);
- turn on two-factor sign-in for an account with no password, and turn it off
  again, because disable has no password check for such an account;
- send codes to confirm until one is correct (`GUESS`). Confirm counts no
  wrong codes, and a pending secret has no end time.

Fix (`SETUP_NEEDS_PASSWORD`): `setupPasswordConfirmed` and
`accountSetupPasswordConfirmed` check the current password before setup, and
in confirm before the read of the row. An account with no password must set
one first. `two_factor_setup_before`, `two_factor_setup_no_password_before`,
`two_factor_setup_no_password_thief_before` and
`two_factor_setup_guess_before` are the code before the fix.

Tests, for the control panel (`TestControlPanelTwoFactorSetup_...`) and the
player website (`TestPlayerAccountTwoFactorSetup_...`):
`should_show_no_secret_when_setup_has_a_session_and_no_password`,
`should_show_no_secret_when_a_wrong_code_has_a_session_and_no_password`,
`should_stay_off_when_setup_and_confirm_have_a_session_and_no_password`,
`should_stay_off_when_the_account_has_no_password` and
`should_stay_off_when_a_guessed_code_has_a_session_and_no_password`. Each
failed on the code before the fix.

### 7. Fixed: confirm turned on a secret that it did not check

Confirm read the pending secret, compared the code with it, and then turned
on the row with no condition on the secret. A second setup between the read
and the write replaced the secret, and confirm turned on a secret that no
code was compared with. The owner alone can do this with two browser tabs.
Two-factor sign-in was then on with a secret that the owner possibly did not
add to an authenticator.

Fix (`CONFIRM_NAMES_SECRET`): `ConfirmControlPanelTOTP` and
`ConfirmPlayerAccountTOTP` have `secret_enc` = the secret that confirm read
in their `WHERE` clause. When the row has a different secret, nothing is
turned on, and the response is a redirect. `two_factor_setup_owner_only_before`
is the code before the fix.

Tests: `TestControlPanelTwoFactorSetup_should_turn_on_only_the_secret_that_the_confirm_checked`,
`TestPlayerAccountTwoFactorSetup_should_turn_on_only_the_secret_that_the_confirm_checked`.

### 8. Fixed: a request at the end of a lock cleared a newer count

Each request that read a lock that had ended reset the count with an
`UPDATE` that had no condition. A request that read the row at the end of a
lock and wrote later cleared the attempts and the new lock that other
requests made in the meantime. With two requests open at the end of a lock,
10 wrong codes were compared in one lock period, and with three requests 15
(`worstCaseAtMost` holds and `worstCaseNotReached` fails in
`two_factor_lock_two_requests_before` and
`two_factor_lock_three_requests_before`).

Fix (`CLEAR_ONLY_ENDED_LOCK`): `Verify` calls `ClearEndedLock` with the time
of the request. `ClearEndedControlPanelTOTPLock` and
`ClearEndedPlayerAccountTOTPLock` have `locked_until <= now` in their `WHERE`
clause, so only the first request that read an ended lock clears it.
`two_factor_lock_before` is the code before the fix.

Tests: `TestControlPanelTwoFactorLock_should_compare_five_wrong_codes_at_most_when_a_request_is_open_at_the_end_of_a_lock`,
`TestPlayerAccountTwoFactorLock_should_compare_five_wrong_codes_at_most_when_a_request_is_open_at_the_end_of_a_lock`.

### 9. Fixed: a used code cleared the count of wrong codes

A valid code that was used before gives back the attempt that its request
took, so that a retry of the owner does not cause a lock. This used the
statement of a correct code, which clears the full count. A person with the
password and a used code could send wrong codes with no lock: four wrong
codes, the used code, four wrong codes, and so on.

Fix (`RELEASE_OWN_ATTEMPT`): `ReleaseAttempt` (`ReleaseControlPanelTOTPAttempt`,
`ReleasePlayerAccountTOTPAttempt`) subtracts one attempt, and clears the lock
only when the count is at the maximum. `two_factor_lock_replay_before` is the
code before the fix. The fix holds for one request at a time. Finding 10 is
an order with two requests.

Tests: `TestControlPanelTwoFactorLock_should_keep_the_count_of_wrong_codes_when_a_used_code_is_sent`,
`TestPlayerAccountTwoFactorLock_should_keep_the_count_of_wrong_codes_when_a_used_code_is_sent`.

### 10. A used code can give back the attempt of a later wrong code

`ReleaseAttempt` subtracts one attempt from the count that is in the row when
it runs. That is not always the attempt of its own request. TLC finds an
order of this kind (`releaseKeepsWrongCodes` fails in
`two_factor_lock_replay_two`):

1. The owner signs in with a code. The code is used.
2. A second request sends the used code and reserves an attempt. The count
   is 1.
3. The owner signs in with the next code (`AcceptStep`). The count is 0.
4. A wrong code reserves an attempt and is compared. The count is 1.
5. The second request finds the step used (0 rows) and calls
   `ReleaseAttempt`. The count is 0, after one wrong code.

Each step is a transaction of its own, so the real code can do this order.
The tests stop the used code before its release. In that
time the owner signs in with the next code, and the person sends wrong codes
until the lock. When the release runs at the maximum, it also clears that
lock. The server then compares 6 wrong codes after the sign-in of the owner.

Effect: when a correct code of the owner arrives while used codes are
between their reserve and their release, a person with the password gets one
more wrong code for each of those used codes. That time is a few
milliseconds. The used code can come from the person, who then must have a
code that the owner used, or from a second send of the owner, for example a
double click. A correct code clears the count on purpose (see the design
decisions), so this adds to the 5 wrong codes that each correct code of the
owner gives.

Tests (skipped): `TestControlPanelTwoFactorLock_should_keep_the_count_of_wrong_codes_when_the_owner_signs_in_while_a_used_code_is_open`,
`TestPlayerAccountTwoFactorLock_should_keep_the_count_of_wrong_codes_when_the_owner_signs_in_while_a_used_code_is_open`.

No fix is modelled yet.

### 11. Fixed: change-password left the access tokens of the player valid

Change-password revoked the refresh tokens but did not bump
`session_epoch`. Each access token from before the change stayed valid until
it expired (15 minutes), and an open realtime connection stayed open with no
time limit, because the connection sweep closes a connection only when the
epoch changes. A person who changed the password after a token was stolen
did not end the session of the thief. Password reset and reuse detection
bump the epoch.

Fix (`CHANGE_PASSWORD_BUMPS_EPOCH`): `UpdatePlayerPassword` bumps
`session_epoch` in the same statement as the new password, and
`changePassword` sends the epoch notice in the same transaction and drops
the cached epoch after the commit. Every access token of the player stops at
once, also the token of the caller, and the sweep closes open connections.
`player_sessions_password_change_before` is the code before the fix.

Test: `TestChangePassword_full_flow` (integration). Before the fix, the
access token of the caller still answered 200 after the change.

### 12. Fixed: two requests at the same time used more attempts of an email code than the code has

The verify of an email code on the control panel and on the player website
read the counters of the row with a plain read, compared the typed code in
Go, and then wrote the counters. A second request could read the same
counters in between. Three orders broke the rule of the model:

- Two verify requests with wrong guesses read one count, so the server
  compared one code more times than its attempts (`comparesPerCodeBounded`
  fails for `email_code_attempts_before`).
- A verify request that read the row while a lock was in force wrote the
  clear of the count after the lock ended, so the guesses of the lock period
  did not count toward the lifetime limit (`comparesPerPeriodBounded` fails
  for `email_code_attempts_before`).
- Two requests for a new code read one cooldown and each mailed a code
  (`newCodeWaitsForCooldown` fails for `email_code_attempts_before`).

Fix (`VERIFY_IN_ONE_TRANSACTION`, `READ_LOCKS_ROW`): each verify request and
each request for a new code runs in one transaction from its first read to
its last write. The first read (`GetControlPanelUserVerificationState`,
`GetPlayerAccountVerificationState`) locks the row with
`FOR NO KEY UPDATE`, so a second request waits until the first one commits
and then reads its counters. The mail goes out after the commit.
`email_code_attempts_before` and `email_code_attempts_player_account_before`
are the code before the fix.

Tests (integration, for the control panel and for the player website):
`Test{ControlPanel,PlayerAccount}Verify_should_compare_one_code_no_more_times_than_its_attempts`,
`..._should_keep_the_lifetime_limit_when_a_lock_ends`,
`..._should_mail_one_code_for_two_requests_at_the_same_time`. Before the fix
they failed with 6 compares for a code with 5 attempts, 38 compares for a
lifetime limit of 20, and 2 mails for two requests.

### 13. Fixed: a code typed in a game linked a player to a player account that exists

`attachVerifiedAccount` linked the player of the verify to the row that
`ClaimVerifiedPlayerAccount` found, also to a row that was verified before
the request. A game client that got one code for the address then read the
friend list of that player account. The same occurred when another request
made the row verified while the verify ran, and when the verifies of two
games for one new address ran at the same time: the second verify linked
its player to the account that the first one made.

Fix (`LINK_ONLY_NEW_ACCOUNT`): the verify links the player only when the
claim made or claimed a row (1 row). For 0 rows the player gets the proven
address and no link. Only an invite from the studio links a player to a
player account that exists.

Code before: `account_link_before_verify` breaks
`verifyNeverLinksAProvenAccount`, `verifyNeverLinksAnAccountProvenMeanwhile`
and `twoVerifiesNeverShareOneNewAccount`. `account_link_before_invite`
breaks `verifyNeverLinksAnAccountProvenMeanwhile` too.

Tests (integration, `tests/integration/httpapi/account_link_model_integration_test.go`):
`TestAccountLink_a_code_typed_in_a_game_should_not_open_an_account_that_exists`,
`TestAccountLink_two_verifies_at_the_same_time_should_not_share_one_new_account`.

### 14. Fixed: a verify read no ban

No statement of a verify read the ban. A person whose player account was
banned in a tenant proved the address in another game of the tenant, and got
a player with the link to the banned account.

Fix (`LINK_ONLY_NEW_ACCOUNT`, the same change): for 0 rows the verify reads
the ban of that account in the tenant (`IsAccountBannedInTenant`). A ban
fails the verify with 403, and the transaction rolls back. A row that the
claim made or claimed has no ban.

Code before: `account_link_before_ban` breaks `verifyNeverProvesUnderABan`,
`verifyNeverLinksUnderABan` and `noSessionAfterALinkUnderABan`.

Test: `TestAccountLink_a_banned_person_should_get_no_other_player_of_the_tenant`.

### 15. Fixed: a ban applied only through the link

`IsPlayerBannedByTenant` and `BumpAccountPlayerEpochsInTenant` read the link
of the player. A player of the tenant that had the address of the banned
account as a proven email and no link signed in, and kept its session. A
row of an old release has that form. After the fix of finding 13, each
verify for an address that has a player account makes that form too.

Fix (`BAN_FOLLOWS_ADDRESS`): the ban applies to a player that has the link,
or whose proven email is the proven address of the account. Sign-in,
refresh, external sign-in, the session verify of game servers, the relay and
the matchmaker read the ban with that query, and the bump of the ban raises
the epoch of the same players. The ban handler acts on the account of the
link and on the verified player account of the proven address, when that is
another account (`address_account_id` of `GetPlayerForProject`,
`playerBanAccounts`). The player page shows the Ban button for a player with
no link that has such an account.

Code before: `account_link_before` breaks `noLoginWithTheAddressWhileBanned`
(a row of an old release). `account_link_old_ban`, the code after the fix of
the verify and before the fix of the ban, breaks
`noLoginWithTheAddressWhileBanned` and `noSessionWhileBanned`. The lock
alone is not sufficient: `account_link_no_ban_address`, the code as built
without this constant, breaks the same two properties.

Tests: `TestAccountLink_a_ban_should_stop_each_player_of_the_tenant_that_has_the_address`,
`TestAccountLink_a_ban_that_arrives_during_a_verify_should_stop_the_player_that_it_proves`,
`TestAccountLink_a_ban_should_stop_a_player_that_verifies_the_address_while_the_ban_runs`,
`TestAccountLink_a_ban_of_a_player_with_no_link_should_stop_each_player_with_the_address`,
`TestAccountLink_an_unban_of_a_player_with_no_link_should_let_the_person_sign_in_again`.

### 16. Fixed: a ban ran at the same time as a verify or an accept

The ban took no lock. A ban that committed between the ban read and the
commit of a verify or an accept did not stop its proof or its link. The bump
of the ban changed only the rows that were committed when it ran, so a proof
or a link that committed after the bump kept its session after the ban.

Fix (`BAN_LOCKS_ACCOUNT`): the ban locks the account row
(`LockPlayerAccount`) before it writes. The accept locks the row after it
finds or claims the account and before it reads the ban. The verify holds
the lock from `ClaimVerifiedPlayerAccount` to its commit (`ON CONFLICT DO
UPDATE` locks the row also when its `WHERE` is false). So a ban, a verify
and an accept of one account run one after the other. A request that locked
the row first commits first, and the ban then applies to its player through
the link or the address: `noSessionWhileBanned` holds for each order.

Code before: `account_link_before_ban` breaks
`verifyNeverProvesOrLinksWhenTheBanArrives`,
`acceptNeverProvesOrLinksWhenTheBanArrives`,
`noSessionAfterALinkWhenTheBanArrives`, `banEndsTheSessionsOfEachLinkedPlayer`
and `noSessionWhileBanned`. `account_link_old_ban` breaks them too. The
address alone is not sufficient: `account_link_no_ban_lock`, the code as
built without this constant, breaks `noSessionWhileBanned`,
`verifyNeverProvesOrLinksWhenTheBanArrives` and
`acceptNeverProvesOrLinksWhenTheBanArrives`.

Tests: `TestAccountLink_a_ban_that_arrives_during_a_verify_should_end_the_session_of_the_player`,
`TestAccountLink_a_ban_that_arrives_during_an_invite_accept_should_end_the_sessions_of_the_player`.

### 17. Fixed: a website verify gave a session for a row that a game verify claimed

The verify of the player website read the code of the row, and then marked
the row with no guard. A game verify that claimed the row between the two
statements took the row, and the website verify still ended with a session.

Fix (`MARK_HAS_GUARD`): `MarkPlayerAccountVerified` changes only a row that
is not verified, and 0 rows ends the request with no session. The first read
of the website verify also locks the row now (finding 12), so that order
cannot occur in the code. The model keeps the plain read:
`account_link_mark_guard`, the code as built with no guard, breaks
`noWebsiteSessionAfterAClaim`.

Code before: `account_link_before_verify` breaks `noWebsiteSessionAfterAClaim`.

Test: `TestAccountLink_a_website_verify_should_give_no_session_after_a_game_verify_claimed_the_row`.

### 18. Fixed: a player account that a game verify made had the password of the game

`ClaimVerifiedPlayerAccount` gave the new or claimed player account the
password hash of the player of the game. A game client keeps each password
that a person types in it, so the game client could sign in to the player
website as that person.

Fix (`CLAIM_HAS_NO_PASSWORD`, decided by the owner): a verify in a game
makes or claims the player account with no password. The person sets one
with the forgot-password mail of the player website (`sendPlayerAccountPasswordReset`
mails each player account that is not disabled, also one with no password).
The player in the game keeps its own password. The accept of an
invite still gives the password that the person typed on the player
website. `verifiedAccountHasAPassword` fails on purpose in the code as
built: it shows the accounts with no password. Migration 0070 clears the
password of each player account that an older release made this way, when a
game player still has the same hash (a bcrypt salt is random, so equal
hashes are a copy; the match does not use the address, because a player
keeps its hash when it changes its email), and ends its sessions on the
player website. An account whose game player changed its password or was
purged after the copy keeps the copy: no row records it.

Code before: `account_link_before_verify` breaks
`accountPasswordIsNeverAGamePassword`.

Tests: `TestAccountLink_the_password_typed_in_a_game_should_not_open_the_player_website`,
`TestAccountLink_a_player_account_that_a_game_verify_makes_should_have_no_password`,
`TestAccountLink_a_player_account_that_a_game_verify_makes_should_get_a_password_from_the_reset_mail`,
`TestCopiedGamePasswords_should_clear_only_the_copy_of_the_hash_of_a_game_player`.

### 19. The accept of an invite can lose the password of its form

The accept asks for a password when `FindVerifiedAccountIDByEmail` finds no
verified row, and then runs `ClaimVerifiedPlayerAccount` with it. When
another request makes the row verified between the two statements, the claim
changes no row. The account keeps the password of that request (no password
when that request was a game verify), and the accept still links the player
and signs the person in. `account_link_current_invite` breaks
`acceptNeverDropsThePasswordOfItsForm`, and the code before breaks it too.
No replay test. The effect is small: the person who accepts has the mail of
the invite, and gets a password with the forgot-password mail.

### 20. Fixed: no sign-in of a game opened a player that an invite made

When no player of the game has the address, the accept of an invite makes
one with `CreateLinkedPlayer`: the proven address, the link, and no password.
A sign-in in a game needs a password, and the reset in a game mailed no code
to a player with no password. A sign-up with the address got only the notice
that an account exists, and an email link from another player got 409. So no
sign-in of a game opened that player.

Fix (`RESET_GIVES_FIRST_PASSWORD`, the owner chose to fix it before the
release): the reset in a game mails a code to a player with no password when
an invite made it, and the confirm gives it its first password. The code
tells such a player apart by the kind `generated` (read from the history for
a row from before the column, as `GetPlayerAuthCredentials` reads it) and a
`user_` id. An anonymous player has an `anon_` id: a link invite can give it
an address, and a reset would end the sessions of the device that plays it,
so it gets no code. A Steam or custom-token player keeps its own credential
and gets no code. The model has no kinds and gives the reset to each player
with the address and no password, so it has more runs than the code.

Model: `account_link_before_reset` keeps `invitedPlayerNeverSignsIn` (the
dead end, in each run of its actors), and `account_link_current_invite`
breaks it (the reset opens the player). The ban and session properties of
`account_link_current` and `account_link_current_ban` hold with the reset:
`login` refuses a banned player that got its password this way.

Tests: `TestPasswordReset_should_give_a_first_password_to_a_player_that_an_invite_made`
(it failed on the code before at the reset mail),
`TestPasswordReset_should_give_a_first_password_to_an_invited_player_from_before_the_kind_column`,
`TestPasswordReset_should_mail_no_code_to_a_player_with_no_password_that_an_invite_did_not_make`.

The confirm checks the same rule (`resetAllowed`), so a code that is stored
on a refused player sets no password and keeps its session epoch (a review
finding). Before the confirm had this check, only the request kept that rule.
No writer makes an allowed player refused while its code is live, and the
state read locks the row until the confirm commits, so this check is a second
guard. Tests:
`TestPasswordResetConfirm_should_refuse_a_player_with_no_password_that_an_invite_did_not_make`
(each refused player got 204 on the code before),
`TestPasswordResetConfirm_should_give_a_first_password_to_an_invited_player_from_before_the_kind_column`.

## Design decisions that the models record

- An established connection is never dropped to repair the count, so after a
  store outage the region can be above the ceiling. `noFaultNoOverAdmission`
  therefore claims the ceiling only while no store call has failed.
- `lockPeriodKeepsBudget` fails for `two_factor_lock_strict`. A correct code
  clears the count of wrong codes (`AcceptStep` in `verifyTOTP`,
  `AcceptBackupCode` in `consumeBackup`), so each sign-in of the owner gives a person who guesses
  five more wrong codes. `Verify` does this on purpose: only wrong codes
  count toward the lock.
- The release that seals the secrets needs a full stop. `oldHostCanOpen`,
  `newHostsCanOpen` and `noPlainAfterStart` fail in
  `secret_seal_current_old_host`: a host of the old release cannot open a
  converted row, and it writes rows in the old format, which a new host does
  not open until its next start converts them. No rule of the new host
  corrects this. `rowKeepsLastWrite`, `dataKeyNeverReplaced` and
  `storeOpensWithOneKey` hold in that module, so no write is lost. The model
  does not have one more path of the old host: it reads a converted plugin
  fleet config value as plain text and seals that text again when a fleet is
  renamed or edited. `fleet.ConvertConfig` repairs it at the next start: it
  keeps the inner value when it opens under the row data of that value (the
  project, the fleet and the config key), and seals any other text as text,
  also the value of another fleet of the same project.
  `TestLoad_should_keep_a_fleet_value_that_a_host_of_the_previous_release_wrote_again`
  and `TestConvertConfig_should_repair_only_a_value_of_its_own_row_that_an_old_host_sealed_again`
  replay it.
- `noStartAfterRevokeBeforeCommit` fails in `fleet_connection_current_grants`
  (7 steps): a grant removal commits between the grant reads of
  `InsertPending` (`FeatureGrantedTx`) and the commit, because no grant
  writer takes the project lock. The start then runs after the removal.
  `revokedRows` reads both grants again under the project lock, so it waits
  for that commit and finds the row: `noInsertAfterSweepRead` and
  `noServerAfterRevokeSweep` hold. By design: a grant removal takes no
  project lock, so the start that was in its insert still commits, and the
  next run of the cleanup job stops its server.
- A server on a connection still runs just after the removal of the
  dedicated_servers grant. `noServerAfterDedicatedServersRemoval` fails in 7
  steps (a server starts, then `revokeDs`). By design: the grant removal
  takes no lock and calls no plugin. `revokedRows` reads both grants, so the
  next run of the cleanup job stops the server, as after the removal of
  fleet_connections (`noSkipWhileGrantOff` holds, and `neverSweptWithFcOn`
  shows a run with no more work after the removal of dedicated_servers
  alone). Servers on the platform default are not in the model and are not
  stopped.
- The sealed fleet config is bound to one target: the connection and a
  digest of its plain settings (`configAD`, `connectionSealTarget`). The
  second read of a start refuses a config written for another target
  (`checkConnection` in `openForStart`, `ErrConfigForOtherTarget`), so
  `fleetConfigWrittenForConnection` holds, also for a move with no new
  config, which `setFleetConnectionTx` refuses in the code and the model
  keeps. The model takes each saved change of a connection as a change of
  its settings. `fleet_connection_no_seal_binding` turns the check off and
  breaks the property in 7 steps (`moveFleet("c2", no config)`, then a
  start).
  `TestSealedConfig_should_refuse_the_start_after_a_new_address_of_the_connection`,
  `TestSealedConfig_should_refuse_the_start_of_a_fleet_moved_without_the_check`
  and `TestAllocate_should_refuse_when_the_second_read_of_the_connection_has_another_address`
  replay it.
- A start whose answer does not name the connection (`endNotUsed`), and a
  stop whose answer has no echo (`stopServer`), leave a failed row that
  stays live and is marked not used (`MarkNotUsed`). `Manager.Deallocate`
  refuses it (`ErrRowNotStoppable`), and the cleanup job does not list it.
  Only the operator release ends it (`OperatorRelease.Release`, reason
  `connection_not_used`); the model takes it that the admin stopped the
  server on the other cluster first. `eachServerCanBeEnded` states what is
  true: each server that can run has a live row whose stop reaches it, or a
  live row marked not used.
- `InsertPending` does not read the fleet again. When the owner moves the
  fleet (`UpdateFleetWithConnection`) or deletes it (`DeleteFleet`, a soft
  delete with no project lock) after the first read, the start goes on with
  the connection of the first read, and the row records that connection.
  The second read checks that connection under the project lock, and a stop
  uses the connection of the row. `neverCallAfterFleetMoved` and
  `neverCallAfterFleetDeleted` fail, so the model reaches a start call after
  each change.
- `checkLockedFree` counts the rows with no lock before the test call. A
  start can insert a row of the connection between that count and the test,
  so the test call can get a new locked value while a row is live
  (`noLockedTestWhileRowLive` fails in 7 steps). The save counts again
  under the lock and refuses the change (`addressLockedWhileActive` holds),
  and the test call opens a client that is not cached, so nothing keeps the
  value. Note for the code owners: the comment of `checkLockedFree` says
  that the plugin never gets a locked value that the save must refuse. That
  is not true for the test call; only the save is safe.
- A healthy tenant behind tenants with clusters that do not answer is
  served in the next run only while the hanging lanes of other tenants that
  the last run did not try are fewer than one part of a run can serve:
  `FLEET_CONNECTION_JOB_CONCURRENCY` × (`FLEET_CONNECTION_JOB_BUDGET` / 3) /
  `FLEET_CONNECTION_JOB_CALL_TIMEOUT` = 8 × 10 s / 5 s = 16 lanes with the
  defaults (`FLEET_CONNECTION_STOPS_PER_RUN`, 20, can make it smaller).
  `fleet_lanes_current_many` breaks `healthyServedByNextRun` in 2 runs: with
  4 lanes that hang and 2 workers (a part serves 2), two lanes that run 1
  did not try have no turn, and they tie with the healthy lane in run 2.
  The tenant order changes in each run, so each lane is served within a
  bounded number of runs: `everyLaneServed` holds in 3 runs.
- `oldBackupOpensNoCurrentSecret` fails when the legacy key was a row of
  `server_secrets`: a backup from before the conversion holds that key and
  the rows, and a TOTP secret changes only at a new setup. The operator guide
  says that such a backup stays sensitive.
- A rotation of the root key takes two deploys, and the first is a full stop.
  `everyHostCanStart` fails in `key_rotation_two_steps_envelope`: a host that
  has only the old key cannot start again after another host sealed the rows
  under the new key. Test:
  `TestOpenStore_should_stop_and_write_nothing_with_only_the_old_key_after_a_rotation`.

## What the models confirm

TLC visits every reachable state of each model (up to 2.5 million states)
and finds no violation of these properties in the current code:

- Email codes: on the control panel and on the player website, two
  requests at the same time never compare one code more times than its
  attempts, the lifetime limit holds when a lock ends, and two requests
  for a new code mail one code (`email_code_attempts_current`,
  `email_code_attempts_player_account_current`).
- Account link: in the modules of the code as built, a code typed in a game
  never links a player to a player account that exists, also when two
  requests run at the same time. A banned person proves the address in no
  game of the tenant and gets no linked player there. While a ban stands, no
  player of the tenant that has the link or the proven address has a session
  that passes the epoch check, and no sign-in with the address to a game of
  the tenant is accepted, for each order of a ban, a verify and an accept.
  The sign-up of another person on the player website gives that person no
  access after the address is proven. After a game verify or an accept
  claimed a row, no website verify of that row ends with a session. The
  password of a player account is never a password that a game client held.
  A person with a new address and no ban still gets a player and a new player
  account (the module reaches that state) (findings 13 to 18).
- Secret conversion: with a full stop, each new host that serves can open
  the data row, the conversion never writes over a newer row, the data key
  of the rows is the stored data key, one root key opens each sealed row, and
  after a complete start no plain key and no row in the old format is left,
  also with crashes and two hosts that start at the same time
  (`secret_seal_current`, findings 23 to 26). A store with the marker has a
  data key that a host with the root key made (findings 28 and 29). A host
  with a wrong root key never starts (`secret_seal_current_wrong_key`). A
  plain data key row from before the first start stops each start
  (`secret_seal_current_planted`), and so does a data key row lost after the
  marker (`secret_seal_current_lost_row`).
- Key rotation: with the same new key on each host, each host that runs can
  read, each host can start again, and after the second deploy nothing is
  under the old key (`key_rotation_current`). With another new key on host
  b, host b stops and host a keeps the store (finding 27).
- Connection cap: with no store fault, the region never admits more than the
  ceiling; `localGrantValidity` always ends before the store lease
  (`leaseCoversLocalGrant`, once finding 1 is fixed); emergency admissions
  are bounded.
- Sessions: after a revoke-all commits, no session from before it can refresh,
  for every interleaving of login, refresh and the revoke. Rotation keeps at
  most one usable token for each login. After a logout returns success, no
  refresh token of that login can refresh, also when the token was rotated
  (finding 3).
  `player_sessions_no_generation` is the code before sessions stored
  `session_generation`: TLC finds that race in 6 steps.
- Matchmaker: a match commits for its whole group or not at all; a matched
  ticket points to a running server while its match is live; each running
  server has an owner that will end it (a worker, a resolution row or a
  committed match), also when a worker crashes at any step; a ticket fails on
  the last attempt and not before.
- Unknown credentials: with one request at a time, one source address gets at
  most the budget of lookups and its refill, for API keys and realtime tickets
  together; the bucket never goes below zero; a valid key is not refused when
  its address sent no unknown credential.
- Two-factor lock: with up to three requests at the same time, also at the
  end of a lock, no more than five wrong codes are compared in one lock
  period (finding 8). With one request at a time, a code that was used
  before gives back only the attempt of its own request (finding 9). The count
  never goes above the maximum, and a count at the maximum has a lock. A
  correct code that has no other request at the same time gets through when
  no lock runs.
- Two-factor setup: a person who has only the session sees no secret and no
  backup codes, and cannot turn two-factor sign-in on or off, also with a
  correct guess of the code. An account with no password cannot turn it on
  before it has a password. Confirm turns on only the secret that it checked.
  While two-factor sign-in is on, the owner can sign in. The owner can turn
  it on and off (findings 6 and 7).
- First-run setup: two setup requests on two app hosts make at most one
  platform admin, and a host that finds an admin stops the offer of setup.
  No host serves a setup page after its own check saw an admin: a page can
  go out just after another host commits the admin, and the next request
  then gets 410. No host starts to write its token after an admin exists.
  The modules reach a completed setup, a refused request and a served setup
  page (finding 22).
- Fleet connections (`fleet_connection_current`, 328,256 states, about 1
  minute; `fleet_connection_current_grants`, 9,496 states;
  `fleet_connection_current_no_limit`, 832 states): each invariant in one
  line.
  - `noCallOnConnectionGoneBeforeInsert`: no start call goes to a connection
    that was deleted or whose locked fields changed before the insert.
  - `noCallOnGoneConnection`: no start call goes to a connection that is
    deleted or changed at the time of the call.
  - `noStartAfterRevoke`: a start whose cached first read came after a
    grant removal sends no call.
  - `noStartAfterRevokeBeforeGrantRead`: a start whose grant reads in the
    insert came after a removal sends no call.
  - `liveRowsUnderLimit`, `serversUnderLimit`: the live rows and the
    servers that can run stay at or below the live limit.
  - `stopReachesServerOfLiveRow`: a stop of a live row that is not marked
    reaches its server, also after the fleet moved.
  - `serverOnConnectionHasLiveRow`: each server on a connection has a live
    row.
  - `eachServerCanBeEnded`: each server has a live row whose stop reaches
    it, or a live row marked not used.
  - `liveRowHasConnection`, `serverHasConnection`: a connection with a live
    row or a server is not deleted.
  - `addressLockedWhileActive`: the locked fields do not change while a row
    is live.
  - `readyRowNamesItsServer`: a ready row names the place of its server.
  - `noStaleCredentialCall`: the start sends the values stored at the
    commit of the insert.
  - `fleetConfigWrittenForConnection`: a start sends the fleet config only
    to the connection, and the version of its row, that the config was
    written for.
  - `noInsertAfterSweepRead`, `noServerAfterRevokeSweep` (grants module):
    no insert commits after the locked grant read of the cleanup job, and
    after a run with no more work no server runs on a connection.
  - `noSkipWhileGrantOff` (grants module): the cleanup job does not skip a
    project whose dedicated_servers or fleet_connections grant is off while
    a server of it can run on a connection.

  The modules reach a ready server, a failed row that may run, a row marked
  not used (by a start and by a stop), a delete, a move and a change while a
  server runs, a saved locked change, a stale cache read, a refusal by the
  second read, by the seal of the fleet config, by the grant reads and by
  the limit, a run of the cleanup job with no more work, a start call after
  the fleet moved or was deleted, and an operator release.
- Release of a row (`fleet_release_current`, 37,048 states, 6 seconds):
  `oneRelease`: two owners, the cleanup job and the operator release
  release the row once. `oneAuditPerRelease`: each release by an owner or
  the operator release writes one audit row, and a release that changed no
  row writes none. `noReleaseWhileStoppable`: the operator release never
  ends a row that a backend can stop, unless its own stop reached the
  plugin and failed. `failuresOnlyFromPluginCalls`: the count of failed
  stops grows only for a stop whose plugin call started and failed.
- Secret rule of a change (`connection_secret_current`, 37,201 states,
  2 seconds): `secretSentWithItsSettings`: a stored secret is never sent
  with a setting value that was not stored with it, except a marked text
  field. `secretSentWithItsAddress`: no secret is sent with an address or
  key id that was not stored with it, also when the plugin marks the URL
  or the key pair. `keyPairKeepsItsKeyId`: a secret key is stored with its
  key id. `requiredSecretStored`: each required secret stays stored.
  `noLostUpdate`: no save writes over a save that it did not read.
- Cleanup job lanes (`fleet_lanes_current`, 9 states): with 3 lanes that
  hang and 2 workers, `healthyServedByNextRun` (a healthy lane is served at
  the latest in the second run), `everyLaneServed` (each lane gets a worker
  in 3 runs) and `tenantCapHolds` (one tenant holds at most half the
  workers while other tenants wait) hold.

### 21. Fixed: a sign-in that was open during a password reset got a session

The control panel had no epoch for a user. A sign-in compared the old
password, a reset committed and revoked all sessions, and then the sign-in
inserted its session. That session worked. A password change, a disable and
the start of two-factor sign-in had the same gap. On both surfaces the cookie
between the password and the two-factor code said nothing about the password,
so the challenge gave a session after a reset, and the insert of a trusted
device could come after the delete of all devices. A confirm of two-factor
setup that compared the old password could commit after the reset, and the
owner then needed a code of a secret that another person has.

Fix: migration 0071 adds `control_panel_users.session_epoch`. A sign-in reads
the epoch with its proof, the pending cookie carries it, and the inserts
compare it with a `FOR SHARE` lock on the row of the user. A reset, a change,
a disable and a confirm raise it before they revoke. The confirm also
compares the password hash again. The modules `sign_in_epoch_no_*` keep the
code before each part of the fix. `sign_in_epoch_revoke_first` shows that the
raise must come before the revoke.

Tests: `session_revoke_races_integration_test.go` in
`tests/integration/controlpanel` and `tests/integration/players`.

### 22. Fixed: two setup requests at the same time made two platform admins

`CreateFirstControlPanelAdmin` is `INSERT ... WHERE NOT EXISTS (SELECT 1
FROM control_panel_users)`. Under READ COMMITTED the subquery does not see
the row of a transaction that has not committed, and it does not wait for
it. Two setup requests with a correct token and different email addresses
both inserted, and both got the platform admin role (TLC, 7 steps). A person
needs a correct token: the same token two times, or the tokens of two app
hosts. With `CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log`, each person who can
read the logs has one.

Fix (`SETUP_TAKES_LOCK`): `createFirstAdmin` calls
`LockFirstControlPanelAdmin` (`pg_advisory_xact_lock` on one fixed key) in
the same transaction, before the insert. The second request waits for the
commit of the first, and its insert then sees the row and returns no row.

A second part (`COMPLETE_ON_NO_ROW`): when the insert returns no row,
`createFirstAdmin` calls `Bootstrap.complete()`, so that a host that finds
an admin stops the offer of setup (`refusedHostStopsOffer`).

Two more faults were in the same flow, and both are fixed:

- A host served the setup page and the admin form after another host made
  the first admin, until a setup request failed on it
  (`noSetupServedAfterAdmin`, TLC). Fix (`CHECK_USERS_ON_OFFER`):
  `setupOffered` runs on each setup route (`GET /setup`, `POST /setup/token`,
  `POST /setup`) while the host offers setup. It counts the users, and when
  one exists it calls `Bootstrap.complete()` and the route answers 410. A
  host with no offer makes no query.
- `LoadBootstrap` counted the users and wrote the token in two steps, with
  no lock. A host that started during the setup of another host counted no
  user, the other host committed its admin, and the first host then wrote a
  token (`noTokenAfterAdmin`, TLC). Fix (`START_TAKES_LOCK`): the count and
  the token write run in one transaction that holds the same lock. The start
  is bounded by `DB_STATEMENT_TIMEOUT` (a positive value, checked at start);
  when that time ends, also during a write that blocks, the start fails,
  pgx closes the connection and Postgres frees the lock.

`noHostOffersSetupAfterSetup` still fails in `first_run_setup_current`: the
flag of the offer stays set in the memory of another host until its next
setup request. This is not a way in: that request reads the users first,
stops the offer and gets 410 (`noSetupServedAfterAdmin`), and the insert
refuses a second admin. First-run setup is done with one app host.

`first_run_setup_before` is the code before all four parts.

Tests in `tests/integration/controlpanel/first_run_setup_integration_test.go`:

- `TestFirstRunSetup_should_make_one_platform_admin_when_two_hosts_set_up_at_once`
  (it holds the first transaction open between its insert and its commit).
- `TestFirstRunSetup_should_stop_offering_setup_on_a_host_that_finds_an_admin`.
- `TestFirstRunSetup_should_stop_the_offer_on_another_host_once_an_admin_exists`
  (one subtest for each setup route; the token page and the token check
  failed with 200).
- `TestLoadBootstrap_should_write_no_token_when_another_host_commits_the_first_admin_meanwhile`
  (a raw transaction holds the lock and has inserted an admin; the token was
  printed).
- `TestLoadBootstrap_should_free_the_lock_when_the_token_write_blocks` (the
  start did not end).

Each failed on the code before the fix.

### 23. Fixed: a start that stopped between the seal and the clear left the plain key

The design sealed a plain `server_secrets` row and cleared its plain value in
two statements, and a start cleared only the value that it sealed itself.
TLC found (13 steps, `secret_seal_design`): host a seals the legacy key,
crashes, starts again, sees the sealed copy, does not clear the plain value,
and completes the start with the plain key in the table.

Fix (`ONE_STATEMENT_SEAL`, `CLEAR_CHECKS_PLAIN`): `SealServerSecret` seals and
clears in one `UPDATE`, and `Store.settleSealed` clears a plain value beside a
sealed copy with `ClearServerSecretValue`. `secret_seal_two_statements` is the
code without both rules.

Tests: `TestOpenStore_should_seal_a_plain_row_and_clear_its_value_to_null`,
`TestOpenStore_should_clear_a_plain_value_that_has_a_sealed_copy`,
`TestOpenStore_should_still_clear_a_crash_state_row_after_the_conversion`.

### 24. Fixed: the conversion wrote over a row that a request wrote after the read

A conversion that writes the row that it read, with no condition, writes over
a newer row. TLC found it with an old host (9 steps,
`secret_seal_design_old_host`), with a conversion in the background (11 steps,
`secret_seal_design_background`), and with two new hosts and no lock
(`secret_seal_no_compare`): host b reads the row, host a converts it and
serves, a request on host a writes the row, host b writes what it read.

Fix (`ROW_COMPARE_AND_SET`): each `Convert...` statement of
`secret_conversion.sql` compares a SHA-256 of the bytes that the conversion
read, and `table.again` reads a row whose compare lost. `SealServerSecret`
compares a SHA-256 of the plain value; `ClearServerSecretValue` and
`ResealServerSecret` compare the sealed value. A digest keeps a plain or old
value out of the statement arguments, which Postgres can write to its log. The
conversion runs before the host serves, and no lock is necessary.

Tests: `TestLoad_should_keep_the_value_that_a_request_wrote_between_the_read_and_the_write`,
`TestLoad_should_end_correct_when_two_hosts_start_at_the_same_time`,
`TestSealServerSecret_should_not_write_over_a_row_that_changed_after_the_read`,
`TestClearServerSecretValue_should_not_clear_a_row_whose_sealed_copy_changed`.

### 25. Fixed: a host with another root key sealed rows under its own key

With no lock and no key check row, two hosts with different root keys start
at the same time. Host b seals the legacy key under its key, host a stores
the data key under its key, and no single root key opens the store
(`storeOpensWithOneKey` in `secret_seal_no_key_check`).

Fix (`KEY_CHECK_ROW`): the first write of `Store.checkRootKey` is the key check
row (`InsertSealedServerSecret` of `server_enc_key_check`). A host whose keys
do not open the row that is stored stops with `ErrWrongRootKey` before any
other write.

Tests: `TestOpenStore_should_stop_a_host_with_another_key_before_any_other_write`,
`TestOpenStore_should_let_one_of_two_hosts_with_different_keys_start`.

Since the data key step runs before the legacy key row (finding 29), the data
key row also stops a host with another key before it seals the legacy key
row, so `storeOpensWithOneKey` now holds in `secret_seal_no_key_check` too.
The key check row stays the first write: it stops such a host before the
data key insert, with `ErrWrongRootKey`. The witness module
`secret_seal_no_key_check_late_data_key` keeps the bug visible: no key check
row, and the data key step after the legacy key row and the marker
(`DATA_KEY_BEFORE_MARKER = false`, `MISSING_DATA_KEY_IS_ERROR = false`).
There `storeOpensWithOneKey` fails.

### 26. Fixed: a host replaced a data key that it could not open

A host with a wrong key that handles a value that it cannot open as no value
generates a new data key and stores it over the first. The rows that host a
converted then open with no stored key
(`secret_seal_unreadable_is_absent`).

Fix (`UNREADABLE_IS_ERROR`): `Store.Get` returns `ErrCannotOpen` for a sealed
copy that no key opens, and only a missing row lets `Store.Ensure` store a new
value.

Tests: `TestOpenStore_should_not_replace_a_data_key_that_does_not_open`,
`TestEnsure_should_return_an_error_and_generate_nothing_when_no_key_opens_the_row`.

### 27. Fixed: two hosts with different new root keys took the store from each other

In a rotation, host a and host b both open the rows with the old key. Host a
seals them under its new key. Host b seals them under another new key with no
comparison. Host a runs with a key that no longer opens the store, and cannot
start again (8 steps, `upHostsCanStartAgain` in `key_rotation_wrong_key`).

Fix (`RESEAL_COMPARES`): `Store.reseal` calls `ResealServerSecret`, an `UPDATE`
with `value_enc = <the bytes that it read>` in its `WHERE` clause. Host b's
compare changes no row, host b reads the key check row again, cannot open it,
and stops before it writes another row. `everyHostCanStart` fails in
`key_rotation_current_wrong_key` by design: host b must not start.

Test: `TestOpenStore_should_stop_the_host_that_loses_when_hosts_rotate_to_different_keys`,
a table of four orders. Its race cases fail when the compare is removed from
the statement.

### 28. Fixed: a plain data key row that existed before the first start became the data key

The name `data_enc_key` exists in no earlier release. A writer with the
rights of `ggscale_app` and no root key inserts it with a plain value of its
choice before the first start with `SERVER_ENC_KEY` (the policy keeps INSERT
open: a host with no root key inserts plain rows). That start sealed the
row and used it, so each row sealed under the data key opened with a key
that the writer knew (`markerHasDataKey` in `secret_seal_planted_accepted`).

Fix (`REFUSE_PLAIN_DATA_KEY`): `Store.settle` refuses a data key row with a
plain value and no sealed copy (`ErrPlainDataKey`), before and after the
marker. `Store.insert` seals a new row in the same statement, so no path of
the server writes this row plain, and no stop of a start leaves one. A row
with a plain value beside a sealed copy keeps the rule "the sealed copy wins":
only a holder of the root key makes a sealed copy. `secret_seal_current_planted`
reaches no converted row (`neverConverted` holds). In the model, as in the
code (`ensureDataKey` before `sealRows`), the data key step runs after the key
check row and before the legacy key row, so the planted row stops the start
before the legacy key row is sealed.

The repair text depends on the marker: before it, delete the row; after it,
restore the row from a backup (a new data key would leave each sealed value
unreadable). The model plants the row only before the first start. A data key
row made plain after the marker is not in the model: a row level security
policy (migration 0093) lets `ggscale_app` update a `server_secrets` row only
to a sealed copy with no plain value, so only the owner can make it. Test:
`TestOpenStore_should_say_to_restore_a_data_key_row_made_plain_after_the_conversion`.

Tests: `TestOpenStore_should_stop_on_a_plain_data_key_row_at_the_first_start`,
`TestOpenStore_should_change_no_other_row_when_a_plain_data_key_row_stops_the_start`,
`TestGet_should_refuse_a_plain_data_key_row`,
`TestOpenStore_should_convert_no_row_data_when_a_plain_data_key_row_was_planted`.

### 29. Fixed: a lost data key row gave a new key and no report

The start wrote the marker in `secretseal.OpenStore`, and
`secretconvert.Load` made the data key after it. A start that stopped
between the two left a marker with no data key (`markerHasDataKey` in
`secret_seal_marker_first`). When the data key row was lost after the
conversion, the next start made a new key, and the converted rows did not
open with it (`newHostsCanOpen` and `dataKeyNeverReplaced` in
`secret_seal_lost_row_new_key`). The list queries of the conversion skip
values in the data format, so the start reported nothing.

Fix (`DATA_KEY_BEFORE_MARKER`, `MISSING_DATA_KEY_IS_ERROR`):
`Store.ensureDataKey` runs in `OpenStore` before the marker, so a store with
the marker has a data key row. With the marker and no data key row the start
stops (`ErrDataKeyMissing`), and `secretseal.LoadDataKey` only reads the row.
In `secret_seal_current_lost_row` a host that starts after the loss stops,
and no host makes a new key.

Tests: `TestOpenStore_should_make_the_data_key_before_the_marker`,
`TestOpenStore_should_write_no_marker_when_the_start_stops_at_the_data_key`,
`TestOpenStore_should_stop_when_the_data_key_row_is_missing_after_the_conversion`,
`TestOpenStore_should_recover_from_each_stop_of_a_first_start`,
`TestOpenStore_should_give_two_hosts_that_start_together_one_data_key`.

### Fixed: a stop of a pending row on a project connection left a server with no live row

`fleet_connection_before_start_guard` is the code before the fix. It breaks
`serverOnConnectionHasLiveRow` in 7 steps (61 states):

1. `Manager.Allocate` commits the pending row (`InsertPending`).
2. A stop of the row runs: `DeallocateServer` from the control panel or the
   management API, or the matchmaker. `Manager.Deallocate` reads a pending
   row with no reference. The label search (`stopByLabel`) finds no server
   yet, and `release` runs `ReleasePendingAllocationWithoutRef`: the row is
   released.
3. The start call runs. The plugin starts the server, and the answer is lost
   (the call timeout). `cleanupTry` fails too, because the cluster does not
   answer. `Allocate` calls `markFailed` with `mayRun`, but
   `MarkAllocationFailed` has `status <> 'shutdown'` in its `WHERE` clause and
   changes no row.

A good answer ends in the same state when `MarkReady` changes 0 rows and the
stop in `cleanupAfterMarkReadyFailure` fails: `MarkFailed` with `mayRun`
changes no shutdown row. An answer that does not name the connection
(`endNotUsed`) does the same.

Effect: a server can run on the connection, and no live row names it. No
stop goes to it, and it does not count for the live limit
(`serversUnderLimit`: a second start gets a server). With no fault, the
owner could change a locked field or delete the connection after step 2,
and the start call then went to the old address.

Fixed two ways. `Manager.Deallocate` refuses a pending row with no
reference while its start can still run (`ErrStartInProgress`,
`START_IN_PROGRESS_REFUSED`). A row older than the stale start age plus a
clock margin can be stopped, because the start call has ended by then; the
model has no crash, so it leaves this case out. And `MarkAllocationFailed`
with `may_run`, and `MarkAllocationNotUsed`, make a row that was released
with no reference live again (`REVIVE_RELEASED_ROW`). The revive alone does
not cover the gap: `fleet_connection_revive_only` breaks
`noCallOnGoneConnection` (the owner moves the fleet and deletes the
connection after step 2), `eachServerCanBeEnded` (the revived row names a
deleted connection) and `serverOnConnectionHasLiveRow` (the owner changes
the address after step 2; the stop of the revived row goes to the new
address, finds nothing and releases the row). Tests:
`TestManager_Deallocate_should_refuse_a_pending_row_whose_start_can_still_run`,
`TestManager_StaleRowAge_should_add_the_clock_margin_to_the_stale_start_age`.

### Fixed: a project plugin with no label search released the row of a lost start

A lost answer, a `CleanupResolution` that answered `Unimplemented`, and
`Allocate` marked the row failed with `mayRun` false: a server could run
with a released row. `GetManifest` now refuses a project plugin that cannot
find a server by its label (`ErrNoLabelSearch`). The model takes it that
each project plugin has a label search, so the module of this gap is gone.
Test: `TestGetManifest_should_refuse_a_plugin_that_cannot_find_a_server_by_its_label`.

### Fixed: a stop that did not reach the plugin counted as a failed stop

`fleet_release_count_without_started_call` keeps the former rule. It
breaks `failuresOnlyFromPluginCalls` in 4 steps:
`stopRead("j") breakFields stopCall("j", HostRefusedLate) jobCount`.

1. The cleanup job reads a live row and starts its stop (`stopRow`).
2. A plugin update changes the field list, and the stored values of the
   connection no longer fit it.
3. The part budget of the run ends, and the stop gets its call slot after
   that (`Manager.limited`). The plugin client refuses the call on the host
   (`grpcClient.connection`, before `fleet.NotePluginCall`).
4. `notePluginEnd` set the failed flag for each error once the context had
   ended, and `StopFailedAtPlugin` did not check that a call started. The
   job counted a failed stop (`RecordAllocationStopFailure`).

The count of failed stops could reach
`FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS` with no plugin failure. No
wrong release followed: the operator release needs its own stop to reach
the plugin and fail, and `tryStop` refuses first when the request context
ended. Fixed: `noted` runs `notePluginEnd` only when a plugin call started
during the call, and `JobPluginCallFailed` needs a started call.
`failuresOnlyFromPluginCalls` now holds in `fleet_release_current`. Test:
`TestJobPluginCallFailed_should_not_count_a_host_refusal_when_the_context_ends`.

### Fixed: a URL field marked not_address kept the secrets when it changed

`connection_secret_mark_on_any_field` keeps the former rule. It breaks
`secretSentWithItsAddress` in 2 steps: one owner changes the URL of the
cluster and types no secret, and the save keeps each stored secret.
`settingChanged` skipped each field that the plugin marked `not_address`,
also a URL, a certificate or a key pair id. Fixed: the mark counts only on
a text or choice field (`MarkAllowed`, `notAddress`), `validateField`
refuses a field list with the mark on any other field, and
`settingChanged` ignores it there. `secretSentWithItsAddress` now holds in
`connection_secret_current`, which keeps the marks on the URL and the key
pair id to show that they have no effect. Tests:
`TestSecretsForAddress_should_ask_for_the_secret_when_a_marked_url_or_certificate_field_changes`,
`TestValidateFields_should_allow_the_mark_only_on_a_text_or_choice_field`.

### Rules of the fleet models

Each module turns off one rule and keeps only the actions that its
counterexample needs.

| Module | Rule turned off | Property that fails |
| --- | --- | --- |
| `fleet_connection_no_recheck` | `recheckConnection` reads the connection again (`RECHECK_CONNECTION`) | `noCallOnConnectionGoneBeforeInsert` |
| `fleet_connection_cached_grant_read` | the grant reads of the insert have no cache (`UNCACHED_SECOND_READ`; `FeatureEnabledTx` in place of `FeatureGrantedTx`) | `noStartAfterRevoke`, `noStartAfterRevokeBeforeGrantRead` |
| `fleet_connection_lock_only_with_limit` | `InsertPending` always takes the project lock (`ALWAYS_LOCK`), with no live limit | `liveRowHasConnection` |
| `fleet_connection_limit_counts_ready_rows` | the limit counts each row with `released_at IS NULL` (`LIMIT_COUNTS_UNRELEASED`) | `liveRowsUnderLimit` |
| `fleet_connection_first_read_row` | the start call sends the row of the second read (`START_USES_SECOND_READ`) | `noStaleCredentialCall` |
| `fleet_connection_stop_by_fleet` | a stop uses the connection of the row (`STOP_USES_ROW_CONNECTION`) | `stopReachesServerOfLiveRow` |
| `fleet_connection_no_echo_check` | `checkEcho` (`ECHO_CHECK`) | `readyRowNamesItsServer` |
| `fleet_connection_not_used_released` | `endNotUsed` keeps the row live (`NOT_USED_KEEPS_ROW`) | `serversUnderLimit`, `eachServerCanBeEnded` |
| `fleet_connection_owner_no_lock` | `DeleteConnection` and the save of `UpdateConnection` take the project lock (`lockForChange`, `OWNER_TAKES_PROJECT_LOCK`) | `liveRowHasConnection`, `addressLockedWhileActive` |
| `fleet_connection_owner_counts_ready_rows` | the delete and the locked change count each row with `released_at IS NULL` (`CountUnreleasedAllocationsForConnection`, `OWNER_COUNTS_UNRELEASED`) | `liveRowHasConnection`, `addressLockedWhileActive` |
| `fleet_connection_sweep_no_lock` | `revokedRows` reads the grant and lists the rows under the project lock (`SWEEP_TAKES_PROJECT_LOCK`) | `noInsertAfterSweepRead`, `noServerAfterRevokeSweep` |
| `fleet_connection_sweep_fc_only` | `revokedRows` reads dedicated_servers and fleet_connections (`ConnectionGrantOff`, `SWEEP_READS_BOTH_GRANTS`) | `noSkipWhileGrantOff` |
| `fleet_connection_no_seal_binding` | the sealed fleet config is bound to its target and the second read of a start checks it (`configAD`, `checkConnection`, `SEAL_BINDS_TARGET`) | `fleetConfigWrittenForConnection` |
| `fleet_connection_before_start_guard` | `ErrStartInProgress` and the revive of a released row | `serverOnConnectionHasLiveRow`, `serversUnderLimit` |
| `fleet_connection_revive_only` | `ErrStartInProgress` | `serverOnConnectionHasLiveRow`, `noCallOnGoneConnection`, `eachServerCanBeEnded`, `serverHasConnection` |
| `fleet_release_count_without_started_call` | the cleanup job counts a failed stop only when a plugin call started (`noted`, `JobPluginCallFailed`, `COUNT_NEEDS_STARTED_CALL`) | `failuresOnlyFromPluginCalls` |
| `fleet_release_hook_on_zero_rows` | the commit hook runs only when `ReleaseAllocation` changed one row (`HOOK_ONLY_ON_CHANGE`) | `oneAuditPerRelease` |
| `fleet_release_release_any_row` | `ReleaseAllocation` has `released_at IS NULL` (`RELEASE_ONLY_LIVE`) | `oneRelease` |
| `fleet_release_no_try_stop` | the operator release of failing stops runs its own stop first (`tryStop`, `OPERATOR_TRIES_STOP`) | `noReleaseWhileStoppable` |
| `connection_secret_mark_on_any_field` | the not_address mark counts only on a text or choice field (`MarkAllowed`, `MARK_ONLY_ON_PLAIN`) | `secretSentWithItsAddress` |
| `connection_secret_keeps_secret` | a setting change needs each required secret again (`RETYPE_AFTER_CHANGE`) | `secretSentWithItsSettings` |
| `connection_secret_key_id_keeps_key` | a new key id needs its secret key (`NEW_KEY_ID_NEEDS_KEY`) | `keyPairKeepsItsKeyId` |
| `connection_secret_no_version_check` | the save compares the version (`ErrConnectionStale`, `VERSION_CHECK`) | `noLostUpdate` |
| `connection_secret_required_dropped` | after a setting change, a required secret that is not typed is a field error (`REQUIRED_REFUSED`) | `requiredSecretStored` |
| `fleet_lanes_no_turns` | the lane order by the stored turns (`orderLanes`) | `healthyServedByNextRun`, `everyLaneServed` |
| `fleet_lanes_no_tenant_cap` | the cap of half the workers for one tenant (`othersWait`) | `tenantCapHolds` |

`noCallOnConnectionGoneBeforeInsert` and `liveRowHasConnection` need the
second read and the project lock of the owner together.
`connection_secret_no_version_check` keeps each secret property (51,585
states): each save writes one consistent set of values, so the version
check is needed only against a lost update.

## Limits

- A model is written by hand. A pass says that the model is correct for its
  small bounds (two processes, a ceiling of 4, three tickets). It does not
  prove the Go code. The replay tests are the link between the two.
- Each model lists at its top what it leaves out.
- With two requests and a code that was used before,
  `two_factor_lock_replay_two` checks only `releaseKeepsWrongCodes`, not
  `lockPeriodKeepsBudget`. The comment of the module says why.
- `account_link.qnt` has one address and one player account. A player that
  has a link and a password can prove a second address
  (`ChangePlayerProvenEmail` has no guard on the link).
  `attachVerifiedAccount` then makes no link, but it locks the account of
  the second address and reads its ban, and the Ban and Lift buttons of the
  player page act on both accounts. The model does not check that case;
  integration tests do:
  `TestAccountLink_a_ban_that_arrives_during_an_email_change_should_stop_the_player`,
  `TestAccountLink_a_linked_player_should_get_403_when_it_proves_the_address_of_a_banned_account`,
  `TestAccountLink_a_ban_of_a_player_with_two_accounts_should_stop_the_player_of_the_second_account`,
  `TestAccountLink_a_lift_for_a_player_with_two_accounts_should_lift_the_ban_of_the_second_account`.
- In `account_link.qnt` the bump of a ban is one step: it takes its rows when
  none of them is locked. Postgres takes them from the snapshot of the
  statement. With the account lock of the ban, no row starts to match while
  the bump waits, so the two give the same result for the code as built.
- The first read of the website verify locks the row in the code.
  `account_link.qnt` keeps a plain read, so it has more orders than the code.
- `email_code_attempts.qnt` leaves out the two other writers of the cooldown
  of a player account: `StampPlayerAccountExistsNotice` and
  `ReleasePlayerAccountExistsNotice` (the "account exists" mail of a website
  sign-up). The stamp only moves the cooldown later and mails no code. The
  release clears the column only when it still holds its own stamp, and
  before the stamp the value was empty or older than the cooldown, so the
  cooldown check gives the same answer as before the stamp.
- `fleet_connection.qnt` has two starts, two connections, one owner change
  at a time, and only of `c1` (a locked field or another field, at most one
  save), and one fault (a lost answer, an answer with no echo, or a failed
  stop). A lost answer always has a label search that fails too; a label
  search that ends the server is left out. The model has no retry of
  `Allocate`, no crash (so no stop of a stale pending row, no reconcile of
  the cleanup job), no start refused with no server, no call limit, no
  `Watch`, no grant that is given back, and one grant cache for all hosts.
  `Manager.Deallocate` is one step. The checks of `UpdateConnection` before
  the test (grant, version, locked count) are one step, because the save
  checks each of them again. The secret rule is in `connection_secret.qnt`,
  the failed stops and the audit rows in `fleet_release.qnt`. The owner
  steps and the fleet delete are not in one module: together the check took
  about 7 minutes (1.7 million states) and found no violation.
- `fleet_release.qnt` has one ready row with a reference and its server,
  two owners, the cleanup job and one operator release, a failed-stop limit
  of 2, and at most two faults (the cluster down or up, a plugin update, an
  answer with no echo, a late refusal on the host, a release transaction
  that fails after a good plugin call). It leaves out the start, the label
  search, a deleted connection, the other release reasons (the backend not
  loaded, a plugin change of the connection), the platform check of the
  admin, the list of candidates (`OperatorRelease.List`, one row of each
  tenant in turn and a flag when the list is cut) and the call slots.
- `connection_secret.qnt` has one connection with five fields (a URL, a
  marked plain setting, a key pair, a required and an optional secret), two
  owners, two values for each setting and at most three saves. The test
  call, the address check, the locked check and the grant read are left
  out: they refuse a change or not and write no value.
- `fleet_lanes.qnt` has one part of the cleanup job over 2 or 3 runs, 4 or
  5 lanes in 2 or 3 tenants, and time in ticks. A run is one step with a
  chosen tenant order. It leaves out the call budget (it only lowers the
  lanes of a run), the rows in a lane and their order by failures, a cut
  stop that counts, a failed state call that moves the row back, and the
  database writes of the turns.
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
