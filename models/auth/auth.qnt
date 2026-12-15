// Player authentication and account linking of the API server, as a small
// state machine: one project, two persons, at most MAX_ROWS players.
// README.md maps each action to its Go handler and SQL query.
module auth {
  // ---- Mutants. Each one removes one guard. All are false in the real model.
  // M1: a pending signup is told by the `user_` id prefix, not by signup_pending.
  pure val M1_ID_PREFIX_RULE = false
  // M2: reset confirm sets the password on an unverified row that is not a
  //     pending signup. The real code moves the address to a new player.
  pure val M2_RESET_SETS_PASSWORD = false
  // M3: a profile email change keeps the reset code.
  pure val M3_RESET_CODE_SURVIVES = false
  // M4: link checks only that the email is empty.
  pure val M4_LINK_EMAIL_ONLY = false
  // M5: external sign-in reads the epoch when it makes the token, not together
  //     with the lifecycle state.
  pure val M5_LATE_EPOCH_READ = false
  // M6: reset request reads the row without FOR UPDATE.
  pure val M6_RESET_REQUEST_NO_LOCK = false

  pure val MAX_ROWS = 5   // also the player quota of the tenant
  pure val MAX_EPOCH = 3  // keeps the state space finite

  // ---- Types
  // A person owns exactly one mailbox, so a person is also its address.
  // The two are symmetric: each one can be the attacker.
  type Person = Ann | Bob
  pure val PERSONS = Set(Ann, Bob)
  type Opt = None | Some(Person)

  // The kind of external_id. AnonId: `anon_`. UserId: `user_` (signup, reset,
  // invite). ExtId(p): the Steam or custom-token identity of p. The developer
  // chooses a custom-token id; the model takes the worst case, an id that
  // starts with `user_`.
  type Ident = AnonId | UserId | ExtId(Person)

  // One project_players row. The list index is the player id.
  type Row = {
    ident: Ident,
    email: Opt,           // the address, none or one
    verified: bool,       // email_verified_at
    pw: Opt,              // who knows the password; None: no password_hash
    signupPending: bool,
    account: Opt,         // player_account_id: the global account of this address
    disabled: bool,
    unlinked: bool,
    vcode: Opt,           // live verification code: the address it was mailed to
    rcode: Opt,           // live reset code: the address it was mailed to
    epoch: int,           // session_epoch
    bySignup: bool,       // history: the signup INSERT made this row (rule R2)
  }
  pure val NEW: Row = {
    ident: AnonId, email: None, verified: false, pw: None, signupPending: false,
    account: None, disabled: false, unlinked: false, vcode: None, rcode: None,
    epoch: 0, bySignup: false,
  }

  // An access token. It is live while its epoch equals the epoch of its row.
  type Token = { who: Person, row: int, epoch: int }

  // A request between its READ step and its WRITE step. It keeps what the Go
  // handler keeps in local variables.
  type Kind = Idle | SignIn | Mint
  type Req = { kind: Kind, row: int, addr: Person, epoch: int }
  pure val IDLE: Req = { kind: Idle, row: -1, addr: Ann, epoch: 0 }

  // ---- State
  var rows: List[Row]
  var tokens: Set[Token]
  var req: Person -> Req   // one request in flight for each person
  // History flags. R2 and R4 are rules about one step ("signup changed a row",
  // "a link replaced a password"). The step leaves no mark in the rows, so a
  // flag records it.
  var r2Broken: bool
  var r4Broken: bool

  // ---- Helpers
  pure def blocked(r: Row): bool = r.disabled or r.unlinked
  // (signup_pending AND player_account_id IS NULL), read by signup, verify, reset.
  pure def pendingSignup(r: Row): bool =
    r.account == None and (r.signupPending or (M1_ID_PREFIX_RULE and r.ident != AnonId))
  // DetachUnverifiedPlayerEmail: the password and the account stay.
  pure def detach(r: Row): Row =
    { ...r, email: None, signupPending: false, vcode: None, rcode: None }
  // attachVerifiedAccount: BindPlayerLinkedEmail also drops the reset code.
  pure def attach(r: Row, a: Person): Row =
    if (r.account == None) { ...r, account: Some(a), rcode: None } else r
  // A new verified player of address a (CreateLinkedPlayer, claimProvenEmail).
  pure def proven(a: Person, pw: Opt): Row =
    { ...NEW, ident: UserId, email: Some(a), verified: true, account: Some(a), pw: pw }

