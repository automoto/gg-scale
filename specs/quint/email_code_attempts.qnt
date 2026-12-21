// -*- mode: Bluespec; -*-

// Model of the attempt counters of an email code, for one target: one
// control panel user, one player account, one pending address of a game, or
// one player who resets a password. The code has four copies of the
// counters. The base module has the weakest shape: each statement of a
// request is its own transaction (the control panel copy before the row
// lock of the first read). A constant gives each difference of the other
// shapes.
// Sources: internal/controlpanel/verify.go and
// internal/db/queries/control_panel_users.sql (control panel);
// internal/players/account.go and internal/db/queries/player_accounts.sql
// (player account); internal/httpapi/auth.go (checkCodeChallenge, authVerify)
// and internal/db/queries/email_challenges.sql (game API);
// internal/httpapi/auth_password_reset.go and internal/db/queries/auth.sql
// (password reset); internal/verifycode/verifycode.go (the limits).
//
// The rule: the number of wrong guesses for one email code is bounded by a
// fixed number, also when the guesses arrive at the same time and when a lock
// ends. No wrong guess is forgotten. After the bound, the code is dead or the
// target is locked. A person who types the correct code inside the bound
// gets through.
//
// Transactions run at READ COMMITTED. A plain read takes no lock. The first
// write of a transaction locks the row until the commit, so the statements
// after it are one step for all other requests. In the weakest shape each
// statement is its own transaction, so each statement is one step.
// The compare of the typed code with the stored hash is Go code. It uses the
// code of the first read of the request.
//
// Writers of the counters: the statements of a verify request (clear,
// reserve, lock, accept) and the write of a new code. Not in the model:
// - RestoreControlPanelUserVerificationCode and
//   RestorePlayerAccountVerificationCode (after a mail failure). They write
//   the attempts of their first read back, so they can forget guesses for the
//   code that they put back. The lifetime count keeps these guesses.
// - MintEmailChallenge (sign-up, link and email change in the game API). Its
//   condition is stricter than the condition of ResendEmailChallenge: the
//   code is expired and no lock is in force.
// - ClaimVerifiedPlayerAccount. It ends the target and gives no guess.
// - DeleteUndeliveredPlayerAccount. It removes a new player account when the
//   first mail failed. A new sign-up then makes a row with new counters.
// - What follows a correct code. A password reset then starts a new budget
//   for the player, on purpose (comment of CompletePlayerPasswordReset).
// - A database error. It rolls back the transaction of the request.
// - The 15 minutes that a code lives. An expired code only ends guesses.
// - The length of the code. A guess is correct or wrong.
module email_code_attempts {
  // false: each statement of a verify request is its own transaction
  // (control panel before the row lock). true: one transaction.
  const VERIFY_IN_ONE_TRANSACTION: bool
  // true: the first read of a request locks the row, so the request is one
  // step (... FOR NO KEY UPDATE in GetControlPanelUserVerificationState,
  // GetPlayerAccountVerificationState and GetPlayerPasswordResetState).
  const READ_LOCKS_ROW: bool
  // true: the clear has "locked_until <= now" in its WHERE
  // (ClearEmailChallengeLock). false: it has no condition.
  const CLEAR_HAS_GUARD: bool
  // true: the write that accepts the code has the compared code hash in its
  // WHERE (DeleteEmailChallenge, CompletePlayerPasswordReset).
  const ACCEPT_HAS_CODE: bool
  // true: the write of a new code has the cooldown and the lock in its WHERE
  // (ResendEmailChallenge). false: the request reads, checks in Go, and then
  // writes with no condition.
  const NEW_CODE_HAS_GUARD: bool
  // The verify requests and the new-code requests in flight at one time.
  const VERIFIERS: int
  const RESENDERS: int
  // false: a request starts only when no other request is open.
  const OVERLAP: bool
  // verifycode.MaxLifetimeAttempts (20 in the code).
  const MAX_LIFETIME: int
  // The codes that the model can make. The first code is there at the start.
  const MAX_CODES: int
  // The locks that can end (verifycode.LockoutDuration, 24 hours).
  const LOCK_ENDS: int

