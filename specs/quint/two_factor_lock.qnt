// -*- mode: Bluespec; -*-

// Model of the lock after wrong two-factor codes, for one account that has
// two-factor sign-in on.
//
// The rule: after MAX_ATTEMPTS wrong two-factor codes, the account is locked
// for LOCK clock steps. Requests that arrive at the same time, and requests
// that arrive when a lock ends, do not give more wrong guesses than
// MAX_ATTEMPTS for each lock period: no wrong guess is forgotten. A correct
// code after the lock ended gets through.
//
// Sources: internal/twofactor/verify.go (Verify, verifyTOTP), the two store
// adapters (controlPanelTOTPStore in
// internal/controlpanel/twofactor.go, accountTOTPStore in
// internal/players/twofactor.go) and their queries in
// internal/db/queries/control_panel_totp.sql and player_totp.sql. The two
// copies have the same statements, so one model is the two of them.
//
// Each store call is a transaction of its own, so each call is one step.
// AcceptStep and AcceptBackupCode use up the code, clear the count and make the
// session of a sign-in in one transaction. A fault there changes nothing, and
// Verify then gives back the attempt of the request. A
// request reads the row first and writes later. The steps of other requests
// can come between. Each caller of Verify does these steps: the sign-in
// challenge, disable, new backup codes, and the identity check before a
// change of the sign-in methods.
//
// Writers of attempts, locked_until and last_used_step of a confirmed row:
// the Reserve, Reset, ClearEnded, Release and LastUsedStep statements.
// They are in the model.
// Left out: the Upsert and Confirm statements write only a row that is not
// confirmed. The Delete statement (disable) and the delete of the account
// remove the row, and disable needs a correct code first.
//
// Not in the model: the code values (a request is wrong, correct, or correct
// and used before), backup codes (a correct backup code does the steps of a
// correct code, with AcceptBackupCode in place of AcceptStep), the
// limit of requests for each source address, and different clocks on two
// servers. Store faults are left out: a code is compared only after its
// attempt is reserved, and an error from a store call ends the request. The
// attempt then stays in the count, but releaseAfterFault gives it back when
// the fault comes from AcceptStep or AcceptBackupCode. That is the same write
// as releaseUsedCode, and the answer of a fault does not tell if a backup code
// is right. Also left out: a commit that works while its answer is lost. A request that stops between two statements is an open
// request that does no more steps.
module two_factor_lock {
  // twofactor.MaxAttempts: the wrong codes before the lock.
  const MAX_ATTEMPTS: int
  // twofactor.LockoutDuration, as clock steps.
  const LOCK: int
  // The clock stops here. 0: no lock can end.
  const MAX_TIME: int
  // The requests that can be open at the same time.
  const REQUESTS: int
  // The owner sends correct codes, in request 1 only.
  const OWNER: bool
  // A person sends a code that was correct and that the owner used before.
  const REPLAY: bool
  // The rule lets a correct code clear the count of wrong codes.
  const PASS_CLEARS: bool
  // At the end of a lock, s.ClearEndedLock clears the count only while the
  // ended lock is still stored. false: it clears it with no condition.
  const CLEAR_ONLY_ENDED_LOCK: bool
  // A code that was used before gives back only the attempt of its own
  // request (s.ReleaseAttempt). false: it clears the full count and the lock.
  const RELEASE_OWN_ATTEMPT: bool

  pure val SLOTS = 1.to(REQUESTS)
  // locked_until IS NULL, and "no code was used".
  pure val NONE = -1
  // The upper limit of the overrun counter.
  pure val CAP = MAX_ATTEMPTS * REQUESTS

  type Kind = Wrong | Right | Replay
  // An open request. pc: "idle", "reset" (the row was read with a lock that
  // has ended), "reserve" (the row was read with no lock, or the reset is
  // done), "step" (the attempt is reserved and the code is valid),
  // "replayReset" (AcceptStep found that the code was used). now0: the time
  // that the handler gave to Verify. ownLock: the end of the lock that the
  // reserved attempt of this request set, for a request with a valid code.
  // alone: no other request did a step while this one was open.
  type Req = { pc: str, kind: Kind, now0: int, sawEnded: bool, ownLock: int, alone: bool }

