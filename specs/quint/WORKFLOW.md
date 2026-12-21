# Workflow: find bugs with a Quint model

This document records how the models in this directory were made, and gives
the steps to model another part of the server. `README.md` has the results.

## When a model is the right tool

Use a model when all of these are true:

- Two or more actors change the same state: processes, requests, background
  jobs, or a player and a thief with the same token.
- The code checks and writes in separate steps: two SQL statements, a store
  call and then a local update, or a call to another service and then a
  commit.
- A bug has a high cost: a security gap, a limit that does not hold, or
  players who cannot connect.

Do not use a model for one function with no shared state (write a unit test
or a fuzz test), for the result of one SQL query, for performance, or for
the UI.

Signs of a good target in the code: `expires_at`, lease, claim, generation,
epoch, retry, timeout, "best effort", a sweeper or cleanup job,
`FOR UPDATE SKIP LOCKED`, and a comment that says a case cannot occur.

## How the first three models were made

1. **Selection.** A search of the repository for the signs above gave three
   targets: the connection cap (leases in Postgres), player sessions (a race
   that was fixed a short time before, so a known bug was available to test
   the method), and the matchmaker (claims, and a server allocation that is
   outside the database transaction).
2. **Reading.** For each target, the Go and SQL code was read and written
   down as a list of steps. Each step names its function.
3. **Models.** Each model has 250 to 320 lines. Each proposed fix is a
   constant, so one file gives the code as it is and the code with the fix.
4. **Tool selection.** Three ways to run a model were tried on the first
   model:

   | Command | Result |
   | --- | --- |
   | `quint run` (random simulation) | Found only the shortest counterexample (8 steps) in 20 000 samples. |
   | `quint verify` (Apalache, the default) | Did not finish in 10 minutes. |
   | `quint verify --backend=tlc` | Found each counterexample. 25 seconds to 2 minutes for each check. |

5. **Size.** The first connection cap model did not finish: TLC generated
   more than 67 million states. A limit of two store faults and a shorter
   clock made it 900 000 states.
6. **Results.** Four gaps, one design decision, and the known race found
   again in 6 steps.
7. **Proof.** Each counterexample was replayed as a Go test against the real
   code. Each test failed in the way that the model showed.
8. **Fixes.** Each fix was modelled before a proposal was written. The first
   fix for finding 1 was wrong, and TLC found a second path in 12 steps.

## The steps

### 1. Select one protocol and set the scope

One model covers one protocol, for example "refresh-token rotation" and not
"auth". Write at the top of the file which Go and SQL files the model
follows and what it leaves out.

### 2. Read the code and list the atomic steps

The most important decision is where one step ends, because the checker puts
the steps of other actors between each two steps. If the steps are too large,
the model hides the bug.

| In the code | In the model |
| --- | --- |
| One SQL statement (READ COMMITTED) | One step. A transaction with three statements is three steps. |
| `SELECT ... FOR UPDATE` | A lock variable. Other actors that need the row cannot do their step until the commit. |
| Code under one mutex with no I/O | One step. |
| A call to a store or another service | One step with an `Outcome` (see step 5). |
| A background loop (renew, sweeper, cleanup job) | An action that can occur at any time. |
| A process crash | An action that resets the local state of the process and keeps the store. |
| Time | An integer `now` and a `tick` action with an upper limit. |

Read the SQL, not only the Go code. Two of the four findings come from a
`WHERE` clause (`expires_at > now`, `revoked_at IS NULL`) that the Go caller
does not show.

### 3. Write the properties in plain words

Write the properties before the model. A property is a condition that must
hold in every state, for example: "After a logout, no token of that login can
refresh." Ask these questions:

- What does the feature promise to the user or the operator?
- Which two records must always agree?
- What must never be left with no owner (a server, a lock, a reservation)?
- Which counter has a limit?

### 4. Write the model

Copy `template.qnt`. It is a small, complete model that shows each
convention:

- One `pure def` for each function of the real code, with the name of the
  function in the comment. A reviewer can then compare the two.
- One `const` flag for each proposed fix. `false` is the code as it is.
- Instance modules at the end of the file: `<name>_current` with each flag
  `false`, and `<name>_fixed` with each flag `true`.
- History variables for facts that a property needs and the code does not
  store, for example "the last call returned Ok".

Follow the code as it is, including the parts that look wrong. Do not make
the model better than the code.

### 5. Add the faults

Give each call to a store or a service an outcome with three values:

```quint
type Outcome = Ok | Fail | Ambiguous
```

`Ambiguous` means that the store committed, but the caller got an error. It
occurs when a timeout ends the call or the connection drops after `COMMIT`
was sent. `db.Pool.Q` returns such a commit as an error. Two of the four
findings need this outcome, and tests almost never use it.

Add these faults where they apply: a crash between two steps, a lease that
ends while a call is open, a request that arrives two times, and a client
that uses an old token.

### 6. Make the state space small

Start with the smallest numbers that can show a conflict: two actors, a
limit of 2 to 4, two or three records. Add a counter that limits the number
of faults (`MAX_FAULTS`) and an upper limit for the clock. A check that
visits fewer than about 2 million states finishes in less than 2 minutes on
4 cores.

Most concurrency bugs need few actors and few steps. The counterexamples of
the four findings have 12 steps or fewer.

### 7. Show that the model can make progress

A model that cannot do anything satisfies each invariant. Before you trust a
result of `ok`, do these two checks:

- Write an invariant that says the good result never occurs, for example
  `neverMatches`. The checker must find a violation. This shows that the
  model can reach the result.
- If the code had a bug of this type before, add a flag that puts the old
  code back. The checker must find that bug. `player_sessions_no_generation`
  is the example.