  // verifycode.MaxAttempts (5 in the code).
  pure val MAX_ATTEMPTS = 2

  // code: the number of the current code, 0 after a correct code. lock: the
  // number of the lock in locked_until, 0 for NULL. mayResend: the cooldown
  // (verifycode.ResendCooldown) since last_sent_at is over.
  type Row = { code: int, attempts: int, lifetime: int, lock: int, verified: bool, mayResend: bool }
  // An open verify request. code and lock are from its first read. right: the
  // typed code is the code of that read. inBound: at the read, the code had
  // an attempt left and the lifetime count had one left.
  // pc: "idle"; "clear", "reserve", "lock", "accept" (the next statement);
  // "rest" (the statements after the read are one transaction).
  type Verify = { pc: str, code: int, lock: int, right: bool, inBound: bool }
  // What the statements after the read did, in one transaction.
  type Rest = { row: Row, compared: bool, stale: bool, erased: bool, refused: bool }

  pure val idle: Verify = { pc: "idle", code: 0, lock: 0, right: false, inBound: false }

  val VERIFY_SLOTS = 1.to(VERIFIERS)
  val RESEND_SLOTS = 1.to(RESENDERS)

  var row: Row
  // The locks with a number up to this one have ended.
  var ended: int
  var nextCode: int
  var verifies: int -> Verify
  // "idle", or "set": the request did its read and its checks.
  var resends: int -> str
  // History variables. They are not in the real code. A property reads them.
  // For each code: the compares that could accept it, while the target is
  // not verified.
  var compares: int -> int
  // The compares since the last lock ended.
  var periodCompares: int
  // A code was accepted after a new code replaced it.
  var staleAccept: bool
  // A clear removed a lock that had not ended.
  var activeLockErased: bool
  // A new code was written inside the cooldown.
  var earlyNewCode: bool
  // A correct code inside the bound was refused.
  var rightRefused: bool

  pure def lockActive(r: Row, e: int): bool = r.lock > e

  // ClearControlPanelUserVerificationLock, ClearPlayerAccountVerificationLock,
  // ClearPlayerPasswordResetLock (no condition), ClearEmailChallengeLock.
  pure def clearEffect(r: Row, e: int): Row =
    if (CLEAR_HAS_GUARD and not(r.lock != 0 and r.lock <= e)) r
    else { ...r, lifetime: 0, lock: 0 }

  // ReserveControlPanelVerifyAttempt and its three twins: the check
  // "attempts < max" and the two increments are one statement.
  pure def reserveEffect(r: Row): { row: Row, reserved: bool } =
    if (r.attempts < MAX_ATTEMPTS)
      { row: { ...r, attempts: r.attempts + 1, lifetime: r.lifetime + 1 }, reserved: true }
    else { row: r, reserved: false }

  // MarkControlPanelUserVerified, MarkPlayerAccountVerified (no condition),
  // DeleteEmailChallenge, CompletePlayerPasswordReset (code hash in WHERE).
  pure def acceptAllowed(r: Row, q: Verify): bool = not(ACCEPT_HAS_CODE) or r.code == q.code
  pure def acceptEffect(r: Row): Row = { ...r, verified: true, code: 0, attempts: 0 }