  val full = rows.length() >= MAX_ROWS
  def has(i: int): bool = i >= 0 and i < rows.length()
  def row(i: int): Row = if (has(i)) rows[i] else NEW
  def setRow(i: int, r: Row): List[Row] = if (has(i)) rows.replaceAt(i, r) else rows
  // The player with address a, or -1. The unique index allows one at most.
  def rowOf(a: Person): int =
    rows.indices().filter(i => rows[i].email == Some(a)).fold(-1, (_, i) => i)
  def extRowOf(p: Person): int =
    rows.indices().filter(i => rows[i].ident == ExtId(p)).fold(-1, (_, i) => i)
  def idle(p: Person): bool = req.get(p).kind == Idle
  // The session gate (playerauth.Admit) compares the epoch only.
  def holds(p: Person, i: int): bool = tokens.contains({ who: p, row: i, epoch: row(i).epoch })

  action update(newRows: List[Row], newTokens: Set[Token], newReq: Person -> Req): bool = all {
    rows' = newRows, tokens' = newTokens, req' = newReq,
    r2Broken' = r2Broken, r4Broken' = r4Broken,
  }

  action init = all {
    rows' = [], tokens' = Set(), req' = PERSONS.mapBy(_ => IDLE),
    r2Broken' = false, r4Broken' = false,
  }

  // ---- Actions. A refused request changes nothing, so it is not enabled.
  //
  // Isolation is READ COMMITTED. A flow is one step when the real code cannot
  // show a state in between: it is one statement, or it reads the row
  // FOR UPDATE and then writes only that row (the lock holds off each other
  // writer until the commit). A flow with no lock is a READ step and a WRITE
  // step, and each other action can run between them.

  // POST /v1/auth/anonymous
  action anonymous(p: Person): bool = all {
    not(full),
    update(rows.append(NEW), tokens.union(Set({ who: p, row: rows.length(), epoch: 0 })), req),
  }

  // POST /v1/auth/signup. One INSERT .. ON CONFLICT DO UPDATE statement.
  // p knows the password. The refresh only mints a new code.
  action signup(p: Person, a: Person): bool = {
    val i = rowOf(a)
    val r = row(i)
    if (i < 0) all {
      not(full),
      update(rows.append({ ...NEW, ident: UserId, bySignup: true, email: Some(a),
                           pw: Some(p), signupPending: true, vcode: Some(a) }), tokens, req),
    } else all {
      pendingSignup(r), not(r.verified),
      rows' = setRow(i, { ...r, vcode: Some(a) }),
      r2Broken' = (r2Broken or not(r.bySignup)),
      tokens' = tokens, req' = req, r4Broken' = r4Broken,
    }
  }

  // POST /v1/auth/verify/resend. FOR UPDATE. Codes do not expire in the model,
  // so the new code looks the same as the old one.
  action resend(a: Person): bool = {
    val i = rowOf(a)
    all {
      i >= 0, not(row(i).verified),
      update(setRow(i, { ...row(i), vcode: Some(a) }), tokens, req),
    }
  }

  // POST /v1/auth/verify. GetPlayerVerificationState .. FOR UPDATE, then
  // MarkPlayerVerified and attachVerifiedAccount by id.
  // p can send only a code from its own mailbox and a password that it knows.
  action verify(p: Person, a: Person): bool = {
    val i = rowOf(a)
    val r = row(i)
    all {
      i >= 0, not(r.verified),
      r.vcode == Some(p),
      pendingSignup(r) or r.pw == Some(p),
      // attachVerifiedAccount reads the row with the login filter. No row: rollback.
      r.account != None or not(blocked(r)),
      update(setRow(i, attach({ ...r, verified: true, signupPending: false, vcode: None,
                                pw: if (pendingSignup(r)) Some(p) else r.pw }, a)), tokens, req),
    }
  }