  pure val idle: Req = { pc: "idle", kind: Wrong, now0: 0, sawEnded: false, ownLock: NONE, alone: true }

  // The row of control_panel_user_totp or player_account_totp.
  var attempts: int
  var lockedUntil: int
  var lastStep: int
  var now: int
  var reqs: int -> Req
  // Ghost: the rule. A reset of the row does not change these values.
  // periodGuesses: the wrong codes that were checked since the last lock
  // ended. lockEnd: the end of the last lock that a request set. A request
  // with a valid code can take back only the lock that its own reserved
  // attempt set. overrun: the wrong codes that the rule does not permit: a
  // code that was checked while that lock ran, or after MAX_ATTEMPTS codes
  // with no lock.
  var periodGuesses: int
  var lockEnd: int
  var overrun: int
  // Ghost: a correct code did not get through, and no other request did a
  // step while its request was open.
  var ownerFailedAlone: bool
  // Ghost: a correct code got through after a lock ended.
  var passedAfterLock: bool
  // Ghost: the wrong codes that were checked since the last reset or clear of
  // the row.
  var wrongSince: int

  // A step of request i ends the "alone" state of each other open request.
  pure def disturb(rs: int -> Req, i: int): int -> Req =
    rs.keys().mapBy(j => if (j != i and rs.get(j).pc != "idle") { ...rs.get(j), alone: false } else rs.get(j))

  pure def more(over: int): int = if (over < CAP) over + 1 else CAP

  // The rule after one more wrong code is checked at time t.
  pure def ruleAdmit(count: int, end: int, over: int, t: int): { count: int, end: int, over: int } =
    if (end != NONE and t < end) {
      { count: count, end: end, over: more(over) }
    } else if (end != NONE) {
      { count: 1, end: NONE, over: over }
    } else if (count >= MAX_ATTEMPTS) {
      { count: count, end: NONE, over: more(over) }
    } else {
      { count: count + 1, end: NONE, over: over }
    }

  action init = all {
    attempts' = 0,
    lockedUntil' = NONE,
    lastStep' = NONE,
    now' = 0,
    reqs' = SLOTS.mapBy(_ => idle),
    periodGuesses' = 0,
    lockEnd' = NONE,
    overrun' = 0,
    ownerFailedAlone' = false,
    passedAfterLock' = false,
    wrongSince' = 0,
  }