  // confirmAccountCode, authVerify with checkCodeChallenge, resetConfirm: the
  // statements after the read, in one transaction. A reserve that finds no
  // attempt ends the transaction with a rollback.
  pure def rest(r: Row, e: int, q: Verify): Rest = {
    pure val cleared = if (q.lock != 0) clearEffect(r, e) else r
    pure val res = reserveEffect(cleared)
    pure val erased = q.lock != 0 and cleared != r and lockActive(r, e)
    if (not(res.reserved))
      { row: r, compared: false, stale: false, erased: false, refused: true }
    else if (res.row.lifetime >= MAX_LIFETIME)
      { row: { ...res.row, lock: e + 1 }, compared: false, stale: false, erased: erased, refused: true }
    else if (q.right and acceptAllowed(r, q))
      { row: acceptEffect(res.row), compared: true, stale: r.code != q.code, erased: erased, refused: false }
    else
      { row: res.row, compared: acceptAllowed(r, q), stale: false, erased: erased, refused: q.right }
  }

  def canStart: bool = OVERLAP or (
    VERIFY_SLOTS.forall(v => verifies.get(v).pc == "idle") and RESEND_SLOTS.forall(s => resends.get(s) == "idle"))

  // The first read of a verify request, with the checks in Go on its result:
  // not verified, and no lock that is still in force.
  def canRead(v: int): bool = and {
    verifies.get(v).pc == "idle", canStart,
    not(row.verified), row.code != 0, not(lockActive(row, ended)),
  }
  def snapshot(right: bool): Verify = {
    pc: if (VERIFY_IN_ONE_TRANSACTION) "rest" else if (row.lock != 0) "clear" else "reserve",
    code: row.code, lock: row.lock, right: right,
    inBound: not(OVERLAP) and row.attempts < MAX_ATTEMPTS
      and (row.lock != 0 or row.lifetime + 1 < MAX_LIFETIME),
  }

  action init = all {
    row' = { code: 1, attempts: 0, lifetime: 0, lock: 0, verified: false, mayResend: false },
    ended' = 0,
    nextCode' = 2,
    verifies' = VERIFY_SLOTS.mapBy(_ => idle),
    resends' = RESEND_SLOTS.mapBy(_ => "idle"),
    compares' = 1.to(MAX_CODES).mapBy(_ => 0),
    periodCompares' = 0,
    staleAccept' = false,
    activeLockErased' = false,
    earlyNewCode' = false,
    rightRefused' = false,
  }

  // authVerify: GetEmailChallenge. A plain read. The control panel copy and
  // the player account copy had a plain read before the row lock.
  action verifyRead(v: int, right: bool): bool = all {
    not(READ_LOCKS_ROW),
    canRead(v),
    verifies' = verifies.set(v, snapshot(right)),
    row' = row, ended' = ended, nextCode' = nextCode, resends' = resends,
    compares' = compares, periodCompares' = periodCompares, staleAccept' = staleAccept,
    activeLockErased' = activeLockErased, earlyNewCode' = earlyNewCode, rightRefused' = rightRefused,
  }

  // The effect of rest() on the state. q is the request, with its read.
  action applyRest(v: int, q: Verify): bool = {
    val r = rest(row, ended, q)
    val counted = r.compared and not(row.verified)
    all {
      row' = r.row,
      verifies' = verifies.set(v, idle),
      compares' = if (counted) compares.set(q.code, compares.get(q.code) + 1) else compares,
      periodCompares' = if (counted) periodCompares + 1 else periodCompares,
      staleAccept' = (staleAccept or r.stale),
      activeLockErased' = (activeLockErased or r.erased),
      rightRefused' = (rightRefused or (r.refused and q.right and q.inBound)),
      ended' = ended, nextCode' = nextCode, resends' = resends, earlyNewCode' = earlyNewCode,
    }
  }

  // authVerify (and confirmAccountCode before the row lock): the
  // transaction after its read.
  action verifyRest(v: int): bool = all {
    verifies.get(v).pc == "rest",
    applyRest(v, verifies.get(v)),
  }

  // confirmVerification, confirmAccountCode, resetConfirm: the read locks
  // the row, so the request is one step.
  action verifyLocked(v: int, right: bool): bool = all {
    READ_LOCKS_ROW,
    canRead(v),
    applyRest(v, snapshot(right)),
  }

