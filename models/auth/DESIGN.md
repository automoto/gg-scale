# Player email model v2: an email belongs to a player only when it is proven

Status: approved on 2026-12-15. `auth_v2.qnt` in this folder is the model of this design; the README has the run results.

## Principles

1. A player row holds an email only after proof. The unique index on (project, email) then covers proven emails only.
2. Each proof has one meaning:
   - the emailed code proves control of the mailbox;
   - a session proves "this device is signed in as player P";
   - a password proves the owner of a player that has one.
3. The code proves the address. The request that redeems it says who gets the address. A pending entry stores no owner and no password.
4. Every path that makes a session checks the lifecycle state and takes the session epoch in the same read.

## State

`email_challenges`, one row per (tenant, project, email):
code hash and salt, expiry, attempts for this code, lifetime attempts, lock, last-sent time.
No player id, no password, no "kind".

`project_players`: `email` is NULL or proven. `email_verified_at` is set when `email` is set.
Removed: `signup_pending`. No longer used: the per-row verification code columns (dropped in a later release).

## Flows

| Call | What it does |
|---|---|
| `POST /v1/auth/signup {email, password}` | Mints a challenge for the address and mails the code. Creates no player, takes no quota slot, stores no password. If a proven row has the address: notice mail. Always 202. |
| `POST /v1/auth/link {email, password}` (session) | Same: mints a challenge for the address. Refused (409) if the player has an email, a password or an account, as today. Refused (409) with no mint if a proven row has the address. |
| `PATCH /v1/profile {email}` (session) | Same: mints a challenge. The row keeps its current email. Needs a player that has a password. Refused (409) with no mint if a proven row has the address. |
| `POST /v1/auth/verify/resend {email}` | Mints a new code if a challenge exists and the cooldown has passed. |
| `POST /v1/auth/verify {email, code, password}` with NO session | Code correct: creates a new verified player with this email and password, takes the quota slot, links the account. Deletes the challenge. |
| `POST /v1/auth/verify {email, code, password}` WITH a session of player P | Code correct and P has no password: P must have no email and no account (the guard of link); then sets P's email and this password. P has a password: `password` must be P's current password; then sets P's email. Deletes the challenge. |
| `POST /v1/auth/password-reset` and confirm | Proven emails only. Sets the password of that row, bumps the epoch. |
| Invite accept | No unverified rows exist, so there is nothing to detach. |

All calls that mint a code share one cooldown per address. The attempt budget (5 per code, 20 per 24 h, then a lock) is on the challenge, so it follows the address.

Three points that the model showed to be necessary:

- The write in verify with a session carries its guard in the UPDATE (no email, no account, no password; or the compared password hash), or the read locks the player row. A check in the read alone is not enough.
- A correct code deletes the challenge with a compare: the delete names the code hash that was checked, and 0 rows means the code is no longer the live one.
- A cleanup of old challenges keeps a challenge until its 24 h budget window has ended.

## Points the model does not cover

**The signup switch and the quota.** Verify with no session creates a player, so it is a signup. With `PLAYER_SIGNUP_DISABLED` on it answers the same 403 as signup, and it checks and takes the player quota. Without this, a signed-in anonymous player could link an address and then verify with no session to make an email player while signup is off.

**The session on verify is optional, not lenient.** No session header: the call is a signup verify. A session header that is expired, stale or malformed: 401. It never falls through to "no session", or a link would end as a new player.

**Reset codes stay apart.** A reset code lives on the proven player row, as today. A verification code lives in `email_challenges`. Neither is accepted in place of the other.

**Rollout with the previous release.** v0.11.1 runs next to the new release during a deploy and is the rollback. It still writes an unverified email on the player row (signup, link, profile change). The new code treats such a row as a row with no email:

- every lookup by email needs `email_verified_at IS NOT NULL`;
- before verify writes a proven email, it clears the same address from rows where it is not verified, in the same transaction, so the unique index does not refuse the write;
- the migration clears unverified emails one time.

A signup that starts on one release and verifies on the other fails with the bad-code answer; the player signs up again. The clear in verify is removed in a later release, when no supported release writes unverified emails.

## Rules to check in the model

- R1 A row has email E only if a live code that was mailed to E was presented, and the row was created in that request or the request held the row's session (and the row's password, if it had one). Invite accept is the other way: the magic link proves the address.
- R2 A request with no session never changes an existing player row. Reset confirm is the exception: it changes the password and the epoch of the row that has the proven address.
- R3 A code counts only for the address it was mailed to (the challenge is keyed by the address).
- R4 A session alone never sets or replaces credentials on a row that has an email, a password or an account.
- R5 No live token exists for a disabled or unlinked row.
- R6 The guess budget for an address cannot be restarted by another player or another request kind.
- R7 No address is held: for every address, its mailbox owner can always finish a signup with the newest code they received, unless the 24 h lock is active.

## Known limits (accepted, same class as today)

- A hostile caller can make the server mail a new code to an address once per cooldown, which makes the owner's older code invalid. The owner uses the newest mail.
- A hostile caller can spend the guess budget of an address and trigger the 24 h lock for that address.
- A stolen session of a player with no credentials can attach its own email and password (that is what link is for).
- A disabled player whose email was never proven can sign up again and get a new player. A pending address has no owner, so the server cannot tell that it is the same person. A ban on a proven account still holds.
- A player with an account and no password (invited) cannot change its email inside the project.

## Client-visible changes against main

1. Verify with a session attaches the email to the signed-in player; verify with no session creates a player. The SDKs send the session token on verify when the client is signed in.
2. An email change on a player with a password is confirmed with the current password in the verify call.
3. Login before verify answers 401 (no row), not 403 "email not verified".
4. `GET /v1/profile` shows the old email until the new one is proven.
5. The `password` in signup and link is checked for format only; the password in verify is the one that counts (already true for signup since PR 140).
6. Password reset for an unverified address does nothing (the owner signs up again).

## Migration

- New table `email_challenges` (expand).
- Rows with an unverified email: move the address to a challenge, clear the email on the row (production has none).
- Drop `signup_pending` (in no release tag).
- The per-row verification columns stay until a later release (the previous release still reads them).

## Old findings to replay against the model

Strix 1 to 15 on PR 140, Watson's, and C3, C4, C8, C9 from the deep review. Each must be either impossible by construction (say which principle) or blocked by a named rule.
