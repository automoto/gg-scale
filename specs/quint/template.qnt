// -*- mode: Bluespec; -*-

// Template for a new model. Copy this file, rename the three modules, and
// replace the example. WORKFLOW.md gives the steps.
//
// The example: two workers take slots from a store that has a limit. Each
// worker keeps a local count of its slots. Sources: none, the example has no
// Go code. In a real model, name the Go and SQL files here.
//
// Not in the model: time, crashes, more than one fault.
module template {
  // One flag for each proposed fix. false is the code as it is.
  // true: a call sends the total that the worker wants. false: a call adds
  // or removes one slot.
  const CALLS_SEND_TOTAL: bool

  // Keep the sets and the bounds small. The state space grows very fast.
  pure val WORKERS = Set("a", "b")
  pure val LIMIT = 3
  pure val MAX_FAULTS = 1

  // The result of one store call, as the caller sees it.
  // Ambiguous: the store committed, but the caller got an error.
  type Outcome = Ok | Fail | Ambiguous

  pure def total(rows: str -> int): int = rows.keys().fold(0, (sum, w) => sum + rows.get(w))

  // One pure function for each function of the real code, with its name in
  // the comment. Here: the store side of Reserve.
  pure def reserveEffect(rows: str -> int, w: str, localHeld: int): { rows: str -> int, granted: bool } = {
    pure val want = if (CALLS_SEND_TOTAL) localHeld + 1 else rows.get(w) + 1
    pure val granted = total(rows) - rows.get(w) + want <= LIMIT
    { rows: if (granted) rows.set(w, want) else rows, granted: granted }
  }

  // The store side of Release.
  pure def releaseEffect(rows: str -> int, w: str, localHeld: int): str -> int = {
    pure val want = if (CALLS_SEND_TOTAL) localHeld - 1 else rows.get(w) - 1
    rows.set(w, if (want < 0) 0 else want)
  }

  // The state of the store.
  var rows: str -> int
  // The state of each process.
  var held: str -> int
  // History variables. They are not in the real code. A property reads them.
  var lastOk: str -> bool
  var faults: int

  action init = all {
    rows' = WORKERS.mapBy(_ => 0),
    held' = WORKERS.mapBy(_ => 0),
    lastOk' = WORKERS.mapBy(_ => true),
    faults' = 0,
  }

  // The parts of a step that are the same for each store call.
  action call(w: str, outcome: Outcome): bool = all {
    outcome == Ok or faults < MAX_FAULTS,
    lastOk' = lastOk.set(w, outcome == Ok),
    faults' = if (outcome == Ok) faults else faults + 1,
  }

  // Reserve: the worker counts the slot only when the call returns Ok.
  action reserve(w: str, outcome: Outcome): bool = {
    val result = reserveEffect(rows, w, held.get(w))
    all {
      call(w, outcome),
      rows' = if (outcome == Fail) rows else result.rows,
      held' = if (outcome == Ok and result.granted) held.setBy(w, n => n + 1) else held,
    }
  }

  // Release: the worker frees the slot also when the call returns an error.
  action release(w: str, outcome: Outcome): bool = all {
    held.get(w) > 0,
    call(w, outcome),
    rows' = if (outcome == Fail) rows else releaseEffect(rows, w, held.get(w)),
    held' = held.setBy(w, n => n - 1),
  }

  action step = {
    nondet w = WORKERS.oneOf()
    nondet outcome = Set(Ok, Fail, Ambiguous).oneOf()
    any {
      reserve(w, outcome),
      release(w, outcome),
    }
  }

  // Properties. Each one is a condition that must hold in every state.

  // The store never gives out more than the limit.
  val storeUnderLimit = total(rows) <= LIMIT

  // After a call that returned Ok, the store and the worker agree.
  val storeMatchesWorkerAfterGoodCall = WORKERS.forall(w =>
    lastOk.get(w) implies rows.get(w) == held.get(w))

  // Not a property. A violation shows that the model can reach the limit.
  val neverFull = total(held) < LIMIT
}

// The code as it is.
module template_current {
  import template(CALLS_SEND_TOTAL = false).*
}

// The code with the proposed change.
module template_fixed {
  import template(CALLS_SEND_TOTAL = true).*
}
