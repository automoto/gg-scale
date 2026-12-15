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
typescript`, because the default `rust` backend downloads a second program.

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
  each step. Result: `[ok] No violation found`. The run took approximately 5
  minutes on a laptop.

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
rule into the code of today, where verify sets the password. Signup, verify
and reset read the same predicate, so the R1 trace needs no signup step; only
the R2 trace has one.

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

# v2 model

`auth_v2.qnt` is a model of the design draft "Player email model v2: an email
belongs to a player only when it is proven". The draft is not approved, and no
Go code exists for it. The aim of the model is to break the draft.

The world is the same as in `auth.qnt`: Ann and Bob, one mailbox each, at most
5 player rows, tokens with epochs. New in v2:

- `chs`: one `email_challenges` row for each address. It has the code (`live`,
  `gen`), the wrong guesses for this code (`tries`, at most 2 in the model, 5
  in the draft), the wrong guesses for the address (`life`, at most 3 in the
  model, 20 in the draft), the lock, and the cooldown. It has no owner, no
  password and no kind.
- A row has an email only after proof. There is no `signup_pending` and no
  code on a row.
- Signup, link and profile email change only mint a challenge. Verify with no
  session makes a new player. Verify with a session puts the email on the
  player of the session.
- `verifyRead` / `verifyWrite` and `resetConfirmRead` / `resetConfirmWrite`
  are two steps. Up to 2 requests can be in flight, also 2 of one person.
- `guess` is a wrong code. `tick` ends the cooldowns. `steal` gives a person a
  copy of a live token (a stolen session). `inviteLink` is the invite for one
  given player row; the model takes an honest admin, who gives a row only to
  the person who owns it.

## v2 commands and results

```sh
"$QUINT" typecheck auth_v2.qnt
"$QUINT" test auth_v2.qnt --main auth_v2 --backend typescript --max-samples 5000 --seed 7
"$QUINT" run auth_v2.qnt --main auth_v2 --backend typescript --invariant Safe \
  --max-samples 20000 --max-steps 30 --seed 7