  // Verify in internal/twofactor/verify.go, s.Credential
  // (GetControlPanelTOTP, GetPlayerAccountTOTP), with the time that the
  // handler read. A lock that has ended sends the request to resetEnded. A
  // lock that runs ends the request with ErrLocked and changes nothing, so it
  // is not a step. The owner sends a new code each time. A used code is valid
  // for one more clock step.
  action readRow(i: int, kind: Kind): bool = {
    val ended = lockedUntil != NONE and now >= lockedUntil
    all {
      reqs.get(i).pc == "idle",
      lockedUntil == NONE or ended,
      kind == Right implies (OWNER and i == 1 and lastStep < now),
      kind == Replay implies (REPLAY and lastStep != NONE and now - lastStep <= 1),
      reqs' = disturb(reqs, i).set(i, {
        pc: if (ended) "reset" else "reserve", kind: kind, now0: now, sawEnded: ended, ownLock: NONE,
        alone: SLOTS.forall(j => j == i or reqs.get(j).pc == "idle"),
      }),
      attempts' = attempts, lockedUntil' = lockedUntil, lastStep' = lastStep, now' = now,
      periodGuesses' = periodGuesses, lockEnd' = lockEnd, overrun' = overrun,
      ownerFailedAlone' = ownerFailedAlone, passedAfterLock' = passedAfterLock, wrongSince' = wrongSince,
    }
  }

  // Verify in internal/twofactor/verify.go, s.ClearEndedLock after a lock
  // that has ended (ClearEndedControlPanelTOTPLock,
  // ClearEndedPlayerAccountTOTPLock). The UPDATE has locked_until <= now in
  // its WHERE clause, with the time that the handler gave to Verify. A
  // request that read the same ended lock after another request cleared it
  // matches no row. With CLEAR_ONLY_ENDED_LOCK = false, the UPDATE has no
  // condition on the row that it finds.
  action resetEnded(i: int): bool = {
    val r = reqs.get(i)
    val clears = not(CLEAR_ONLY_ENDED_LOCK) or (lockedUntil != NONE and lockedUntil <= r.now0)
    all {
      r.pc == "reset",
      attempts' = if (clears) 0 else attempts,
      lockedUntil' = if (clears) NONE else lockedUntil,
      reqs' = disturb(reqs, i).set(i, { ...r, pc: "reserve" }),
      wrongSince' = if (clears) 0 else wrongSince,
      lastStep' = lastStep, now' = now,
      periodGuesses' = periodGuesses, lockEnd' = lockEnd, overrun' = overrun,
      ownerFailedAlone' = ownerFailedAlone, passedAfterLock' = passedAfterLock,
    }
  }

  // Verify in internal/twofactor/verify.go, s.ReserveAttempt
  // (ReserveControlPanelTOTPAttempt, ReservePlayerAccountTOTPAttempt, with
  // the lock time from reserveTOTPAttempt in internal/controlpanel/twofactor.go
  // and internal/players/twofactor.go): one UPDATE with attempts < max in its
  // WHERE clause. The lock time is the time of this call. 0 rows ends the
  // request with ErrLocked. A wrong code is compared in the process, so its
  // request ends in this step with ErrBadCode.
  action reserve(i: int): bool = {
    val r = reqs.get(i)
    val granted = attempts < MAX_ATTEMPTS
    val locks = granted and attempts + 1 >= MAX_ATTEMPTS
    val checked = granted and r.kind == Wrong
    val rule = ruleAdmit(periodGuesses, lockEnd, overrun, now)
    val endNow = if (checked) rule.end else lockEnd
    all {
      r.pc == "reserve",
      attempts' = if (granted) attempts + 1 else attempts,
      lockedUntil' = if (locks) now + LOCK else lockedUntil,
      reqs' = disturb(reqs, i).set(i,
        if (granted and r.kind != Wrong) { ...r, pc: "step", ownLock: if (locks) now + LOCK else NONE } else idle),
      periodGuesses' = if (checked) rule.count else periodGuesses,
      lockEnd' = if (locks) now + LOCK else endNow,
      overrun' = if (checked) rule.over else overrun,
      ownerFailedAlone' = (ownerFailedAlone or (not(granted) and r.kind == Right and r.alone)),
      wrongSince' = if (checked) wrongSince + 1 else wrongSince,
      lastStep' = lastStep, now' = now, passedAfterLock' = passedAfterLock,
    }
  }

  // verifyTOTP in internal/twofactor/verify.go: ValidateCode passes, then
  // s.AcceptStep, in one transaction: UPDATE ... WHERE last_used_step < step
  // (SetControlPanelTOTPLastUsedStep, SetPlayerAccountTOTPLastUsedStep), then
  // the clear of the full count and the lock (ResetControlPanelTOTPAttempts,
  // ResetPlayerAccountTOTPAttempts). 0 rows of the first UPDATE: the code was
  // used before, and nothing changes.
  action acceptStep(i: int): bool = {
    val r = reqs.get(i)
    val fresh = r.kind == Right and lastStep < r.now0
    val cleared = fresh and PASS_CLEARS
    val ownLockRuns = r.ownLock != NONE and lockEnd == r.ownLock
    all {
      r.pc == "step",
      lastStep' = if (fresh) r.now0 else lastStep,
      attempts' = if (fresh) 0 else attempts,
      lockedUntil' = if (fresh) NONE else lockedUntil,
      reqs' = disturb(reqs, i).set(i, if (fresh) idle else { ...r, pc: "replayReset" }),
      periodGuesses' = if (cleared) 0 else periodGuesses,
      lockEnd' = if (cleared or (fresh and ownLockRuns)) NONE else lockEnd,
      passedAfterLock' = (passedAfterLock or (fresh and r.sawEnded)),
      wrongSince' = if (fresh) 0 else wrongSince,
      overrun' = overrun, ownerFailedAlone' = ownerFailedAlone, now' = now,
    }
  }

  // verifyTOTP in internal/twofactor/verify.go. After a code that was used
  // before, s.ReleaseAttempt (ReleaseControlPanelTOTPAttempt,
  // ReleasePlayerAccountTOTPAttempt) sets attempts to attempts - 1 and not
  // below 0, and clears the lock only when the count is at MAX_ATTEMPTS. With
  // RELEASE_OWN_ATTEMPT = false, the used code clears the full count and the
  // lock.
  action releaseUsedCode(i: int): bool = {
    val r = reqs.get(i)
    val ownLockRuns = r.ownLock != NONE and lockEnd == r.ownLock
    all {
      r.pc == "replayReset",
      attempts' = if (RELEASE_OWN_ATTEMPT and attempts > 0) attempts - 1 else 0,
      lockedUntil' = if (RELEASE_OWN_ATTEMPT and attempts != MAX_ATTEMPTS) lockedUntil else NONE,
      reqs' = disturb(reqs, i).set(i, idle),
      lockEnd' = if (ownLockRuns) NONE else lockEnd,
      ownerFailedAlone' = (ownerFailedAlone or (r.kind == Right and r.alone)),
      wrongSince' = if (RELEASE_OWN_ATTEMPT) wrongSince else 0,
      periodGuesses' = periodGuesses, overrun' = overrun, passedAfterLock' = passedAfterLock,
      lastStep' = lastStep, now' = now,
    }
  }

  // The clock: h.now() of the handlers in internal/controlpanel and
  // internal/players.
  action tick: bool = all {
    now < MAX_TIME,
    now' = now + 1,
    attempts' = attempts, lockedUntil' = lockedUntil, lastStep' = lastStep, reqs' = reqs,
    periodGuesses' = periodGuesses, lockEnd' = lockEnd, overrun' = overrun,
    ownerFailedAlone' = ownerFailedAlone, passedAfterLock' = passedAfterLock, wrongSince' = wrongSince,
  }

  action step = any {
    tick,
    {
      nondet i = SLOTS.oneOf()
      nondet kind = Set(Wrong, Right, Replay).oneOf()
      readRow(i, kind)
    },
    {
      nondet i = SLOTS.oneOf()
      any { resetEnded(i), reserve(i), acceptStep(i), releaseUsedCode(i) }
    },
  }

  // --- Properties ---

  // Each lock period gives MAX_ATTEMPTS wrong codes and no more: no wrong
  // code is checked while a lock runs, and no more than MAX_ATTEMPTS wrong
  // codes are checked with no lock.
  val lockPeriodKeepsBudget = overrun == 0

  // The worst case with REQUESTS open requests is MAX_ATTEMPTS * REQUESTS
  // wrong codes in one lock period. For REPLAY = false and OWNER = false,
  // and a clock that lets one lock end.
  val worstCaseAtMost = overrun <= MAX_ATTEMPTS * (REQUESTS - 1)

  // Requests at the same time do not count past the cap, and a row at the
  // cap has a lock.
  val capHasLock = attempts <= MAX_ATTEMPTS and (attempts == MAX_ATTEMPTS implies lockedUntil != NONE)

  // A correct code gets through when no lock runs and no other request does
  // a step while its request is open.
  val ownerAloneGetsThrough = not(ownerFailedAlone)

  // A used code gives back only the attempt of its own request: the count is
  // never below the wrong codes that were checked since the last reset or
  // clear of the row.
  val releaseKeepsWrongCodes = attempts >= wrongSince

  // Not a property. A violation shows that the worst case occurs.
  val worstCaseNotReached = overrun < MAX_ATTEMPTS * (REQUESTS - 1)

  // Not a property. A violation shows that the model can lock the account.
  val neverLocks = lockedUntil == NONE

  // Not a property. A violation shows that a correct code can get through
  // after a lock ended.
  val ownerNeverPassesAfterLock = not(passedAfterLock)
}

