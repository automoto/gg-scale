// -*- mode: Bluespec; -*-

// Model of a sign-in that runs while the access of the user ends.
//
// The rule: when a password reset, a password change, a disable or the start
// of two-factor sign-in commits, no session and no trusted device that comes
// from an earlier proof works after it. A proof is the first step of a
// sign-in: the compare of the password, or the answer of a sign-in provider.
//
// Sources: internal/controlpanel/login.go, auth.go, twofactor.go, account.go,
// password_reset.go and users_admin.go (control panel user), and
// internal/players/account.go, twofactor.go and account_password_reset.go
// (player account), with the queries in
// internal/db/queries/control_panel_users.sql, control_panel_totp.sql,
// player_accounts.sql and player_totp.sql.
//
// Three actors. The attacker knows the old password and, when two-factor
// sign-in is on, can pass the code (the worst case). The owner ends the
// access (a revocation). A second request of the attacker confirms two-factor
// setup with the old password.
//
// Each transaction that takes the row lock of the user has two steps: the
// step that takes the lock, and the step that commits. Steps of other
// transactions run between them.
//
// The two surfaces are different in one place. The control panel does not
// make a session when the epoch moved (CreateControlPanelSession). The player
// website stores the epoch in the session and compares it on each request
// (accountSessionFromRequest). The model has the control panel form. For the
// website, a session with an old epoch is a session that does not exist.
//
// Not in the model: the code itself and its attempts (two_factor_lock.qnt),
// who may start a setup (two_factor_setup.qnt), the end of a session by time,
// and a provider account that was linked with the old password: a sign-in
// with it is a new proof.
module sign_in_epoch {
  // The inserts of a session and a device compare the epoch, and take the
  // row of the user FOR SHARE.
  const INSERT_CHECKS_EPOCH: bool
  // The cookie between the password and the two-factor code has the epoch of
  // the password compare. false: the challenge takes the epoch of its time.
  const COOKIE_HAS_EPOCH: bool
  // The start of two-factor sign-in raises the epoch.
  const CONFIRM_RAISES_EPOCH: bool
  // The start of two-factor sign-in compares the password hash again in its
  // transaction.
  const CONFIRM_NAMES_PASSWORD: bool
  // A revocation raises the epoch before it revokes the sessions. false: the
  // other order.
  const EPOCH_FIRST: bool
  const MAX_REVOCATIONS: int

  // The holder of the row lock of the user.
  type Lock = Free | ByRevocation | ByInsert | ByConfirm

  // proof: the number of revocations that were committed at the proof.
  type SignIn = { pc: str, epoch: int, proof: int }
  type Grant = { kind: str, proof: int }

  pure val noSignIn: SignIn = { pc: "idle", epoch: 0, proof: 0 }

  var epoch: int
  // The number of the password. The attacker knows password 0.
  var password: int
  var twoFactor: bool
  // Ghost: two-factor sign-in was turned on with a password that was not the
  // current one.
  var turnedOnWithOldPassword: bool
  var lock: Lock
  var signIn: SignIn
  // The sessions and devices of the attacker that are committed and live.
  var grants: Set[Grant]
  // The row of the insert that is open.
  var inserting: Set[Grant]
  // The revocation: "idle", "first" (its first statement ran).
  var revoking: str
  // The number of committed revocations, the start of two-factor sign-in
  // included.
  var revocations: int
  // The confirm request: "idle", "compared" (the password was correct).
  var confirming: str

  action init = all {
    epoch' = 0,
    password' = 0,
    twoFactor' = false,
    turnedOnWithOldPassword' = false,
    lock' = Free,
    signIn' = noSignIn,
    grants' = Set(),
    inserting' = Set(),
    revoking' = "idle",
    revocations' = 0,
    confirming' = "idle",
  }

  // authenticate and accountLogin: the read of the row gives the hash and the
  // epoch together, then the compare. A provider sign-in reads the epoch with
  // the connection (GetControlPanelUserByConnection).
  action prove: bool = all {
    signIn.pc == "idle",
    password == 0,
    signIn' = { pc: "proved", epoch: epoch, proof: revocations },
    epoch' = epoch, password' = password, twoFactor' = twoFactor, turnedOnWithOldPassword' = turnedOnWithOldPassword,
    lock' = lock, grants' = grants, inserting' = inserting, revoking' = revoking, revocations' = revocations,
    confirming' = confirming,
  }

  // finishLoginWith and finishAccountLogin: the read of the two-factor row.
  // Off: the sign-in goes to the insert of the session. On: the browser gets
  // the pending cookie.
  action readTwoFactor: bool = all {
    signIn.pc == "proved",
    signIn' = { ...signIn, pc: if (twoFactor) "cookie" else "passed" },
    epoch' = epoch, password' = password, twoFactor' = twoFactor, turnedOnWithOldPassword' = turnedOnWithOldPassword,
    lock' = lock, grants' = grants, inserting' = inserting, revoking' = revoking, revocations' = revocations,
    confirming' = confirming,
  }