  // confirmVerification before the row lock:
  // ClearControlPanelUserVerificationLock. It runs when the read saw a lock
  // that had ended.
  action verifyClear(v: int): bool = {
    val q = verifies.get(v)
    all {
      q.pc == "clear",
      row' = clearEffect(row, ended),
      activeLockErased' = (activeLockErased or (clearEffect(row, ended) != row and lockActive(row, ended))),
      verifies' = verifies.set(v, { ...q, pc: "reserve" }),
      ended' = ended, nextCode' = nextCode, resends' = resends, compares' = compares,
      periodCompares' = periodCompares, staleAccept' = staleAccept,
      earlyNewCode' = earlyNewCode, rightRefused' = rightRefused,
    }
  }

  // confirmVerification before the row lock:
  // ReserveControlPanelVerifyAttempt, then the checks in Go: the lifetime
  // limit, and the compare with the code of the read.
  action verifyReserve(v: int): bool = {
    val q = verifies.get(v)
    val res = reserveEffect(row)
    val locks = res.reserved and res.row.lifetime >= MAX_LIFETIME
    val compared = res.reserved and not(locks)
    val counted = compared and acceptAllowed(row, q) and not(row.verified)
    all {
      q.pc == "reserve",
      row' = res.row,
      verifies' = verifies.set(v,
        if (locks) { ...q, pc: "lock" } else if (compared and q.right) { ...q, pc: "accept" } else idle),
      compares' = if (counted) compares.set(q.code, compares.get(q.code) + 1) else compares,
      periodCompares' = if (counted) periodCompares + 1 else periodCompares,
      rightRefused' = (rightRefused or (not(compared) and q.right and q.inBound)),
      ended' = ended, nextCode' = nextCode, resends' = resends, staleAccept' = staleAccept,
      activeLockErased' = activeLockErased, earlyNewCode' = earlyNewCode,
    }
  }

  // confirmVerification before the row lock:
  // LockControlPanelUserVerification.
  action verifyLock(v: int): bool = all {
    verifies.get(v).pc == "lock",
    row' = { ...row, lock: ended + 1 },
    verifies' = verifies.set(v, idle),
    ended' = ended, nextCode' = nextCode, resends' = resends, compares' = compares,
    periodCompares' = periodCompares, staleAccept' = staleAccept,
    activeLockErased' = activeLockErased, earlyNewCode' = earlyNewCode, rightRefused' = rightRefused,
  }

  // confirmVerification before the row lock: MarkControlPanelUserVerified.
  action verifyAccept(v: int): bool = {
    val q = verifies.get(v)
    val allowed = acceptAllowed(row, q)
    all {
      q.pc == "accept",
      row' = if (allowed) acceptEffect(row) else row,
      staleAccept' = (staleAccept or (allowed and row.code != q.code)),
      rightRefused' = (rightRefused or (not(allowed) and q.inBound)),
      verifies' = verifies.set(v, idle),
      ended' = ended, nextCode' = nextCode, resends' = resends, compares' = compares,
      periodCompares' = periodCompares, activeLockErased' = activeLockErased, earlyNewCode' = earlyNewCode,
    }
  }

  def mayWriteNewCode: bool = row.mayResend and not(lockActive(row, ended))
  def openResends: int = RESEND_SLOTS.filter(s => resends.get(s) == "set").size()

  // startVerification, startAccountVerification before the row lock: the
  // read and the checks in Go (no lock in force, the cooldown is over).
  action resendRead(s: int): bool = all {
    not(NEW_CODE_HAS_GUARD), not(READ_LOCKS_ROW),
    resends.get(s) == "idle", canStart,
    not(row.verified), nextCode + openResends <= MAX_CODES,
    mayWriteNewCode,
    resends' = resends.set(s, "set"),
    row' = row, ended' = ended, nextCode' = nextCode, verifies' = verifies,
    compares' = compares, periodCompares' = periodCompares, staleAccept' = staleAccept,
    activeLockErased' = activeLockErased, earlyNewCode' = earlyNewCode, rightRefused' = rightRefused,
  }

  // startVerification, startAccountVerification before the row lock:
  // SetControlPanelUserVerificationCode, SetPlayerAccountVerificationCode.
  action resendSet(s: int): bool = all {
    resends.get(s) == "set",
    row' = { ...row, code: nextCode, attempts: 0, mayResend: false },
    nextCode' = nextCode + 1,
    earlyNewCode' = (earlyNewCode or not(row.mayResend)),
    resends' = resends.set(s, "idle"),
    ended' = ended, verifies' = verifies, compares' = compares,
    periodCompares' = periodCompares, staleAccept' = staleAccept,
    activeLockErased' = activeLockErased, rightRefused' = rightRefused,
  }

  // resendVerify: ResendEmailChallenge (one statement with its conditions).
  // startVerification, startAccountVerification, resetRequest: the read
  // locks the row, then the write of the code, in one transaction.
  action resendGuarded(s: int): bool = all {
    NEW_CODE_HAS_GUARD or READ_LOCKS_ROW,
    resends.get(s) == "idle", canStart,
    not(row.verified), nextCode <= MAX_CODES,
    mayWriteNewCode,
    row' = { ...row, code: nextCode, attempts: 0, mayResend: false },
    nextCode' = nextCode + 1,
    resends' = resends, ended' = ended, verifies' = verifies, compares' = compares,
    periodCompares' = periodCompares, staleAccept' = staleAccept,
    activeLockErased' = activeLockErased, earlyNewCode' = earlyNewCode, rightRefused' = rightRefused,
  }

  // The time of the lock passes (verifycode.LockoutDuration).
  action lockEnds = all {
    lockActive(row, ended), ended < LOCK_ENDS,
    ended' = row.lock,
    periodCompares' = 0,
    row' = row, nextCode' = nextCode, verifies' = verifies, resends' = resends,
    compares' = compares, staleAccept' = staleAccept, activeLockErased' = activeLockErased,
    earlyNewCode' = earlyNewCode, rightRefused' = rightRefused,
  }

  // The cooldown since the last code passes (verifycode.ResendCooldown).
  action cooldownEnds = all {
    not(row.mayResend), not(row.verified),
    row' = { ...row, mayResend: true },
    ended' = ended, nextCode' = nextCode, verifies' = verifies, resends' = resends,
    compares' = compares, periodCompares' = periodCompares, staleAccept' = staleAccept,
    activeLockErased' = activeLockErased, earlyNewCode' = earlyNewCode, rightRefused' = rightRefused,
  }

  action step = any {
    {
      nondet v = VERIFY_SLOTS.oneOf()
      nondet right = Set(true, false).oneOf()
      any {
        verifyRead(v, right), verifyLocked(v, right), verifyRest(v),
        verifyClear(v), verifyReserve(v), verifyLock(v), verifyAccept(v),
      }
    },
    {
      nondet s = RESEND_SLOTS.oneOf()
      any { resendRead(s), resendSet(s), resendGuarded(s) }
    },
    lockEnds,
    cooldownEnds,
  }

  // --- Properties ---

  // One code gets at most MaxAttempts guesses.
  val comparesPerCodeBounded = 1.to(MAX_CODES).forall(c => compares.get(c) <= MAX_ATTEMPTS)

  // No wrong guess is forgotten: the lifetime count is not below the number
  // of guesses since the last lock ended.
  val noCompareForgotten = row.lifetime >= periodCompares

  // Between two locks, the target gets less than MaxLifetimeAttempts guesses.
  val comparesPerPeriodBounded = periodCompares < MAX_LIFETIME

  // A code that a new code replaced is dead.
  val replacedCodeIsDead = not(staleAccept)

  // Only time ends a lock.
  val activeLockStays = not(activeLockErased)

  // A new code waits for the cooldown.
  val newCodeWaitsForCooldown = not(earlyNewCode)

  // A person who types the correct code inside the bound gets through. The
  // model checks this for one request at a time.
  val rightCodeGetsThrough = not(rightRefused)

  // What the code gives for one code. While it is the current code, it gets
  // MaxAttempts guesses. Each new code after it gives MaxAttempts attempts
  // more, and a verify request that read the old code can use one of them
  // for a guess at the old code.
  val comparesPerCodeInFlightBound = 1.to(MAX_CODES).forall(c => and {
    compares.get(c) <= MAX_ATTEMPTS + VERIFIERS,
    c >= nextCode or compares.get(c) <= MAX_ATTEMPTS * (nextCode - c),
  })

  // Not a property. A violation shows that the guesses reach that bound.
  val codeInFlightBoundNotReached =
    1.to(MAX_CODES).forall(c => compares.get(c) < MAX_ATTEMPTS + VERIFIERS)

  // Not a property. A violation shows that one code can get each guess that
  // the lifetime limit permits.
  val oneCodeBelowLifetime =
    1.to(MAX_CODES).forall(c => compares.get(c) < MAX_LIFETIME - 1)

  // What the code gives between two locks: each verify request that is open
  // when a lock ends can start the lifetime count again.
  val comparesPerPeriodInFlightBound = periodCompares <= VERIFIERS * (MAX_LIFETIME - 1)

  // Not a property. A violation shows that the guesses reach that bound.
  val periodInFlightBoundNotReached = periodCompares < VERIFIERS * (MAX_LIFETIME - 1)

  // Not a property. A violation shows that the guesses reach the limit of
  // one code.
  val codeBoundNotReached = 1.to(MAX_CODES).forall(c => compares.get(c) < MAX_ATTEMPTS)

  // Not a property. A violation shows a lock, its end, and then guesses up to
  // the limit of the new period.
  val periodLimitNotReachedAfterLockEnd = not(ended > 0 and periodCompares >= MAX_LIFETIME - 1)

  // Not a property. A violation shows that a correct code gets through.
  val noCodeAccepted = not(row.verified)

  // Not a property. A violation shows that a correct code gets through after
  // a lock ended.
  val noCodeAcceptedAfterLockEnd = not(ended > 0 and row.verified)

  // Not a property. A violation shows that the lifetime limit sets a lock.
  val neverLocked = row.lock == 0
}