```

- `test`: 28 tests pass (approximately 1 minute). A test with random choices runs 5000 times.
- `run`: `[ok] No violation found` in 20000 runs of 30 steps (seed 7,
  2 to 3 minutes). This is the draft plus the three fixes below, not
  the draft. It
  is evidence, not proof.

A switch at the top of the file is a mutant (`M…`, default `false`) or a fix
to the draft (`F…`, default `true`). This shell function flips the switches
that it gets, and runs the copy:

```sh
v2() {  # v2 "SWITCH ..." RULE MAX_STEPS
  f="${TMPDIR:-/tmp}/auth_v2-flip.qnt"; cp auth_v2.qnt "$f"
  for s in $1; do
    sed -i.bak -e "s/pure val $s = false/pure val $s = ON/" \
      -e "s/pure val $s = true/pure val $s = false/" \
      -e "s/pure val $s = ON/pure val $s = true/" "$f"
  done
  "$QUINT" run "$f" --main auth_v2 --backend typescript \
    --invariant "$2" --max-samples 40000 --max-steps "$3" --seed 7 --mbt
}
```

## v2 rules

| Rule | In the model |
|---|---|
| R1 an email goes on a row only with a code that was mailed to that address, in a request that made the row or held its session (and its password, if it had one) | history flag in `verifyWrite`, and a state invariant: the password of a row with email E is a password of the owner of E. An invite is a second proof (magic link). |
| R2 a request with no session never changes an existing row | history flag. Reset confirm changes the password and the epoch of its own row: the draft must name this exception. |
| R3 a code counts only for the address it was mailed to | history flag in `verifyWrite` |
| R4 a session alone never sets or replaces credentials on a row that has an email, a password or an account | history flag in `verifyWrite`: the row had one of the three, and the request did not show the password of the row |
| R5 no live token for a disabled or unlinked row | state invariant |
| R6 the guess budget of an address cannot be restarted | the history field `wrong` counts all wrong guesses for the address; state invariant `wrong <= MAX_LIFE`. Only a correct code starts again. |
| R7 no address is held | tests `r7AnnTest`, `r7BobTest`: 16 random steps, then the owner alone waits for the cooldown, signs up if it has no usable code, and verifies. The test fails if the owner does not get a row with the address. Not necessary when the address is locked, when a row has the address (also a disabled row, or an invited row with no password), or when the quota is full. About half of the 16 random steps do nothing. The simulator cannot check "there is a continuation" as an invariant, so this is a test on sampled states. |
| Once (not in the draft) a code is redeemed one time | history flag |

## Findings with all mutants off

The committed model is the draft plus three fixes (F1, F2, F3). Finding 1
follows from the text of the draft. Findings 2 and 3 are points on which the
draft says nothing (locks); the model shows the result of no lock and no
compare. Finding 4 is a decision for the owner.

1. **R4 breaks: verify with a session ignores the guard of link.** A player
   can have an email and an account and no password: an admin linked the
   player by invite (the state of the integration test
   `an_invited_player_with_an_account_and_no_password`). Link and profile
   change refuse this player. But signup mints a challenge with no session
   and no guard, and the draft says for verify with a session: "P has no
   password: sets P's email and this password". So a stolen session replaces
   the email with an address of the thief and sets a password.
   Command: `v2 "F1_VERIFY_HAS_LINK_GUARD" R4 30` (found in less than 1
   minute, trace of 25 steps). The steps that count: `inviteLink(Bob, row 2)`,
   `signup(Ann)`, `steal(Ann, row 2)`, `verifyRead(Ann, address Ann, session
   of row 2)`, `verifyWrite`. The player of Bob then has the email and the
   password of Ann. Test `eInvitedTest` is the same attack in 6 steps; it
   fails with F1 off.
   Smallest change (F1): verify with a session, for a player with no
   password, has the same guard as link: no email and no account.
   The R4 flag does not count a code for the email that the row has now: that
   is a proof of the mailbox of the row, as in a reset.
2. **The draft must specify a guarded write or a row lock for verify with a
   session.** If the checks on the player row are in the READ only, the row
   can change before the write. Test `thiefRaceTest`: the owner and a thief
   verify on one player with no credentials, each with its own address; the
   second write replaces the email and keeps the password of the first. The
   test fails with F3 off. The simulator did not find this in 40000 runs of 30
   steps (`v2 "F3_GUARDED_WRITE" R4 30`: no violation found), so the test is
   the evidence. Smallest change (F3): the UPDATE has the guard in its WHERE
   clause, as `LinkPlayerEmailCredentials` has today, or the read locks the
   player row.
3. **The draft must specify compare-and-delete for the challenge.** The draft
   says "Deletes the challenge" and no more. Without a compare, a request
   that read an old code finishes after a new code replaced it or after
   another request used it. Command: `v2 "F2_COMPARE_AND_DELETE" Once 30`
   (found; trace of 28 steps: two reset confirms with a new mint between
   them). Test `cTest` fails with F2 off. `Once` is not a rule of the draft;
   R1 to R7 stayed green, because only the owner of the mailbox can present
   a code. Smallest change (F2): the write deletes the challenge only if it
   still has the code from the read.
4. **A disabled player with no proven email gets a new, enabled player.**
   Test `gDisabledUnprovenTest`: `anonymous(Ann)`, `link(Ann, row 0, address
   Ann)`, `disable(row 0)`, verify with no session: Ann has a new player with
   her address. v2 cannot refuse this, because a challenge has no owner
   (principle 3). The code of today refuses the same sequence (the address is
   on the disabled row; `TestPasswordReset_should_not_create_a_player_past_a_lifecycle_control`).
   No rule R1 to R7 covers it. The owner must accept it or add a rule.

With the three fixes off, `v2 "F1_VERIFY_HAS_LINK_GUARD F2_COMPARE_AND_DELETE
F3_GUARDED_WRITE" Safe 30` finds a violation.

The draft must also say:

- Link and profile change for an address that a row has: 409, no mint. If
  they mint, the "verify" mail has a code that reset confirm accepts, because
  a challenge has no kind.
- One code works for verify and for reset (no kind). The model found no harm:
  for a proven address only reset can succeed, for a free address only verify.
  This must be a decision, not an accident.
- The lock and the guess counters are in the challenge row. A cleanup job
  must not delete a row before its 24 h window ends, or R6 breaks. (Expiry is
  not in the model.)
- R1 must name the invite as a second proof of an address. R2 must name
  reset confirm.
- A player with an email or an account and no password has no way to get a
  password (also today).

## Replay of the old findings