  // twoFactorChallenge and accountTwoFactorChallenge: the code is correct,
  // and the request reads the user again. With COOKIE_HAS_EPOCH, another
  // epoch than the one of the cookie ends the sign-in.
  action challenge: bool = all {
    signIn.pc == "cookie",
    signIn' =
      if (not(COOKIE_HAS_EPOCH)) { ...signIn, pc: "passed", epoch: epoch }
      else if (signIn.epoch == epoch) { ...signIn, pc: "passed" }
      else noSignIn,
    epoch' = epoch, password' = password, twoFactor' = twoFactor, turnedOnWithOldPassword' = turnedOnWithOldPassword,
    lock' = lock, grants' = grants, inserting' = inserting, revoking' = revoking, revocations' = revocations,
    confirming' = confirming,
  }

  // CreateControlPanelSession, CreateControlPanelTrustedDevice and
  // CreatePlayerAccountTrustedDevice. FOR SHARE waits for the lock of a
  // revocation, and the WHERE is checked again after the wait. No row: the
  // sign-in ends. Without the check, the insert takes no lock that a
  // revocation waits for.
  action insertGrant(kind: str): bool = {
    val allowed = not(INSERT_CHECKS_EPOCH) or signIn.epoch == epoch
    all {
      signIn.pc == "passed",
      INSERT_CHECKS_EPOCH implies lock == Free,
      signIn' = if (allowed) { ...signIn, pc: "inserted" } else noSignIn,
      inserting' = if (allowed) Set({ kind: kind, proof: signIn.proof }) else Set(),
      lock' = if (allowed and INSERT_CHECKS_EPOCH) ByInsert else lock,
      epoch' = epoch, password' = password, twoFactor' = twoFactor,
      turnedOnWithOldPassword' = turnedOnWithOldPassword, grants' = grants, revoking' = revoking,
      revocations' = revocations, confirming' = confirming,
    }
  }

  action insertCommit: bool = all {
    signIn.pc == "inserted",
    signIn' = noSignIn,
    grants' = grants.union(inserting),
    inserting' = Set(),
    lock' = if (lock == ByInsert) Free else lock,
    epoch' = epoch, password' = password, twoFactor' = twoFactor, turnedOnWithOldPassword' = turnedOnWithOldPassword,
    revoking' = revoking, revocations' = revocations, confirming' = confirming,
  }

  // resetPasswordHandler, updatePassword, accountResetPassword and the disable
  // of a user, first statement. EPOCH_FIRST: the UPDATE of the user takes the
  // row lock. Else: the revoke of the sessions and devices, which sees the
  // committed rows and takes no lock on the user.
  action revokeFirst: bool = all {
    revoking == "idle",
    revocations < MAX_REVOCATIONS,
    EPOCH_FIRST implies lock == Free,
    revoking' = "first",
    lock' = if (EPOCH_FIRST) ByRevocation else lock,
    grants' = if (EPOCH_FIRST) grants else Set(),
    epoch' = epoch, password' = password, twoFactor' = twoFactor, turnedOnWithOldPassword' = turnedOnWithOldPassword,
    signIn' = signIn, inserting' = inserting, revocations' = revocations, confirming' = confirming,
  }

  // The second statement and the commit. A disable has the same writes with
  // no new password; the model gives each revocation a new password, because
  // a proof with the old password after a disable and an enable is a proof
  // that is later than the revocation.
  action revokeCommit: bool = all {
    revoking == "first",
    EPOCH_FIRST or lock == Free,
    revoking' = "idle",
    lock' = if (EPOCH_FIRST) Free else lock,
    grants' = if (EPOCH_FIRST) Set() else grants,
    epoch' = epoch + 1,
    password' = password + 1,
    revocations' = revocations + 1,
    twoFactor' = twoFactor, turnedOnWithOldPassword' = turnedOnWithOldPassword, signIn' = signIn,
    inserting' = inserting, confirming' = confirming,
  }

  // twoFactorConfirm and accountTwoFactorConfirm: the compare of the current
  // password, and the check of the code of the pending secret.
  action confirmCompare: bool = all {
    confirming == "idle",
    not(twoFactor),
    password == 0,
    confirming' = "compared",
    epoch' = epoch, password' = password, twoFactor' = twoFactor, turnedOnWithOldPassword' = turnedOnWithOldPassword,
    lock' = lock, signIn' = signIn, grants' = grants, inserting' = inserting, revoking' = revoking,
    revocations' = revocations,
  }