// The control panel copy and the player account copy as they are: each
// request is one transaction, and its first read locks the row. So each
// request is one step, and requests in flight are the same as requests one
// after the other. The two copies have the shape of the password reset copy.
module email_code_attempts_current {
  import email_code_attempts(
    VERIFY_IN_ONE_TRANSACTION = true, READ_LOCKS_ROW = true, CLEAR_HAS_GUARD = false,
    ACCEPT_HAS_CODE = false, NEW_CODE_HAS_GUARD = false,
    VERIFIERS = 1, RESENDERS = 1, OVERLAP = false, MAX_LIFETIME = 4, MAX_CODES = 5, LOCK_ENDS = 1
  ).*
}

// The control panel code before the row lock: each statement was a
// transaction.
module email_code_attempts_before {
  import email_code_attempts(
    VERIFY_IN_ONE_TRANSACTION = false, READ_LOCKS_ROW = false, CLEAR_HAS_GUARD = false,
    ACCEPT_HAS_CODE = false, NEW_CODE_HAS_GUARD = false,
    VERIFIERS = 2, RESENDERS = 1, OVERLAP = true, MAX_LIFETIME = 3, MAX_CODES = 4, LOCK_ENDS = 1
  ).*
}

// The control panel code before the row lock, when no lock ends, with two
// requests for a new code in flight, and with a lifetime limit that is more
// than one above the limit of one code.
module email_code_attempts_before_no_lock_end {
  import email_code_attempts(
    VERIFY_IN_ONE_TRANSACTION = false, READ_LOCKS_ROW = false, CLEAR_HAS_GUARD = false,
    ACCEPT_HAS_CODE = false, NEW_CODE_HAS_GUARD = false,
    VERIFIERS = 2, RESENDERS = 2, OVERLAP = true, MAX_LIFETIME = 4, MAX_CODES = 3, LOCK_ENDS = 0
  ).*
}