### 8. Run the checker and read the counterexample

```sh
npx @informalsystems/quint@0.35.0 verify <file>.qnt --main=<module> \
  --backend=tlc --invariant=<name> --verbosity=3
```

TLC prints the shortest sequence of states that breaks the invariant. Each
state starts with the action and its arguments, for example
`State 2: <..._reserve("a", [Ambiguous ...])>`, and then gives each variable.
Write the sequence down as a list of calls to the Go code.

### 9. Classify each violation

For each step of the counterexample, read the Go and SQL code again and ask:
"Can the real code do this step in this state?" There are three results:

| Result | What to do |
| --- | --- |
| The model is wrong: the code cannot do the step. | Correct the model and run again. This is the most frequent result at the start. |
| The code does this on purpose. Look for a test or a comment that requires it. | Keep the invariant, set its line in `check.sh` to `violation`, and record the decision in `README.md`. |
| The code can do each step, and nothing requires the result. | This is a gap. Continue with step 10. |

Write down what starts the sequence in production (a timeout, a failover, a
stolen token) and how probable it is. A gap with no realistic trigger is not
worth a fix.

### 10. Replay the counterexample in Go

A counterexample in a model is a hypothesis. A Go test that fails is the
proof.

- Write one test for each path, with the usual conventions of `AGENTS.md`.
- For a lost response, wrap the in-memory store so that one call does its
  work and then returns an error. `regionGrantStore.loseNextSync` and
  `lostCommitResponseQueue` are examples.
- Run the test and make sure that it fails for the reason that the model
  gave. If it passes, the model is wrong: go back to step 9.
- Then commit the test with a skip, so that the test suite stays green:

  ```go
  t.Skip("known gap: <what occurs>. See specs/quint/README.md.")
  ```

### 11. Model the fix

Add a `const` flag for the fix and check the `_fixed` module against all
invariants, not only the one that failed. Do this before you write the Go
change. A fix that closes one path can leave a second path open, and the
checker finds it in seconds.

### 12. Record the result

- `check.sh`: one line for each module and group of invariants, with the
  expected result.
- `README.md`: the model in the table, and each finding with its effect, its
  test, and its proposed fix.
- Run `make quint`. Each line must show `pass`.

### 13. When the fix is merged

In the same pull request as the Go change:

1. Remove the `t.Skip` line from the test. The test must pass.
2. Set the flag of the fix to `true` in the `_current` module.
3. Change the line in `check.sh` from `violation` to `ok`.
4. Keep the code before the fix: a module with the flag `false`, for example
   `<name>_before`, and its `violation` line in `check.sh`.
5. In `README.md`, mark the finding as fixed and say how. Add the property
   to the properties that hold.

## Keep the models correct

- When you change a function that a model names, change the model in the
  same pull request and run `make quint`.
- CI does not run `make quint`. It takes about 4 minutes and needs Node.js
  and Java 21 or later. `make quint-docker` runs the same checks in Docker.
- A model that no longer follows the code is worse than no model. Delete a
  model that nobody keeps up to date.

## Notes on Quint

- Use Quint 0.35.0 through `npx`, as `check.sh` does. The first `verify`
  downloads the Apalache distribution, which contains TLC, to `~/.quint`.
- `quint typecheck <file>.qnt` is fast. Run it after each change.
- `--invariants a b c` checks a group of invariants in one run. If the group
  fails, run each invariant alone to find which one.
- `quint verify` writes a directory `_apalache-out`. Git ignores it.
- A map has no `has` operator. Use `m.keys().contains(k)`.
- A `nondet` line must be the first line of its block.
- `oneOf()` on an empty set has no value. Put the `nondet` in the action
  that uses it, behind the guard that makes the set non-empty.
- In a TLC trace, a variable has the name `<instance>_<module>_<variable>`,
  and the invariant has the name `q_inv`.
- On a network that blocks downloads from GitHub, `quint run` cannot get its
  default evaluator. Add `--backend=typescript`.

## Problems and solutions

| Problem | Solution |
| --- | --- |
| The check does not finish. | Make the sets smaller, decrease the fault and time limits, or remove an actor. Watch the number of distinct states that TLC prints. |
| Each invariant passes at once, with few states. | The model cannot make progress. Do step 7. |
| The counterexample uses a step that the code cannot do. | A guard is missing in the model. Read the code again and add it. |
| The Go test passes, but the model shows a violation. | The model and the code are different. Compare each step of the counterexample with the code. |
| The counterexample is long and hard to read. | TLC gives the shortest one. Decrease the bounds until the violation goes away, then use the smallest bounds that still show it. |

## Review checklist

- [ ] The top of the model names its sources and what it leaves out.
- [ ] Each `pure def` names the function that it follows.
- [ ] Each store call has the `Ambiguous` outcome, or a comment says why not.
- [ ] One invariant with an expected violation shows that the model can
      reach its good result.
- [ ] Each violation is a model error that was corrected, a recorded design
      decision, or a gap with a Go test.
- [ ] Each Go test was run without its skip and failed for the reason that
      the model gave.
- [ ] The `_fixed` module passes all invariants.
- [ ] `check.sh` and `README.md` are up to date, and `make quint` shows
      `pass` on each line.

## Give the task to a coding agent

This prompt gives an agent the full task:

```text
Follow specs/quint/WORKFLOW.md to model <protocol> (<the Go and SQL files>).
Write the model from specs/quint/template.qnt. Check it with TLC. For each
violation, decide if it is a model error, a design decision or a gap. For
each gap, write a Go test that fails, run it, and then commit it with a
"known gap" skip. Model each proposed fix. Update check.sh and README.md.
Do not change production code.
```

`README.md` lists candidates for the next models.
