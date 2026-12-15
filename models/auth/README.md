# Quint model of player authentication and account linking

`auth.qnt` is a small model of the player sign-in flows of the API server. The
Quint simulator runs random sequences of API calls and checks five security
rules after each step. The model follows `main` plus pull request 144.

[Quint](https://quint-lang.org) is a specification language with the logic of
TLA+ and a syntax near TypeScript.

## What the model covers

- Two persons, Ann and Bob. Each person owns one mailbox, so a person is also
  an address. The two are symmetric: each one can be the attacker.
- One project with at most 5 player rows (`MAX_ROWS`, also the player quota).
- For each row: the kind of external id, the email, verified, who knows the
  password, `signup_pending`, the global account, disabled, unlinked, the live
  verification code and the live reset code (each with the address it was
  mailed to), and the session epoch.
- Access tokens: who holds the token, for which row, with which epoch. A token
  is live while its epoch is equal to the epoch of the row.
- A person can send only a code that was mailed to its own mailbox, and only a
  password that it set.

## Not modelled

- Code expiry, resend cooldowns, attempt limits and lockouts.
- The signup switch (`PlayerSignupDisabled`), bans, and delete requests.
- Refresh tokens and the `sessions` table. The model has access tokens only.
- Change password, and enable after a disable.
- `POST /v1/auth/link/steam` (it puts a Steam identity on a row).
- The invite that an admin makes for one given player row
  (`BindPlayerLinkedEmail` with a target row). The model has the invite by
  email only.
- The password and the portal session of the global account
  (`player_accounts`). The model keeps only which account a row has.
- Stolen tokens and shared passwords. A token belongs to the person who signed
  in.
- More than one project or tenant.

## Install and run

Quint needs Node.js 18 or later. Install it outside the repository:

```sh
npm install --prefix "$HOME/quint-tool" @informalsystems/quint
QUINT="$HOME/quint-tool/node_modules/.bin/quint"
```

The results below are from Quint 0.35.0. Java is not necessary: these commands
do not use `quint verify`. Each `run` and `test` command has `--backend
typescript`, because the default `rust` backend needs a second program.

Run the commands from this directory.

```sh
"$QUINT" typecheck auth.qnt
"$QUINT" test auth.qnt --main auth --backend typescript
"$QUINT" run auth.qnt --main auth --backend typescript --invariant Safe \
  --max-samples 20000 --max-steps 30 --seed 144
```

- `typecheck` prints nothing when the model is correct.
- `test` replays 8 scenarios from the integration tests. All 8 pass.
- `run` makes 20000 random runs of 30 steps and checks `Safe` (all rules) after
  each step. Result: `[ok] No violation found`. The run took 7 minutes on a
  laptop that did other work at the same time.

## Actions

Each action is one API flow. A request that the server refuses changes
nothing, so the model does not have it as a step.

| Action | Route | Go handler | SQL queries |
|---|---|---|---|
| `anonymous` | `POST /v1/auth/anonymous` | `authAnonymous` (`auth.go`) | `CreateAnonymousPlayer` |
| `signup` | `POST /v1/auth/signup` | `authSignup` (`auth.go`) | `UpsertUnverifiedEmailPlayer` |
| `resend` | `POST /v1/auth/verify/resend` | `resendVerify` (`auth_password_reset.go`) | `GetPlayerVerificationState`, `SetPlayerVerificationCode` |
| `verify` | `POST /v1/auth/verify` | `authVerify` (`auth.go`), `attachVerifiedAccount` (`auth_link.go`) | `GetPlayerVerificationState`, `MarkPlayerVerified`, `GetPlayerByEmail`, `BindPlayerLinkedEmail` |
| `login` | `POST /v1/auth/login` | `authLogin` (`auth.go`) | `GetPlayerByEmail` |
| `link` | `POST /v1/auth/link` | `authLinkEmail` (`auth_link.go`) | `LinkPlayerEmailCredentials` |
| `profileEmail` | `PATCH /v1/profile` | `profilePatch` (`profile.go`) | `GetProfileEmailState`, `UpdateProfileEmail` |
| `resetRequest` (`resetRequestRead`, `resetRequestWrite` with mutant 6) | `POST /v1/auth/password-reset` | `resetRequest` (`auth_password_reset.go`) | `GetPlayerPasswordResetState`, `SetPlayerPasswordResetChallenge` |
| `resetConfirm` | `POST /v1/auth/password-reset/confirm` | `resetConfirm`, `claimProvenEmail` (`auth_password_reset.go`) | `GetPlayerPasswordResetState`, `CompletePlayerPasswordReset`, `DetachUnverifiedPlayerEmail`, `UpsertUnverifiedEmailPlayer`, `MarkPlayerVerified` |
| `inviteAccept` | `POST .../invite/accept` (portal) | `inviteAcceptHandler` (`internal/players/invite.go`) | `GetPlayerForAccountLink`, `LinkPlayerToAccount`, `DetachUnverifiedPlayerEmail`, `CreateLinkedPlayer` |
| `extRead`, `extFinish` | `POST /v1/auth/steam`, `POST /v1/auth/custom-token` | `authSteam` (`auth_steam.go`), `authCustomToken`, `signInExternalPlayer` (`auth.go`) | `GetPlayerByExternalID`, `UpsertPlayerByExternalID` |
| `disable` | `POST /v1/auth/disable`, admin disable | `disablePlayer` (`auth_account.go`), `projectadmin.SetPlayerDisabled` | `SetPlayerDisabledSelf`, `SetPlayerDisabledInProject` |
| `unlink` | portal unlink | `unlinkProjectPlayer` (`internal/players/account.go`) | `UnlinkPlayerFromAccount` |

The Go files without a path are in `internal/httpapi/`. The queries are in
`internal/db/queries/` (`auth.sql`, `player_accounts.sql`, `profile.sql`,
`players_control_panel.sql`).

## Races

The database isolation is READ COMMITTED. The model uses these rules:

- A flow that is one SQL statement is one step: `signup`, `link`.
- `verify`, `resend`, `resetRequest` and `resetConfirm` read the row with
  `FOR UPDATE` and then write only that row (or a new row). The lock holds off
  each other writer of the row until the commit, so the flow is one step.
  Mutant 6 removes the lock of `resetRequest`: then the read and the write are
  two steps.
- `login` reads the lifecycle state and the epoch in one statement, so it is
  one step.
- External sign-in has no lock. `extRead` gets the lifecycle state and the
  epoch in one statement. `extFinish` makes the token. Each other action can
  run between the two steps.
- `inviteAccept` and `profileEmail` read without a lock and then write. The
  model has them as one step. This is a limit of the model.

A first version had a READ step, a WRITE step and a row lock for `verify`,
`resetRequest` and `resetConfirm`. The lock let no other writer in between, so
it showed no more behaviour, and each flow cost one more step. With the same
step weights, 3000 samples on each of 2 seeds did not find mutant 3 against
R1; the one-step model found it on the 2 seeds. Thus the model has one step
for these flows.

## Rules

| Rule | Meaning | In the model |
|---|---|---|
| R1 | No takeover. If a row is verified with an address, only the owner of that mailbox has access to the row. Access is: knows the password, holds a live token, or owns the external identity. | state invariant |
| R2 | Signup never changes a row that it did not create. | history flag `r2Broken`, and the row field `bySignup` |
| R3 | A code counts only for the address it was mailed to: a live code on a row was mailed to the address that the row has now. | state invariant |
| R4 | A session alone never sets a password on a row that has an email, a password or an account. | history flag `r4Broken` |
| R5 | No live token for a disabled or unlinked row. | state invariant |

R2 and R4 are rules about one step. The step leaves no mark in the rows, so a
history flag records it. `Sane` checks the bounds of the model itself. `Safe`
is all rules together.

## Mutants

A mutant is a `pure val` switch at the top of `auth.qnt`. Each switch removes
one guard that a past review found missing. All switches are `false` in the
real model. Quint cannot set a `pure val` from the command line, so this shell
function makes a copy with one switch on and runs the copy:

```sh
mutant() {  # mutant SWITCH RULE MAX_STEPS
  sed "s/pure val $1 = false/pure val $1 = true/" auth.qnt > "${TMPDIR:-/tmp}/auth-$1.qnt"
  "$QUINT" run "${TMPDIR:-/tmp}/auth-$1.qnt" --main auth --backend typescript \
    --invariant "$2" --max-samples 60000 --max-steps "$3" --seed 7 --mbt
}
```

`--mbt` adds the action name and its arguments to each state of the trace.
Each command below prints `[violation] Found an issue` in less than 2 minutes.
The "Steps" column is the smallest `--max-steps` value that was tried and
found the violation.

| Mutant | Guard that it removes | Command | Rule | Steps |
|---|---|---|---|---|
| 1 | Signup and verify tell a pending signup by `signup_pending`. The mutant uses the old rule, the `user_` id prefix. | `mutant M1_ID_PREFIX_RULE R1 4` | R1 | 4 |
| 1 | The same. | `mutant M1_ID_PREFIX_RULE R2 4` | R2 | 4 |
| 2 | Reset confirm moves an unverified address to a new player. The mutant sets the password on the row. | `mutant M2_RESET_SETS_PASSWORD R1 7` | R1 | 7 |
| 3 | A profile email change drops the reset code. | `mutant M3_RESET_CODE_SURVIVES R3 4` | R3 | 4 |
| 3 | The same. | `mutant M3_RESET_CODE_SURVIVES R1 5` | R1 | 5 |
| 4 | Link refuses a row that has a password or an account. The mutant checks the email only. | `mutant M4_LINK_EMAIL_ONLY R4 4` | R4 | 4 |
| 5 | External sign-in reads the epoch together with the lifecycle state. The mutant reads it when it makes the token. | `mutant M5_LATE_EPOCH_READ R5 3` | R5 | 3 |
| 6 | Reset request reads the row `FOR UPDATE`. The mutant has no lock. | `mutant M6_RESET_REQUEST_NO_LOCK R3 5` | R3 | 5 |

Traces (seed 7):

1. Mutant 1, R1: `extRead(Ann)`, `extFinish(Ann)`, `link(Ann, row 0, address Bob)`,
   `verify(Bob, address Bob)`. Ann signs in with a custom token and links the
   address of Bob. Bob uses the code from his mailbox. The row is now verified
   with his address and has his password, but Ann can sign in to it.
2. Mutant 1, R2: `extRead(Bob)`, `extFinish(Bob)`, `link(Bob, row 0, address Bob)`,
   `signup(Ann, address Bob)`. Signup mints a new code for a row that a link
   made.
3. Mutant 2, R1: `extRead(Ann)`, `extFinish(Ann)`, `link(Ann, row 0, address Bob)`,
   `resend(address Bob)`, `resetRequest(address Bob)`,
   `resetConfirm(Bob, address Bob)`, `verify(Bob, address Bob)`. The reset
   gives the row of Ann the password of Bob, and then Bob can verify it. Ann
   can sign in to it with her custom token. The `resend` step is not
   necessary: 6 steps are sufficient, but 60000 samples of 6 steps did not
   find them.
4. Mutant 3, R3: `anonymous(Bob)`, `link(Bob, row 0, address Bob)`,
   `resetRequest(address Bob)`, `profileEmail(Bob, row 0, address Ann)`. The
   row has the address of Ann and a reset code that was mailed to Bob.
5. Mutant 3, R1: the 4 steps of trace 4, then `resetConfirm(Bob, address Ann)`.
   Bob gets a new verified player with the address of Ann and his password.
6. Mutant 4, R4: `anonymous(Ann)`, `link(Ann, row 0, address Ann)`,
   `inviteAccept(address Ann)`, `link(Ann, row 0, address Bob)`. The invite
   moves the address to a new player. The first row keeps its password, and
   the second link replaces it.
7. Mutant 5, R5: `extRead(Bob)`, `disable(row 0)`, `extFinish(Bob)`. The token
   has the new epoch, so it is live for a disabled row.
8. Mutant 6, R3: `anonymous(Bob)`, `link(Bob, row 0, address Ann)`,
   `resetRequestRead(address Ann)`, `inviteAccept(address Ann)`,
   `resetRequestWrite`. The invite moves the address to a new player between
   the read and the write. The reset code goes on a row that does not have the
   address.

Notes on mutant 1: the model has no id strings. An external identity stands
for a custom-token id that starts with `user_` (the developer chooses the id).
The old code replaced the password at signup; the mutant puts the old prefix
rule into the code of today, where verify sets the password.

With all switches off, the same rules hold in the run of "Install and run".

## Limits of the result

- Random simulation is not exhaustive. "No violation found" in 20000 runs of
  30 steps is evidence. It is not proof.
- A long attack is hard to find at random. The traces above have 3 to 7
  steps. A mutant that needs many more steps can stay hidden.
- The step action runs `inviteAccept`, `disable` and `unlink` in one step out
  of four. Without this, these actions use up the rows and the addresses in
  the first steps of most runs. Each state stays reachable.
- The first seed that was tried (144, 20000 samples) found mutants 2, 3 (R1)
  and 4 only with 7 or 8 steps. The commands above use seed 7 and 60000
  samples.
- The model is not the code. A change in a handler or a query needs the same
  change in `auth.qnt`.
- `quint verify` (Apalache, needs Java) can check the same invariants for all
  runs up to a bound. This was not done.
