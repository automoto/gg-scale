// -*- mode: Bluespec; -*-

// Model of who can turn on two-factor sign-in of one account.
//
// The rule: two-factor sign-in of an account can be turned on only by a
// person who knows the current password of the account. A person who has
// only a signed-in session of the account, and does not know the password,
// can never see a two-factor secret of the account, and can never cause
// two-factor sign-in to be on with a secret that this person knows. An
// account that has no password cannot turn on two-factor sign-in before it
// has a password. The owner of the account, who knows the password, can turn
// it on.
//
// Sources: internal/controlpanel/twofactor.go (control panel user) and
// internal/players/twofactor.go (player account), with the queries in
// internal/db/queries/control_panel_totp.sql and player_totp.sql. The two
// copies have the same checks and the same statements, so one model is the
// two of them.
//
// Two persons. The owner knows the password when the account has one, has the
// mailbox of the account, and has a session. The thief has the same session
// (the same cookie) and does not know the password. The routes that turn
// two-factor sign-in on or off keep the session of the caller, so they do not
// end the session of the thief.
//
// Writers of the row of the secret: the Upsert statement (setup), the Confirm
// statement (confirm) and the Delete statement (disable). They are in the
// model. The Reserve, Reset, ClearEnded, Release and SetLastUsedStep
// statements write only the lock columns: see two_factor_lock.qnt. Writers of
// the backup codes: the replace in confirm and in "new backup codes". They are
// in the model. Left out: Verify uses one backup code, and the model does not
// count the codes.
// Writers of the trusted devices: the sign-in challenge makes one, and
// confirm, disable, a password change, a password reset and the sweep of
// expired devices delete them. They are in the model. Left out: the delete of
// the account, which ends all rows.
//
// Not in the model: the steps inside Verify and a guess of a code there (see
// two_factor_lock.qnt), a second request of the same kind by the same person
// at the same time, and the sign-out of the owner (it ends the session of the
// thief, as ownerSetsPassword does).
module two_factor_setup {
  // The account has a password at the start. false: it signs in with Google
  // only.
  const HAS_PASSWORD: bool
  // A second person has the session of the owner.
  const THIEF: bool
  // The thief can send a correct code for a secret that the thief did not
  // see, by a guess.
  const GUESS: bool
  // Setup and confirm check the current password, and refuse an account with
  // no password. false: the session is the only check.
  const SETUP_NEEDS_PASSWORD: bool
  // The Confirm statement has the secret that confirm checked in its WHERE
  // clause. false: it has no condition on the secret.
  const CONFIRM_NAMES_SECRET: bool
  // The secrets that setup can make.
  const MAX_SECRETS: int

  type Actor = Owner | Thief
  type RowState = Absent | Pending | Confirmed
  // The row of control_panel_user_totp or player_account_totp. secret: the
  // number of the secret in secret_enc.
  type Row = { state: RowState, secret: int }

  pure val NO_SECRET = 0

  var row: Row
  var hasPassword: bool
  // The secrets that setup made. The newest secret has this number.
  var secrets: int
  // The secrets that a person saw in a response.
  var seen: Actor -> Set[int]
  // The persons who saw the backup codes that are stored now.
  var codeHolders: Set[Actor]
  // A browser of the owner has a trusted device of the account.
  var trusted: bool
  var thiefSession: bool
  // A confirm request after its read: the secret that its code was correct
  // for. NO_SECRET: no such request.
  var confirming: Actor -> int
  // A disable request after Verify.
  var disabling: Actor -> bool
  // Ghost: who turned two-factor sign-in on and off.
  var turnedOnBy: Set[Actor]
  var turnedOffBy: Set[Actor]
  // Ghost: two-factor sign-in was turned on while the account had no password.
  var turnedOnWithNoPassword: bool
  // Ghost: a response showed backup codes to the thief.
  var thiefSawCodes: bool
  // Ghost: confirm turned on a secret that its request did not check.
  var uncheckedSecretOn: bool
  // Ghost: confirm turned on a secret for the thief, who did not see it and
  // sent a correct guess.
  var guessTurnedOn: bool
  // Ghost: a confirm of the owner with a correct code ended with two-factor
  // sign-in off.
  var ownerConfirmEndedOff: bool
  // Ghost: in an earlier state, the owner could not sign in.
  var ownerLostAccess: bool