// The control panel code before the row lock, with one request at a time.
module email_code_attempts_before_serial {
  import email_code_attempts(
    VERIFY_IN_ONE_TRANSACTION = false, READ_LOCKS_ROW = false, CLEAR_HAS_GUARD = false,
    ACCEPT_HAS_CODE = false, NEW_CODE_HAS_GUARD = false,
    VERIFIERS = 1, RESENDERS = 1, OVERLAP = false, MAX_LIFETIME = 4, MAX_CODES = 5, LOCK_ENDS = 1
  ).*
}

// The player account copy (player website) before the row lock: the verify
// request was one transaction, with a plain read. Two requests for a new
// code are in flight.
module email_code_attempts_player_account_before {
  import email_code_attempts(
    VERIFY_IN_ONE_TRANSACTION = true, READ_LOCKS_ROW = false, CLEAR_HAS_GUARD = false,
    ACCEPT_HAS_CODE = false, NEW_CODE_HAS_GUARD = false,
    VERIFIERS = 2, RESENDERS = 2, OVERLAP = true, MAX_LIFETIME = 3, MAX_CODES = 4, LOCK_ENDS = 1
  ).*
}

// The player account copy before the row lock, with one request at a time.
module email_code_attempts_player_account_before_serial {
  import email_code_attempts(
    VERIFY_IN_ONE_TRANSACTION = true, READ_LOCKS_ROW = false, CLEAR_HAS_GUARD = false,
    ACCEPT_HAS_CODE = false, NEW_CODE_HAS_GUARD = false,
    VERIFIERS = 1, RESENDERS = 1, OVERLAP = false, MAX_LIFETIME = 4, MAX_CODES = 5, LOCK_ENDS = 1
  ).*
}