  // POST /v1/auth/login. GetPlayerByEmail reads the lifecycle state and the
  // epoch in one statement, so the token is as old as that read.
  action login(p: Person, a: Person): bool = {
    val i = rowOf(a)
    val r = row(i)
    all {
      i >= 0, not(blocked(r)), r.verified, r.pw == Some(p), not(holds(p, i)),
      update(rows, tokens.union(Set({ who: p, row: i, epoch: r.epoch })), req),
    }
  }

  // POST /v1/auth/link. LinkPlayerEmailCredentials: one guarded UPDATE.
  action link(p: Person, i: int, a: Person): bool = {
    val r = row(i)
    all {
      holds(p, i), rowOf(a) < 0,
      r.email == None,
      M4_LINK_EMAIL_ONLY or (r.pw == None and r.account == None),
      rows' = setRow(i, { ...r, email: Some(a), pw: Some(p), signupPending: false,
                          vcode: Some(a), rcode: None }),
      r4Broken' = (r4Broken or r.pw != None or r.account != None),
      tokens' = tokens, req' = req, r2Broken' = r2Broken,
    }
  }

  // PATCH /v1/profile with a new email. UpdateProfileEmail. The account stays.
  action profileEmail(p: Person, i: int, a: Person): bool = {
    val r = row(i)
    all {
      holds(p, i), rowOf(a) < 0,
      r.pw != None,
      update(setRow(i, { ...r, email: Some(a), verified: false, signupPending: false, vcode: Some(a),
                         rcode: if (M3_RESET_CODE_SURVIVES) r.rcode else None }), tokens, req),
    }
  }

  // POST /v1/auth/password-reset. The mail goes to address a.
  def canMint(i: int, a: Person): bool = and {
    i >= 0, not(blocked(row(i))), not(row(i).verified and row(i).pw == None),
    row(i).rcode != Some(a),   // a second code for the same address looks the same
  }
  // Real code: GetPlayerPasswordResetState .. FOR UPDATE, then
  // SetPlayerPasswordResetChallenge by id.
  action resetRequest(a: Person): bool = all {
    not(M6_RESET_REQUEST_NO_LOCK), canMint(rowOf(a), a),
    update(setRow(rowOf(a), { ...row(rowOf(a)), rcode: Some(a) }), tokens, req),
  }
  // M6 only: the read takes no lock, so the write by id is a later step.
  action resetRequestRead(p: Person, a: Person): bool = all {
    M6_RESET_REQUEST_NO_LOCK, idle(p), canMint(rowOf(a), a),
    update(rows, tokens, req.set(p, { ...IDLE, kind: Mint, row: rowOf(a), addr: a })),
  }
  action resetRequestWrite(p: Person): bool = {
    val q = req.get(p)
    all {
      q.kind == Mint,
      update(setRow(q.row, { ...row(q.row), rcode: Some(q.addr) }), tokens, req.set(p, IDLE)),
    }
  }

  // POST /v1/auth/password-reset/confirm. The same FOR UPDATE read, then
  // CompletePlayerPasswordReset, or claimProvenEmail for an address that no
  // row has verified. The new player of claimProvenEmail takes a quota slot.
  action resetConfirm(p: Person, a: Person): bool = {
    val i = rowOf(a)
    val r = row(i)
    val reset = { ...r, pw: Some(p), rcode: None, epoch: r.epoch + 1 }
    val moves = not(r.verified) and not(pendingSignup(r)) and not(M2_RESET_SETS_PASSWORD)
    all {
      i >= 0, not(blocked(r)), r.rcode == Some(p), r.epoch < MAX_EPOCH,
      not(moves and full),
      update(
        if (moves) setRow(i, detach(r)).append(proven(a, Some(p)))
        else if (r.verified or not(pendingSignup(r))) setRow(i, reset)
        else setRow(i, attach({ ...reset, verified: true, signupPending: false, vcode: None }, a)),
        tokens, req),
    }
  }

  // Invite accept (portal), invite by email. The magic link went to address a,
  // so its owner acts. One transaction with guarded writes.
  action inviteAccept(a: Person): bool = {
    val i = rowOf(a)
    val r = row(i)
    if (i < 0) all {
      not(full),
      update(rows.append(proven(a, None)), tokens, req),
    } else if (r.verified) all {
      // LinkPlayerToAccount. A row of another account is a conflict.
      r.account == None,
      update(setRow(i, { ...r, account: Some(a), unlinked: false }), tokens, req),
    } else all {
      // Nobody proved the address on this row: it moves to a new player.
      r.account == None, not(r.disabled), not(full),
      update(setRow(i, detach(r)).append(proven(a, None)), tokens, req),
    }
  }

  // POST /v1/auth/steam and /v1/auth/custom-token, READ: find or create the
  // row. One statement gives blocked and the epoch (GetPlayerByExternalID, or
  // UpsertPlayerByExternalID for a new row).
  action extRead(p: Person): bool = {
    val i = extRowOf(p)
    if (i < 0) all {
      idle(p), not(full),
      update(rows.append({ ...NEW, ident: ExtId(p) }), tokens,
             req.set(p, { ...IDLE, kind: SignIn, row: rows.length() })),
    } else all {
      idle(p), not(blocked(row(i))), not(holds(p, i)),
      update(rows, tokens, req.set(p, { ...IDLE, kind: SignIn, row: i, epoch: row(i).epoch })),
    }
  }

  // External sign-in, WRITE: mint the token with the epoch from the READ.
  // No lock: a disable or an unlink can commit between the two steps.
  action extFinish(p: Person): bool = {
    val q = req.get(p)
    all {
      q.kind == SignIn,
      update(rows,
             tokens.union(Set({ who: p, row: q.row,
                                epoch: if (M5_LATE_EPOCH_READ) row(q.row).epoch else q.epoch })),
             req.set(p, IDLE)),
    }
  }

  // Disable, by the player (POST /v1/auth/disable) or by an admin.
  action disable(i: int): bool = {
    val r = row(i)
    all {
      has(i), not(r.disabled), r.epoch < MAX_EPOCH,
      update(setRow(i, { ...r, disabled: true, epoch: r.epoch + 1 }), tokens, req),
    }
  }

  // Unlink (portal), by the holder of the account. UnlinkPlayerFromAccount.
  action unlink(i: int): bool = {
    val r = row(i)
    all {
      has(i), r.account != None, r.epoch < MAX_EPOCH,
      update(setRow(i, { ...r, account: None, unlinked: true, epoch: r.epoch + 1 }), tokens, req),
    }
  }

  // The simulator takes one of the enabled actions at random. Invite, disable
  // and unlink are enabled almost always and use up addresses and rows, so
  // they run in one step out of four. This changes the odds only: each state
  // stays reachable.
  action step = {
    nondet p = PERSONS.oneOf()
    nondet a = PERSONS.oneOf()
    nondet i = rows.indices().union(Set(0)).oneOf()
    nondet rare = 0.to(3).oneOf()
    any {
      anonymous(p), signup(p, a), resend(a), verify(p, a), login(p, a),
      link(p, i, a), profileEmail(p, i, a),
      resetRequest(a), resetRequestRead(p, a), resetRequestWrite(p), resetConfirm(p, a),
      extRead(p), extFinish(p),
      all { rare == 0, any { inviteAccept(a), disable(i), unlink(i) } },
    }
  }

  // ---- Rules

  // p can act as player i: it knows the password, holds a live token, or owns
  // the external identity (it can sign in again at any time).
  def access(p: Person, i: int): bool =
    rows[i].pw == Some(p) or rows[i].ident == ExtId(p) or holds(p, i)

  // R1 no takeover: only the owner of the mailbox has access to a row that is
  // verified with that address.
  val R1 = rows.indices().forall(i =>
    rows[i].verified implies PERSONS.forall(p => access(p, i) implies rows[i].email == Some(p)))
  // R2 signup never changes a row that it did not create.
  val R2 = not(r2Broken)
  // R3 a live code was mailed to the address that the row has now.
  val R3 = rows.indices().forall(i => and {
    rows[i].vcode == None or rows[i].vcode == rows[i].email,
    rows[i].rcode == None or rows[i].rcode == rows[i].email,
  })
  // R4 a session alone never sets a password on a row that has an email, a
  // password or an account. Link is the only flow that tries.
  val R4 = not(r4Broken)
  // R5 no live token for a disabled or unlinked row.
  val R5 = tokens.forall(t => t.epoch == rows[t.row].epoch implies not(blocked(rows[t.row])))
  // The model keeps its own bounds.
  val Sane = and {
    rows.length() <= MAX_ROWS,
    PERSONS.forall(a => rows.indices().filter(i => rows[i].email == Some(a)).size() <= 1),
    PERSONS.forall(p => rows.indices().filter(i => rows[i].ident == ExtId(p)).size() <= 1),
    rows.indices().forall(i => rows[i].verified implies rows[i].email != None),
  }
  val Safe = and { R1, R2, R3, R4, R5, Sane }

  // ---- Tests: the scenarios of the integration tests, with all mutants off.
  // They show that the main paths are open, so "no violation" is not empty.

  // Ann signs up with the address of Bob. Only Bob can verify; his password wins.
  run preRegistered = init.then(signup(Ann, Bob))
  run preRegisteredVerifyTest = preRegistered.then(verify(Ann, Bob).fail())
  run signupVerifyLoginTest =
    preRegistered.then(verify(Bob, Bob))
      .expect(rows[0].verified and rows[0].pw == Some(Bob) and rows[0].account == Some(Bob))
      .then(login(Bob, Bob)).expect(holds(Bob, 0) and Safe)
      .then(login(Ann, Bob).fail())

  // Ann links the address of Bob to her anonymous player. Signup and verify by
  // Bob change nothing. His reset moves the address to a new player.
  run squat = init.then(anonymous(Ann)).then(link(Ann, 0, Bob))
  run squatSignupTest = squat.then(signup(Bob, Bob).fail())
  run squatVerifyTest = squat.then(verify(Bob, Bob).fail())
  run squatResetTest =
    squat.then(resetRequest(Bob)).then(resetConfirm(Bob, Bob))
      .expect(rows[0].email == None and rows[0].pw == Some(Ann) and holds(Ann, 0) and
              rows[1].email == Some(Bob) and rows[1].verified and rows[1].pw == Some(Bob) and Safe)
      .then(link(Ann, 0, Ann).fail())

  // A reset code dies with the address.
  run staleResetCodeTest =
    init.then(anonymous(Ann)).then(link(Ann, 0, Ann)).then(resetRequest(Ann))
      .then(profileEmail(Ann, 0, Bob))
      .expect(rows[0].rcode == None and Safe)
      .then(resetConfirm(Ann, Bob).fail())

  // A disable between the two steps of a sign-in: the token is dead.
  run disableBeatsExternalSignInTest =
    init.then(extRead(Ann)).then(disable(0)).then(extFinish(Ann))
      .expect(not(holds(Ann, 0)) and Safe)
      .then(extRead(Ann).fail())

  // An invite moves an unproven address, and links an unlinked player again.
  run inviteTest =
    init.then(extRead(Ann)).then(extFinish(Ann)).then(link(Ann, 0, Bob)).then(inviteAccept(Bob))
      .expect(rows[0].email == None and rows[1].verified and rows[1].pw == None)
      .then(unlink(1)).then(inviteAccept(Bob))
      .expect(not(rows[1].unlinked) and Safe)
}