  def hasSession(a: Actor): bool = a == Owner or thiefSession

  // passwordConfirmed in internal/controlpanel/twofactor.go and
  // accountPasswordConfirmed in internal/players/twofactor.go: a session of
  // an account with no password skips the check.
  def passesPasswordCheck(a: Actor): bool = not(hasPassword) or a == Owner

  // setupPasswordConfirmed in internal/controlpanel/twofactor.go and
  // accountSetupPasswordConfirmed in internal/players/twofactor.go: an account
  // with no password is refused, and the current password must be correct.
  // With SETUP_NEEDS_PASSWORD = false, there is no such check.
  def passesSetupCheck(a: Actor): bool = not(SETUP_NEEDS_PASSWORD) or (hasPassword and a == Owner)

  // The person can make a correct authenticator code for the row.
  def hasCode(a: Actor): bool = row.secret.in(seen.get(a))

  // The owner can sign in: two-factor sign-in is off, or the owner has the
  // secret, a backup code or a trusted device.
  val ownerHasAccess = row.state != Confirmed or hasCode(Owner) or Owner.in(codeHolders) or trusted

  action init = all {
    row' = { state: Absent, secret: NO_SECRET },
    hasPassword' = HAS_PASSWORD,
    secrets' = 0,
    seen' = Map(Owner -> Set(), Thief -> Set()),
    codeHolders' = Set(),
    trusted' = false,
    thiefSession' = THIEF,
    confirming' = Map(Owner -> NO_SECRET, Thief -> NO_SECRET),
    disabling' = Map(Owner -> false, Thief -> false),
    turnedOnBy' = Set(),
    turnedOffBy' = Set(),
    turnedOnWithNoPassword' = false,
    thiefSawCodes' = false,
    uncheckedSecretOn' = false,
    guessTurnedOn' = false,
    ownerConfirmEndedOff' = false,
    ownerLostAccess' = false,
  }

  // twoFactorSetup in internal/controlpanel/twofactor.go and
  // accountTwoFactorSetup in internal/players/twofactor.go. The checks are
  // the session and passesSetupCheck. One statement
  // (UpsertControlPanelTOTPPending, UpsertPlayerAccountTOTPPending) writes a
  // new secret when there is no row or the row is pending. The response shows
  // the secret. For a confirmed row the statement writes nothing and the
  // response has no secret.
  action setup(a: Actor): bool = all {
    hasSession(a),
    passesSetupCheck(a),
    row.state != Confirmed,
    secrets < MAX_SECRETS,
    row' = { state: Pending, secret: secrets + 1 },
    secrets' = secrets + 1,
    seen' = seen.setBy(a, s => s.union(Set(secrets + 1))),
    hasPassword' = hasPassword, codeHolders' = codeHolders, trusted' = trusted, thiefSession' = thiefSession,
    confirming' = confirming, disabling' = disabling, turnedOnBy' = turnedOnBy, turnedOffBy' = turnedOffBy,
    turnedOnWithNoPassword' = turnedOnWithNoPassword, thiefSawCodes' = thiefSawCodes,
    uncheckedSecretOn' = uncheckedSecretOn, ownerConfirmEndedOff' = ownerConfirmEndedOff,
    guessTurnedOn' = guessTurnedOn,
  }