// The game API copy (email_challenges): one transaction, and each write has
// its condition in the statement. A request for a new code is one
// statement, so one slot gives each order of two such requests.
module email_code_attempts_game_api {
  import email_code_attempts(
    VERIFY_IN_ONE_TRANSACTION = true, READ_LOCKS_ROW = false, CLEAR_HAS_GUARD = true,
    ACCEPT_HAS_CODE = true, NEW_CODE_HAS_GUARD = true,
    VERIFIERS = 2, RESENDERS = 1, OVERLAP = true, MAX_LIFETIME = 3, MAX_CODES = 4, LOCK_ENDS = 1
  ).*
}

// The game API copy with one request at a time.
module email_code_attempts_game_api_serial {
  import email_code_attempts(
    VERIFY_IN_ONE_TRANSACTION = true, READ_LOCKS_ROW = false, CLEAR_HAS_GUARD = true,
    ACCEPT_HAS_CODE = true, NEW_CODE_HAS_GUARD = true,
    VERIFIERS = 1, RESENDERS = 1, OVERLAP = false, MAX_LIFETIME = 4, MAX_CODES = 5, LOCK_ENDS = 1
  ).*
}

// The password reset copy (project_players): the first read of a request
// locks the row, so each request is one step. Requests in flight are thus
// the same as requests one after the other.
module email_code_attempts_password_reset {
  import email_code_attempts(
    VERIFY_IN_ONE_TRANSACTION = true, READ_LOCKS_ROW = true, CLEAR_HAS_GUARD = false,
    ACCEPT_HAS_CODE = true, NEW_CODE_HAS_GUARD = false,
    VERIFIERS = 1, RESENDERS = 1, OVERLAP = false, MAX_LIFETIME = 4, MAX_CODES = 5, LOCK_ENDS = 1
  ).*
}