// The Go code as it is: two open requests, and the owner.
module two_factor_lock_current {
  import two_factor_lock(
    MAX_ATTEMPTS = 5, LOCK = 2, MAX_TIME = 3, REQUESTS = 2, OWNER = true, REPLAY = false, PASS_CLEARS = true,
    CLEAR_ONLY_ENDED_LOCK = true, RELEASE_OWN_ATTEMPT = true
  ).*
}

// The Go code as it is, with a clock that does not move: no lock can end.
module two_factor_lock_no_lapse {
  import two_factor_lock(
    MAX_ATTEMPTS = 5, LOCK = 2, MAX_TIME = 0, REQUESTS = 3, OWNER = true, REPLAY = false, PASS_CLEARS = true,
    CLEAR_ONLY_ENDED_LOCK = true, RELEASE_OWN_ATTEMPT = true
  ).*
}

// The Go code as it is, with three open requests and wrong codes only.
module two_factor_lock_three_requests {
  import two_factor_lock(
    MAX_ATTEMPTS = 5, LOCK = 2, MAX_TIME = 3, REQUESTS = 3, OWNER = false, REPLAY = false, PASS_CLEARS = true,
    CLEAR_ONLY_ENDED_LOCK = true, RELEASE_OWN_ATTEMPT = true
  ).*
}