  // twoFactorConfirm in internal/controlpanel/twofactor.go and
  // accountTwoFactorConfirm in internal/players/twofactor.go, first part. The
  // checks are the session and passesSetupCheck, before the read of the row,
  // so a request that fails them sees no secret. getTOTP reads the row, and
  // ValidateCode compares the code with the pending secret. A person sends a
  // correct code for a secret that this person saw. With GUESS, the thief can
  // also send a correct code for a secret that the thief did not see (lucky):
  // these routes count no wrong codes, and a pending row has no end time.
  // After a wrong code, the response shows the pending secret again
  // (renderTwoFactorSetup, status 422).
  action confirmRead(a: Actor, lucky: bool): bool = {
    val correct = hasCode(a) or lucky
    all {
      hasSession(a),
      passesSetupCheck(a),
      confirming.get(a) == NO_SECRET,
      row.state == Pending,
      lucky implies (GUESS and a == Thief and not(hasCode(a))),
      confirming' = if (correct) confirming.set(a, row.secret) else confirming,
      seen' = if (correct) seen else seen.setBy(a, s => s.union(Set(row.secret))),
      row' = row, hasPassword' = hasPassword, secrets' = secrets, codeHolders' = codeHolders, trusted' = trusted,
      thiefSession' = thiefSession, disabling' = disabling, turnedOnBy' = turnedOnBy, turnedOffBy' = turnedOffBy,
      turnedOnWithNoPassword' = turnedOnWithNoPassword, thiefSawCodes' = thiefSawCodes,
      uncheckedSecretOn' = uncheckedSecretOn, ownerConfirmEndedOff' = ownerConfirmEndedOff,
      guessTurnedOn' = guessTurnedOn,
    }
  }

  // twoFactorConfirm and accountTwoFactorConfirm, second part: one
  // transaction. ConfirmControlPanelTOTP and ConfirmPlayerAccountTOTP have
  // the conditions confirmed_at IS NULL and secret_enc = the secret that the
  // first part read. With CONFIRM_NAMES_SECRET = false, there is no condition
  // on the secret. 1 row: new backup codes, delete of the trusted devices,
  // revoke of the other sessions, and the response shows the backup codes. 0
  // rows: a redirect.
  action confirmWrite(a: Actor): bool = {
    val on = row.state == Pending and (not(CONFIRM_NAMES_SECRET) or row.secret == confirming.get(a))
    all {
      confirming.get(a) != NO_SECRET,
      confirming' = confirming.set(a, NO_SECRET),
      row' = if (on) { state: Confirmed, secret: row.secret } else row,
      codeHolders' = if (on) Set(a) else codeHolders,
      trusted' = if (on) false else trusted,
      turnedOnBy' = if (on) turnedOnBy.union(Set(a)) else turnedOnBy,
      turnedOnWithNoPassword' = (turnedOnWithNoPassword or (on and not(hasPassword))),
      thiefSawCodes' = (thiefSawCodes or (on and a == Thief)),
      uncheckedSecretOn' = (uncheckedSecretOn or (on and row.secret != confirming.get(a))),
      guessTurnedOn' = (guessTurnedOn or (on and row.secret == confirming.get(a) and not(hasCode(a)))),
      ownerConfirmEndedOff' = (ownerConfirmEndedOff or (a == Owner and row.state == Absent)),
      hasPassword' = hasPassword, secrets' = secrets, seen' = seen, thiefSession' = thiefSession,
      disabling' = disabling, turnedOffBy' = turnedOffBy,
    }
  }

  // twoFactorDisable in internal/controlpanel/twofactor.go and
  // accountTwoFactorDisable in internal/players/twofactor.go, first part:
  // the password check, then Verify with an authenticator code or a backup
  // code.
  action disableVerify(a: Actor): bool = all {
    hasSession(a),
    not(disabling.get(a)),
    row.state == Confirmed,
    passesPasswordCheck(a),
    hasCode(a) or a.in(codeHolders),
    disabling' = disabling.set(a, true),
    row' = row, hasPassword' = hasPassword, secrets' = secrets, seen' = seen, codeHolders' = codeHolders,
    trusted' = trusted, thiefSession' = thiefSession, confirming' = confirming, turnedOnBy' = turnedOnBy,
    turnedOffBy' = turnedOffBy, turnedOnWithNoPassword' = turnedOnWithNoPassword, thiefSawCodes' = thiefSawCodes,
    uncheckedSecretOn' = uncheckedSecretOn, ownerConfirmEndedOff' = ownerConfirmEndedOff,
    guessTurnedOn' = guessTurnedOn,
  }