| | Old finding | Result in v2 | Test or reason |
|---|---|---|---|
| a | The attacker links or sets the address of the victim; the victim signs up and verifies. | Refused. The victim gets a new player. The row of the attacker gets nothing: it cannot read the code. | `aTest`, `aSquatterTest` |
| b | The attacker signs up first with the address of the victim and its own password. | Cannot be expressed: signup stores no password (principle 3). Only the password in verify counts. | `bTest` |
| c | A stranger sends more signups during the signup of the owner. | Inside the cooldown: no change. After it: a new code, which the owner gets too. A verify that read the old code fails (F2); the newest code works. | `cCooldownTest`, `cTest` |
| d | Reset code for the own address, email change to the address of the victim, reset confirm for that address. | Refused: the row keeps its email until the proof (principle 1), so no row has the address of the victim. | `dTest` |
| e | A stolen session, player with a password. | Refused: link answers 409, profile change only mints, verify needs the current password. | `eLinkTest`, `eTest` |
| e | A stolen session, player with an email or an account and no password. | Refused only with fix F1. The draft as written accepts it (finding 1). | `eInvitedTest` |
| f | Use up the budget through one player, continue through a second player or request kind. | Refused: the counters are on the challenge of the address. | `fCodeUsedUpTest`, `fTest`, R6 |
| g | A disabled or unlinked player tries each path. | A player with a proven email: refused on each path (login, external sign-in, reset request, reset confirm, signup, verify with the old session), and verify with no session makes no second player (unique index). A disabled player with no proven email: NOT refused; its owner gets a new, enabled player (finding 4). | `gDisabled…Test` (7), `gUnlinked…Test` (4), `gDisabledUnprovenTest` |
| h | Two verifies, verify against resend, verify against signup, at READ and WRITE level. | Two verifies: one gets the address. A new mint between READ and WRITE: the write fails (F2), the newest code works. | `hTest`, `thiefRaceTest`, `cTest`, the simulator |
| i | A player with a session and a caller with no session have the same live code. | The first WRITE gets the address. The second fails (unique index, F2). Never the two. If the code leaks, the attacker can be first; a leaked code is a lost mailbox, as today. | `iTest` |
| j | An attacker keeps one address busy. | No address is held without the lock: from each sampled state the owner finishes alone in at most 4 steps (wait, signup, verify READ, verify WRITE). An attacker can make one new code for each cooldown; the owner uses the newest. The bound is the lock: `MAX_LIFE` wrong guesses (20 in the draft) lock the address for 24 h, with no mailbox and no session, and this can repeat each day. The draft accepts this. | `r7AnnTest`, `r7BobTest` |

## v2 mutants

Each row is one switch, with F1, F2 and F3 on.

| Mutant | Guard that it removes | Command | Rule | Result |
|---|---|---|---|---|
| M1 | Verify with a session asks for the current password. | `v2 "M1_NO_CURRENT_PASSWORD" R4 30` | R4 (and R1) | Found, trace of 18 steps. Not found with 8 to 11 steps. |
| M2 | A correct code deletes the challenge. | `v2 "M2_CHALLENGE_STAYS" Once 6` | Once | Found, 5 steps: `signup(Ann)`, `verifyRead(Ann)`, `verifyWrite`, `resetConfirmRead(Ann)`, `resetConfirmWrite`. R1 to R7 stay green: only the owner can present the code, and the unique index refuses a second player. |
| M3 | The guess budget is for each address. | `v2 "M3_BUDGET_PER_PLAYER" R6 12` | R6 | Found, trace of 9 steps: one wrong guess with no session, then 3 through a signed-in player; 4 wrong guesses with a budget of 3. Not found with 6 to 9 steps. |
| M4 | The code must be the code of the address in the request. | `v2 "M4_CODE_NOT_BOUND" R3 3` | R3, R1 | Found, 3 steps: `signup(Ann)`, `verifyRead(Ann, address Bob, no session)`, `verifyWrite`. Ann has a player with the address of Bob. |
| M5 | Reset is for a proven address only. | `v2 "M5_RESET_UNPROVEN" R2 7` | R2 | Found, 7 steps. The reset moves the address off a row that it cannot see (here a row with no password; the same for a disabled row) to a new player. If no row has the address, the mutant only makes a player, as verify with no session does, and breaks no rule. |

M1 needs a stolen session and a player with a password, 8 steps at the
minimum. The trace: Ann steals a session of the player of Bob (email and
password of Bob), and verifies her own address on it with no password. The
player has the email of Ann and the password of Bob.

## v2: not modelled

- Code expiry, the end of the 24 h lock, and a correct guess by an attacker.
- A completed email change. It needs a second mailbox of the same person, and
  each person has one. The model has this path only as refused (tests d, e)
  and with mutant M1.
- Lifecycle state at the WRITE of verify: a player that is disabled between
  READ and WRITE gets the email.
- Bans, the signup switch, delete requests, refresh tokens, change password,
  Steam link, the global account password, more than one project.
- A dishonest admin (an invite link for the player of another person).
- The migration.