// The Go code as it is, with one request at a time, and a person who has a
// code that the owner used.
module two_factor_lock_replay {
  import two_factor_lock(
    MAX_ATTEMPTS = 5, LOCK = 2, MAX_TIME = 3, REQUESTS = 1, OWNER = true, REPLAY = true, PASS_CLEARS = true,
    CLEAR_ONLY_ENDED_LOCK = true, RELEASE_OWN_ATTEMPT = true
  ).*
}

// The Go code as it is, with two open requests, the owner, and a person who
// has a code that the owner used. Check releaseKeepsWrongCodes here, not
// lockPeriodKeepsBudget: the rule keeps a lock that the attempt of a used
// code made early and that s.ReleaseAttempt removed, so TLC reports the fifth
// wrong code as one too many.
module two_factor_lock_replay_two {
  import two_factor_lock(
    MAX_ATTEMPTS = 5, LOCK = 2, MAX_TIME = 3, REQUESTS = 2, OWNER = true, REPLAY = true, PASS_CLEARS = true,
    CLEAR_ONLY_ENDED_LOCK = true, RELEASE_OWN_ATTEMPT = true
  ).*
}

// The Go code as it is, with one request at a time, and the rule in its
// strict form: a correct code of the owner does not clear the wrong codes of
// another person.
module two_factor_lock_strict {
  import two_factor_lock(
    MAX_ATTEMPTS = 5, LOCK = 2, MAX_TIME = 3, REQUESTS = 1, OWNER = true, REPLAY = false, PASS_CLEARS = false,
    CLEAR_ONLY_ENDED_LOCK = true, RELEASE_OWN_ATTEMPT = true
  ).*
}

// The code before the two fixes: two open requests, and the owner.
module two_factor_lock_before {
  import two_factor_lock(
    MAX_ATTEMPTS = 5, LOCK = 2, MAX_TIME = 3, REQUESTS = 2, OWNER = true, REPLAY = false, PASS_CLEARS = true,
    CLEAR_ONLY_ENDED_LOCK = false, RELEASE_OWN_ATTEMPT = false
  ).*
}

// The code before the two fixes, with two and three open requests and wrong
// codes only, for the number of the worst case.
module two_factor_lock_two_requests_before {
  import two_factor_lock(
    MAX_ATTEMPTS = 5, LOCK = 2, MAX_TIME = 3, REQUESTS = 2, OWNER = false, REPLAY = false, PASS_CLEARS = true,
    CLEAR_ONLY_ENDED_LOCK = false, RELEASE_OWN_ATTEMPT = false
  ).*
}

module two_factor_lock_three_requests_before {
  import two_factor_lock(
    MAX_ATTEMPTS = 5, LOCK = 2, MAX_TIME = 3, REQUESTS = 3, OWNER = false, REPLAY = false, PASS_CLEARS = true,
    CLEAR_ONLY_ENDED_LOCK = false, RELEASE_OWN_ATTEMPT = false
  ).*
}

// The code before the fix of the used code, with one request at a time.
module two_factor_lock_replay_before {
  import two_factor_lock(
    MAX_ATTEMPTS = 5, LOCK = 2, MAX_TIME = 3, REQUESTS = 1, OWNER = true, REPLAY = true, PASS_CLEARS = true,
    CLEAR_ONLY_ENDED_LOCK = true, RELEASE_OWN_ATTEMPT = false
  ).*
}