  // twoFactorDisable and accountTwoFactorDisable, second part: one
  // transaction. DeleteControlPanelTOTP and DeletePlayerAccountTOTP delete
  // the row that is there, with no condition. Then the delete of the trusted
  // devices and the revoke of the other sessions.
  action disableWrite(a: Actor): bool = all {
    disabling.get(a),
    disabling' = disabling.set(a, false),
    row' = { state: Absent, secret: NO_SECRET },
    trusted' = false,
    turnedOffBy' = if (row.state == Confirmed) turnedOffBy.union(Set(a)) else turnedOffBy,
    hasPassword' = hasPassword, secrets' = secrets, seen' = seen, codeHolders' = codeHolders,
    thiefSession' = thiefSession, confirming' = confirming, turnedOnBy' = turnedOnBy,
    turnedOnWithNoPassword' = turnedOnWithNoPassword, thiefSawCodes' = thiefSawCodes,
    uncheckedSecretOn' = uncheckedSecretOn, ownerConfirmEndedOff' = ownerConfirmEndedOff,
    guessTurnedOn' = guessTurnedOn,
  }

  // twoFactorRegenerateBackupCodes in internal/controlpanel/twofactor.go and
  // accountTwoFactorBackupCodes in internal/players/twofactor.go: the
  // password check, Verify with an authenticator code only, then one
  // transaction that replaces the backup codes. The response shows the codes.
  action newBackupCodes(a: Actor): bool = all {
    hasSession(a),
    row.state == Confirmed,
    passesPasswordCheck(a),
    hasCode(a),
    codeHolders' = Set(a),
    thiefSawCodes' = (thiefSawCodes or a == Thief),
    row' = row, hasPassword' = hasPassword, secrets' = secrets, seen' = seen, trusted' = trusted,
    thiefSession' = thiefSession, confirming' = confirming, disabling' = disabling, turnedOnBy' = turnedOnBy,
    turnedOffBy' = turnedOffBy, turnedOnWithNoPassword' = turnedOnWithNoPassword,
    uncheckedSecretOn' = uncheckedSecretOn, ownerConfirmEndedOff' = ownerConfirmEndedOff,
    guessTurnedOn' = guessTurnedOn,
  }

  // twoFactorChallenge in internal/controlpanel/twofactor.go and
  // accountTwoFactorChallenge in internal/players/twofactor.go, with "trust
  // this device": the owner signs in with the password or with Google, passes
  // Verify, and mintTrustedDevice writes a trusted device. The thief cannot
  // start a sign-in.
  action ownerTrustsDevice: bool = all {
    row.state == Confirmed,
    hasCode(Owner) or Owner.in(codeHolders),
    not(trusted),
    trusted' = true,
    row' = row, hasPassword' = hasPassword, secrets' = secrets, seen' = seen, codeHolders' = codeHolders,
    thiefSession' = thiefSession, confirming' = confirming, disabling' = disabling, turnedOnBy' = turnedOnBy,
    turnedOffBy' = turnedOffBy, turnedOnWithNoPassword' = turnedOnWithNoPassword, thiefSawCodes' = thiefSawCodes,
    uncheckedSecretOn' = uncheckedSecretOn, ownerConfirmEndedOff' = ownerConfirmEndedOff,
    guessTurnedOn' = guessTurnedOn,
  }