  // The transaction of the confirm up to BumpControlPanelSessionEpoch or
  // BumpPlayerAccountSessionEpoch. That UPDATE takes the row lock. 0 rows
  // (another password): the request rolls back.
  action confirmLock: bool = {
    val refused = CONFIRM_NAMES_PASSWORD and password != 0
    all {
      confirming == "compared",
      lock == Free,
      confirming' = if (refused) "idle" else "locked",
      lock' = if (refused) lock else ByConfirm,
      epoch' = epoch, password' = password, twoFactor' = twoFactor,
      turnedOnWithOldPassword' = turnedOnWithOldPassword, signIn' = signIn, grants' = grants,
      inserting' = inserting, revoking' = revoking, revocations' = revocations,
    }
  }

  // The delete of the devices, the revoke of the other sessions, the commit.
  action confirmCommit: bool = all {
    confirming == "locked",
    confirming' = "idle",
    lock' = Free,
    twoFactor' = true,
    turnedOnWithOldPassword' = (turnedOnWithOldPassword or password != 0),
    epoch' = if (CONFIRM_RAISES_EPOCH) epoch + 1 else epoch,
    revocations' = revocations + 1,
    grants' = Set(),
    password' = password, signIn' = signIn, inserting' = inserting, revoking' = revoking,
  }

  action step = any {
    prove,
    readTwoFactor,
    challenge,
    { nondet kind = Set("session", "device").oneOf() insertGrant(kind) },
    insertCommit,
    revokeFirst,
    revokeCommit,
    confirmCompare,
    confirmLock,
    confirmCommit,
  }

  // --- Properties ---

  // Each live session and device comes from a proof that is later than the
  // last revocation.
  val noGrantFromAnOldProof = grants.forall(g => g.proof == revocations)

  // Two-factor sign-in is not turned on with a password that was replaced.
  val oldPasswordNeverTurnsOn = not(turnedOnWithOldPassword)

  // Not a property. A violation shows that a sign-in gets a session.
  val signInNeverSucceeds = grants == Set()

  // Not a property. A violation shows that a sign-in passes the two-factor
  // step after two-factor sign-in started.
  val challengeNeverSucceeds = not(twoFactor and grants != Set())
}

// The Go code as it is.
module sign_in_epoch_current {
  import sign_in_epoch(
    INSERT_CHECKS_EPOCH = true, COOKIE_HAS_EPOCH = true, CONFIRM_RAISES_EPOCH = true,
    CONFIRM_NAMES_PASSWORD = true, EPOCH_FIRST = true, MAX_REVOCATIONS = 2
  ).*
}

// The control panel before the epoch: a session insert had no check.
module sign_in_epoch_no_insert_check {
  import sign_in_epoch(
    INSERT_CHECKS_EPOCH = false, COOKIE_HAS_EPOCH = true, CONFIRM_RAISES_EPOCH = true,
    CONFIRM_NAMES_PASSWORD = true, EPOCH_FIRST = true, MAX_REVOCATIONS = 2
  ).*
}

// Before the epoch in the pending cookie.
module sign_in_epoch_no_cookie_epoch {
  import sign_in_epoch(
    INSERT_CHECKS_EPOCH = true, COOKIE_HAS_EPOCH = false, CONFIRM_RAISES_EPOCH = true,
    CONFIRM_NAMES_PASSWORD = true, EPOCH_FIRST = true, MAX_REVOCATIONS = 2
  ).*
}

// The start of two-factor sign-in did not raise the epoch.
module sign_in_epoch_no_confirm_epoch {
  import sign_in_epoch(
    INSERT_CHECKS_EPOCH = true, COOKIE_HAS_EPOCH = true, CONFIRM_RAISES_EPOCH = false,
    CONFIRM_NAMES_PASSWORD = true, EPOCH_FIRST = true, MAX_REVOCATIONS = 2
  ).*
}

// The confirm did not compare the password in its transaction.
module sign_in_epoch_no_confirm_password {
  import sign_in_epoch(
    INSERT_CHECKS_EPOCH = true, COOKIE_HAS_EPOCH = true, CONFIRM_RAISES_EPOCH = true,
    CONFIRM_NAMES_PASSWORD = false, EPOCH_FIRST = true, MAX_REVOCATIONS = 2
  ).*
}

// Not the code: the order of the statements in a revocation matters.
module sign_in_epoch_revoke_first {
  import sign_in_epoch(
    INSERT_CHECKS_EPOCH = true, COOKIE_HAS_EPOCH = true, CONFIRM_RAISES_EPOCH = true,
    CONFIRM_NAMES_PASSWORD = true, EPOCH_FIRST = false, MAX_REVOCATIONS = 2
  ).*
}