  // updatePassword in internal/controlpanel/account.go (it needs the current
  // password, and only the control panel user has it), and resetPassword in
  // internal/controlpanel/password_reset.go and accountResetPassword in
  // internal/players/account_password_reset.go (a link from the mailbox).
  // They do the same writes in one transaction: the new password, the revoke
  // of all sessions and the delete of the trusted devices. The row of the
  // secret stays. A confirm that compared the old password writes nothing
  // after this: its epoch bump finds another password hash and the request
  // rolls back (BumpControlPanelSessionEpoch, BumpPlayerAccountSessionEpoch).
  // So the model ends such a confirm here. sign_in_epoch.qnt has the order of
  // the two transactions.
  action ownerSetsPassword: bool = all {
    hasPassword' = true,
    thiefSession' = false,
    trusted' = false,
    confirming' = if (SETUP_NEEDS_PASSWORD) Map(Owner -> NO_SECRET, Thief -> NO_SECRET) else confirming,
    row' = row, secrets' = secrets, seen' = seen, codeHolders' = codeHolders,
    disabling' = disabling, turnedOnBy' = turnedOnBy, turnedOffBy' = turnedOffBy,
    turnedOnWithNoPassword' = turnedOnWithNoPassword, thiefSawCodes' = thiefSawCodes,
    uncheckedSecretOn' = uncheckedSecretOn, ownerConfirmEndedOff' = ownerConfirmEndedOff,
    guessTurnedOn' = guessTurnedOn,
  }

  // SweepExpiredTrustedDevices in internal/jobs/trusted_device_gc.go: a
  // trusted device ends after twofactor.TrustedDeviceTTL.
  action trustedDeviceEnds: bool = all {
    trusted,
    trusted' = false,
    row' = row, hasPassword' = hasPassword, secrets' = secrets, seen' = seen, codeHolders' = codeHolders,
    thiefSession' = thiefSession, confirming' = confirming, disabling' = disabling, turnedOnBy' = turnedOnBy,
    turnedOffBy' = turnedOffBy, turnedOnWithNoPassword' = turnedOnWithNoPassword, thiefSawCodes' = thiefSawCodes,
    uncheckedSecretOn' = uncheckedSecretOn, ownerConfirmEndedOff' = ownerConfirmEndedOff,
    guessTurnedOn' = guessTurnedOn,
  }

  action step = all {
    any {
      {
        nondet a = Set(Owner, Thief).oneOf()
        any { setup(a), confirmWrite(a), disableVerify(a), disableWrite(a), newBackupCodes(a) }
      },
      {
        nondet a = Set(Owner, Thief).oneOf()
        nondet lucky = Set(true, false).oneOf()
        confirmRead(a, lucky)
      },
      ownerTrustsDevice,
      ownerSetsPassword,
      trustedDeviceEnds,
    },
    ownerLostAccess' = (ownerLostAccess or not(ownerHasAccess)),
  }

  // --- Properties ---

  // The thief sees no two-factor secret of the account.
  val thiefSeesNoSecret = seen.get(Thief) == Set()

  // Two-factor sign-in is not on with a secret that the thief knows.
  val thiefKnowsNoEnabledSecret = row.state == Confirmed implies not(hasCode(Thief))

  // The thief sees no backup codes of the account.
  val thiefSeesNoBackupCodes = not(thiefSawCodes)

  // Only a person who knows the password turns two-factor sign-in on.
  val onlyPasswordHolderTurnsOn = not(Thief.in(turnedOnBy))

  // An account with no password does not turn two-factor sign-in on.
  val noPasswordAccountStaysOff = not(turnedOnWithNoPassword)

  // The thief does not turn two-factor sign-in off.
  val thiefNeverTurnsOff = not(Thief.in(turnedOffBy))

  // While two-factor sign-in is on, the owner can sign in.
  val ownerKeepsAccess = ownerHasAccess

  // The secret that confirm turns on is the secret that its request checked.
  val confirmTurnsOnTheCheckedSecret = not(uncheckedSecretOn)

  // The thief does not turn two-factor sign-in on with a correct guess of
  // the code of a secret that the thief did not see. For GUESS = true.
  val noTurnOnByGuess = not(guessTurnedOn)

  // A valid user gets through: a confirm of the owner with a correct code
  // ends with two-factor sign-in on. For THIEF = false.
  val ownerConfirmEndsOn = not(ownerConfirmEndedOff)

  // Not a rule. `ok` shows that, after the owner lost access, no step of the
  // model gives the access back.
  val lostAccessStaysLost = ownerLostAccess implies not(ownerHasAccess)

  // Not a property. A violation shows that the owner can turn two-factor
  // sign-in on.
  val ownerNeverTurnsOn = not(Owner.in(turnedOnBy))

  // Not a property. A violation shows that the owner can turn two-factor
  // sign-in off.
  val ownerNeverTurnsOff = not(Owner.in(turnedOffBy))
}

// The Go code as it is: an account with a password, the owner and the thief.
// Each person sends a correct code only for a secret that this person saw.
module two_factor_setup_current {
  import two_factor_setup(
    HAS_PASSWORD = true, THIEF = true, GUESS = false, MAX_SECRETS = 3,
    SETUP_NEEDS_PASSWORD = true, CONFIRM_NAMES_SECRET = true
  ).*
}

// The Go code as it is, with the owner only.
module two_factor_setup_owner_only {
  import two_factor_setup(
    HAS_PASSWORD = true, THIEF = false, GUESS = false, MAX_SECRETS = 3,
    SETUP_NEEDS_PASSWORD = true, CONFIRM_NAMES_SECRET = true
  ).*
}

// The Go code as it is, for an account with no password, with the owner only.
module two_factor_setup_no_password {
  import two_factor_setup(
    HAS_PASSWORD = false, THIEF = false, GUESS = false, MAX_SECRETS = 3,
    SETUP_NEEDS_PASSWORD = true, CONFIRM_NAMES_SECRET = true
  ).*
}

// The Go code as it is, for an account with no password, with the owner and
// the thief.
module two_factor_setup_no_password_thief {
  import two_factor_setup(
    HAS_PASSWORD = false, THIEF = true, GUESS = false, MAX_SECRETS = 3,
    SETUP_NEEDS_PASSWORD = true, CONFIRM_NAMES_SECRET = true
  ).*
}

// The Go code as it is, with the owner and a thief who sends codes to the
// confirm route until one is correct.
module two_factor_setup_guess {
  import two_factor_setup(
    HAS_PASSWORD = true, THIEF = true, GUESS = true, MAX_SECRETS = 3,
    SETUP_NEEDS_PASSWORD = true, CONFIRM_NAMES_SECRET = true
  ).*
}

// The code before the two fixes: the session was the only check of setup and
// confirm, and confirm had no condition on the secret.
module two_factor_setup_before {
  import two_factor_setup(
    HAS_PASSWORD = true, THIEF = true, GUESS = false, MAX_SECRETS = 3,
    SETUP_NEEDS_PASSWORD = false, CONFIRM_NAMES_SECRET = false
  ).*
}

// The code before confirm named its secret, with the owner only.
module two_factor_setup_owner_only_before {
  import two_factor_setup(
    HAS_PASSWORD = true, THIEF = false, GUESS = false, MAX_SECRETS = 3,
    SETUP_NEEDS_PASSWORD = true, CONFIRM_NAMES_SECRET = false
  ).*
}

// The code before the two fixes, for an account with no password, with the
// owner only.
module two_factor_setup_no_password_before {
  import two_factor_setup(
    HAS_PASSWORD = false, THIEF = false, GUESS = false, MAX_SECRETS = 3,
    SETUP_NEEDS_PASSWORD = false, CONFIRM_NAMES_SECRET = false
  ).*
}

// The code before the two fixes, for an account with no password, with the
// owner and the thief.
module two_factor_setup_no_password_thief_before {
  import two_factor_setup(
    HAS_PASSWORD = false, THIEF = true, GUESS = false, MAX_SECRETS = 3,
    SETUP_NEEDS_PASSWORD = false, CONFIRM_NAMES_SECRET = false
  ).*
}

// The code before the two fixes, with a thief who sends codes to the confirm
// route until one is correct.
module two_factor_setup_guess_before {
  import two_factor_setup(
    HAS_PASSWORD = true, THIEF = true, GUESS = true, MAX_SECRETS = 3,
    SETUP_NEEDS_PASSWORD = false, CONFIRM_NAMES_SECRET = false
  ).*
}
