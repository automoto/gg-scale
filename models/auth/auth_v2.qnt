// Player email model v2 (design draft): a player row holds an email only
// after proof. A pending address is an `email_challenges` row, keyed by the
// address, with no owner and no password. Same world as auth.qnt.
// README.md, section "v2 model", has the commands and the results.
module auth_v2 {
  // ---- Mutants. Each one removes one guard of the design. Default: off.
  // M1: verify with a session does not ask for the current password.
  pure val M1_NO_CURRENT_PASSWORD = false
  // M2: a correct verify or reset does not delete the challenge.
  pure val M2_CHALLENGE_STAYS = false
  // M3: wrong guesses count for the requesting player, not for the address.
  pure val M3_BUDGET_PER_PLAYER = false
  // M4: verify does not check that the code was mailed to the address in the
  //     request (a code of the caller's own address counts).
  pure val M4_CODE_NOT_BOUND = false
  // M5: reset accepts an address that has no proven row which the reset can
  //     see. It gives the address to a new player, as claimProvenEmail did.
  pure val M5_RESET_UNPROVEN = false

  // ---- Fixes. The draft does not say these. false: the draft as written.
  // F1: verify with a session, for a player with no password, has the guard
  //     of link: the player has no email and no account.
  pure val F1_VERIFY_HAS_LINK_GUARD = true
  // F2: the WRITE of verify and reset confirm deletes the challenge only if
  //     it still has the code from the READ; if not, the request fails.
  pure val F2_COMPARE_AND_DELETE = true
  // F3: the WRITE of verify with a session repeats the checks on the player
  //     row (a guarded UPDATE, as LinkPlayerEmailCredentials has today).
  pure val F3_GUARDED_WRITE = true

  pure val MAX_ROWS = 5    // also the player quota
  pure val MAX_EPOCH = 3
  pure val MAX_TRIES = 2   // wrong guesses for one code (real: 5)
  pure val MAX_LIFE = 3    // wrong guesses before the lock (real: 20 in 24 h)
  pure val MAX_REQS = 2    // requests in flight

  // ---- Types
  // A person owns exactly one mailbox, so a person is also its address.
  type Person = Ann | Bob
  pure val PERSONS = Set(Ann, Bob)
  type Opt = None | Some(Person)
  type Ident = AnonId | UserId | ExtId(Person)

  // One project_players row. An email on a row is always proven.
  type Row = {
    ident: Ident, email: Opt, pw: Opt, account: Opt,
    disabled: bool, unlinked: bool, epoch: int,
    guesses: int,   // M3 only: wrong guesses of this player
  }
  pure val NEW: Row = {
    ident: AnonId, email: None, pw: None, account: None,
    disabled: false, unlinked: false, epoch: 0, guesses: 0,
  }

  // One email_challenges row. The code is mailed to the address of its key.
  type Challenge = {
    live: bool,     // a code exists
    gen: int,       // which code it is (a new mint makes a new code)
    tries: int,     // wrong guesses for this code
    life: int,      // wrong guesses the server counted for this address
    locked: bool,   // the 24 h lock (it does not end in the model)
    cool: bool,     // inside the mint cooldown
    leaked: bool,   // tests only: the other person can read the code too
    used: bool,     // M2 only: redeemed, but not deleted
    wrong: int,     // history: all wrong guesses for this address (rule R6)
  }
  pure val NONE: Challenge = {
    live: false, gen: 0, tries: 0, life: 0, locked: false, cool: false,
    leaked: false, used: false, wrong: 0,
  }

  type Token = { who: Person, row: int, epoch: int }

  // A request between its READ step and its WRITE step. row: the player of
  // the session, -1 for no session. code: the address whose code was checked.
  type Kind = Idle | SignIn | Verify | Confirm
  type Req = { kind: Kind, who: Person, addr: Person, row: int, gen: int, code: Person, epoch: int }
  pure val IDLE: Req = { kind: Idle, who: Ann, addr: Ann, row: -1, gen: 0, code: Ann, epoch: 0 }

  // ---- State
  var rows: List[Row]
  var tokens: Set[Token]
  var chs: Person -> Challenge
  var reqs: Set[Req]
  // History: the names of the rules that one step broke. R1 to R4 and "ONCE"
  // are rules about one step, so a step records them here.
  var broken: Set[str]

  // ---- Helpers
  pure def blocked(r: Row): bool = r.disabled or r.unlinked
  pure def usable(c: Challenge): bool = c.live and not(c.locked) and c.tries < MAX_TRIES
  pure def flag(c: bool, name: str): Set[str] = if (c) Set(name) else Set()
  pure def player(a: Person, pw: Opt): Row =
    { ...NEW, ident: UserId, email: Some(a), pw: pw, account: Some(a) }

  val full = rows.length() >= MAX_ROWS
  def has(i: int): bool = i >= 0 and i < rows.length()
  def row(i: int): Row = if (has(i)) rows[i] else NEW
  def setRow(i: int, r: Row): List[Row] = if (has(i)) rows.replaceAt(i, r) else rows
  // The player with the proven address a, or -1 (unique index).
  def rowOf(a: Person): int =
    rows.indices().filter(i => rows[i].email == Some(a)).fold(-1, (_, i) => i)
  def extRowOf(p: Person): int =
    rows.indices().filter(i => rows[i].ident == ExtId(p)).fold(-1, (_, i) => i)
  def holds(p: Person, i: int): bool =
    has(i) and tokens.contains({ who: p, row: i, epoch: rows[i].epoch })
  def access(p: Person, i: int): bool =
    row(i).pw == Some(p) or row(i).ident == ExtId(p) or holds(p, i)
  // p can present the live code of address a: it reads that mailbox.
  def reads(p: Person, a: Person): bool = p == a or chs.get(a).leaked
  // Verify with a session of player r: the caller shows the current password
  // of a player that has one.
  pure def sessionOk(r: Row, p: Person): bool = and {
    M1_NO_CURRENT_PASSWORD or r.pw == None or r.pw == Some(p),
    not(F1_VERIFY_HAS_LINK_GUARD) or r.pw != None or (r.email == None and r.account == None),
  }
  // All calls that mint a code share one cooldown and one lock per address.
  def canMint(a: Person): bool = not(chs.get(a).locked) and not(chs.get(a).cool)
  def minted(a: Person): Person -> Challenge =
    chs.setBy(a, c => { ...c, live: true, gen: c.gen + 1, tries: 0, cool: true, leaked: false, used: false })
  // A correct code deletes the challenge row, with its counters.
  def consumed(a: Person): Person -> Challenge =
    chs.setBy(a, c => if (M2_CHALLENGE_STAYS) { ...c, used: true } else { ...NONE, gen: c.gen })

  action upd(rs: List[Row], ts: Set[Token], cs: Person -> Challenge, qs: Set[Req], fl: Set[str]): bool = all {
    rows' = rs, tokens' = ts, chs' = cs, reqs' = qs, broken' = broken.union(fl),
  }
  action keep = upd(rows, tokens, chs, reqs, Set())
  action mint(a: Person): bool = all { canMint(a), upd(rows, tokens, minted(a), reqs, Set()) }

  action init = all {
    rows' = [], tokens' = Set(), chs' = PERSONS.mapBy(_ => NONE), reqs' = Set(), broken' = Set(),
  }

  // ---- Actions. A refused request changes nothing, so it is not enabled.
  // Only the flows with a READ and a WRITE step can have another action
  // between their read and their write.

  // POST /v1/auth/anonymous
  action anonymous(p: Person): bool = all {
    not(full),
    upd(rows.append(NEW), tokens.union(Set({ who: p, row: rows.length(), epoch: 0 })), chs, reqs, Set()),
  }

  // POST /v1/auth/signup: mints a challenge. No player, no password. A proven
  // address gets a notice mail only.
  action signup(a: Person): bool = all { rowOf(a) < 0, mint(a) }

  // POST /v1/auth/link (session): mints a challenge.
  action link(p: Person, i: int, a: Person): bool = all {
    holds(p, i), row(i).email == None, row(i).pw == None, row(i).account == None,
    rowOf(a) < 0, mint(a),
  }

  // PATCH /v1/profile {email} (session): mints a challenge. The row keeps its email.
  action profileEmail(p: Person, i: int, a: Person): bool = all {
    holds(p, i), row(i).pw != None, rowOf(a) < 0, mint(a),
  }

  // POST /v1/auth/verify/resend
  action resend(a: Person): bool = all { chs.get(a).live, mint(a) }

  // The cooldown of each address ends.
  action tick = all {
    PERSONS.exists(a => chs.get(a).cool),
    upd(rows, tokens, chs.keys().mapBy(a => { ...chs.get(a), cool: false }), reqs, Set()),
  }

  // A wrong code for address a, in verify (session of player i, or i = -1) or
  // in reset confirm. A wrong password in verify counts the same.
  action guess(p: Person, a: Person, i: int): bool = {
    val c = chs.get(a)
    val perPlayer = M3_BUDGET_PER_PLAYER and i >= 0
    all {
      i < 0 or holds(p, i), usable(c),
      if (perPlayer) all {
        row(i).guesses < MAX_LIFE,
        upd(setRow(i, { ...row(i), guesses: row(i).guesses + 1 }), tokens,
            chs.set(a, { ...c, wrong: c.wrong + 1 }), reqs, Set()),
      } else upd(rows, tokens, chs.set(a, { ...c, tries: c.tries + 1, life: c.life + 1, wrong: c.wrong + 1,
                                            locked: c.life + 1 >= MAX_LIFE }), reqs, Set()),
    }
  }

  // POST /v1/auth/verify, READ. i = -1: no session. i >= 0: session of player i.
  // p presents a code that it can read and a password that it knows.
  action verifyRead(p: Person, a: Person, i: int): bool = {
    val own = reads(p, a) and usable(chs.get(a))
    val code = if (own) a else p   // M4: a code of the caller's own address
    val r = row(i)
    all {
      reqs.size() < MAX_REQS,
      own or (M4_CODE_NOT_BOUND and usable(chs.get(p))),
      i < 0 or (holds(p, i) and sessionOk(r, p)),
      upd(rows, tokens, chs,
          reqs.union(Set({ ...IDLE, kind: Verify, who: p, addr: a, row: i, gen: chs.get(code).gen, code: code })),
          Set()),
    }
  }

  // POST /v1/auth/verify, WRITE. No session: a new verified player. Session:
  // the email goes on that player; a player with no password gets this one.
  // The unique index on the proven email refuses a second holder.
  action verifyWrite(q: Req): bool = {
    val c = chs.get(q.code)
    val r = row(q.row)
    val fresh = c.live and c.gen == q.gen
    val holder = rowOf(q.addr)
    val ok = and {
      not(F2_COMPARE_AND_DELETE) or fresh,
      if (q.row < 0) holder < 0 and not(full) else holder < 0 or holder == q.row,
      q.row < 0 or not(F3_GUARDED_WRITE) or sessionOk(r, q.who),
    }
    val newRows =
      if (q.row < 0) rows.append(player(q.addr, Some(q.who)))
      else setRow(q.row, { ...r, email: Some(q.addr),
                           pw: if (r.pw == None) Some(q.who) else r.pw,
                           account: if (r.account == None) Some(q.addr) else r.account })
    val noPassword = q.row >= 0 and r.pw != Some(q.who)
    val flags = flag(q.code != q.addr or (noPassword and r.pw != None), "R1")
      .union(flag(q.code != q.addr, "R3"))
      // A code for the email that the row has is a proof of that mailbox, as
      // in a reset. A code for a different address is not.
      .union(flag(noPassword and r.email != Some(q.addr) and
                  (r.email != None or r.pw != None or r.account != None), "R4"))
      .union(flag(c.used or (not(c.live) and c.gen == q.gen), "ONCE"))
    all {
      reqs.contains(q), q.kind == Verify,
      if (ok) upd(newRows, tokens, consumed(q.code), reqs.exclude(Set(q)), flags)
      else upd(rows, tokens, chs, reqs.exclude(Set(q)), Set()),
    }
  }

  // POST /v1/auth/login
  action login(p: Person, a: Person): bool = {
    val i = rowOf(a)
    all {
      i >= 0, not(blocked(row(i))), row(i).pw == Some(p), not(holds(p, i)),
      upd(rows, tokens.union(Set({ who: p, row: i, epoch: row(i).epoch })), chs, reqs, Set()),
    }
  }

  // POST /v1/auth/password-reset: proven emails only. The reset can see a row
  // that is not disabled and not unlinked, and that has a password.
  def resettable(a: Person): bool =
    rowOf(a) >= 0 and not(blocked(row(rowOf(a)))) and row(rowOf(a)).pw != None
  action resetRequest(a: Person): bool = all { resettable(a) or M5_RESET_UNPROVEN, mint(a) }

  // POST /v1/auth/password-reset/confirm, READ.
  action resetConfirmRead(p: Person, a: Person): bool = all {
    reqs.size() < MAX_REQS, reads(p, a), usable(chs.get(a)),
    resettable(a) or M5_RESET_UNPROVEN,
    row(rowOf(a)).epoch < MAX_EPOCH,
    upd(rows, tokens, chs,
        reqs.union(Set({ ...IDLE, kind: Confirm, who: p, addr: a, gen: chs.get(a).gen, code: a,
                         row: if (resettable(a)) rowOf(a) else -1 })), Set()),
  }

  // POST /v1/auth/password-reset/confirm, WRITE: sets the password, bumps the
  // epoch. M5 only (row = -1): a new player gets the address.
  action resetConfirmWrite(q: Req): bool = {
    val c = chs.get(q.code)
    val r = row(q.row)
    val holder = rowOf(q.addr)
    val ok = (not(F2_COMPARE_AND_DELETE) or (c.live and c.gen == q.gen)) and (q.row >= 0 or not(full))
    val newRows =
      if (q.row >= 0) setRow(q.row, { ...r, pw: Some(q.who), epoch: r.epoch + 1 })
      else setRow(holder, { ...row(holder), email: None }).append(player(q.addr, Some(q.who)))
    val flags = flag(q.row < 0 and holder >= 0, "R2")
      .union(flag(c.used or (not(c.live) and c.gen == q.gen), "ONCE"))
    all {
      reqs.contains(q), q.kind == Confirm,
      if (ok) upd(newRows, tokens, consumed(q.code), reqs.exclude(Set(q)), flags)
      else upd(rows, tokens, chs, reqs.exclude(Set(q)), Set()),
    }
  }

  // Invite accept (portal), invite by email. No unverified rows exist, so
  // there is nothing to detach.
  action inviteAccept(a: Person): bool = {
    val i = rowOf(a)
    if (i < 0) all { not(full), upd(rows.append(player(a, None)), tokens, chs, reqs, Set()) }
    else all {
      row(i).account == None,
      upd(setRow(i, { ...row(i), account: Some(a), unlinked: false }), tokens, chs, reqs, Set()),
    }
  }

  // Invite accept for one player row that an admin chose (BindPlayerLinkedEmail).
  // The model takes an honest admin: the row is a player of the owner of a.
  // Result: a player with a session, an email and an account, and no password.
  action inviteLink(a: Person, i: int): bool = all {
    has(i), row(i).account == None, row(i).email == None, rowOf(a) < 0,
    access(a, i), PERSONS.forall(p => access(p, i) implies p == a),
    upd(setRow(i, { ...row(i), email: Some(a), account: Some(a), unlinked: false }), tokens, chs, reqs, Set()),
  }

  // POST /v1/auth/steam and /v1/auth/custom-token, READ: lifecycle state and
  // epoch in one read (principle 4).
  action extRead(p: Person): bool = {
    val i = extRowOf(p)
    if (i < 0) all {
      reqs.size() < MAX_REQS, not(full),
      upd(rows.append({ ...NEW, ident: ExtId(p) }), tokens, chs,
          reqs.union(Set({ ...IDLE, kind: SignIn, who: p, row: rows.length() })), Set()),
    } else all {
      reqs.size() < MAX_REQS, not(blocked(row(i))), not(holds(p, i)),
      upd(rows, tokens, chs, reqs.union(Set({ ...IDLE, kind: SignIn, who: p, row: i, epoch: row(i).epoch })), Set()),
    }
  }
  // External sign-in, WRITE: the token has the epoch from the READ.
  action extFinish(q: Req): bool = all {
    reqs.contains(q), q.kind == SignIn,
    upd(rows, tokens.union(Set({ who: q.who, row: q.row, epoch: q.epoch })), chs, reqs.exclude(Set(q)), Set()),
  }

  action disable(i: int): bool = all {
    has(i), not(row(i).disabled), row(i).epoch < MAX_EPOCH,
    upd(setRow(i, { ...row(i), disabled: true, epoch: row(i).epoch + 1 }), tokens, chs, reqs, Set()),
  }
  action unlink(i: int): bool = all {
    has(i), row(i).account != None, row(i).epoch < MAX_EPOCH,
    upd(setRow(i, { ...row(i), account: None, unlinked: true, epoch: row(i).epoch + 1 }), tokens, chs, reqs, Set()),
  }

  // A stolen session: p gets a copy of a live token of player i.
  action steal(p: Person, i: int): bool = all {
    has(i), not(holds(p, i)), tokens.exists(t => t.row == i and t.epoch == rows[i].epoch),
    upd(rows, tokens.union(Set({ who: p, row: i, epoch: rows[i].epoch })), chs, reqs, Set()),
  }

  // Tests only: the other person learns the live code of address a.
  action leakCode(a: Person): bool = all {
    chs.get(a).live, upd(rows, tokens, chs.setBy(a, c => { ...c, leaked: true }), reqs, Set()),
  }

  // The actions that are enabled almost always run less frequently. This
  // changes the odds only.
  action step = {
    nondet p = PERSONS.oneOf()
    nondet a = PERSONS.oneOf()
    nondet i = rows.indices().union(Set(-1)).oneOf()
    nondet q = reqs.union(Set(IDLE)).oneOf()
    nondet rare = 0.to(3).oneOf()
    any {
      anonymous(p), signup(a), link(p, i, a), profileEmail(p, i, a), resend(a), tick,
      verifyRead(p, a, i), verifyWrite(q), login(p, a),
      resetRequest(a), resetConfirmRead(p, a), resetConfirmWrite(q),
      extRead(p), extFinish(q),
      all { rare <= 1, guess(p, a, i) },
      all { rare == 0, any { inviteAccept(a), inviteLink(a, i), disable(i), unlink(i), steal(p, i) } },
    }
  }

  // ---- Rules (design draft, "Rules to check in the model")

  // R1 A row has email E only through a code that was mailed to E, in a
  //    request that made the row or held its session (and its password, if it
  //    had one). An invite is the second proof of an address (magic link).
  //    State part: the password of a row with email E is a password of the
  //    owner of E.
  val R1 = not(broken.contains("R1")) and
    rows.indices().forall(i => rows[i].email == None or rows[i].pw == None or rows[i].pw == rows[i].email)
  // R2 A request with no session never changes an existing player row.
  //    Exception that the draft must add: reset confirm on its own row.
  val R2 = not(broken.contains("R2"))
  // R3 A code counts only for the address it was mailed to.
  val R3 = not(broken.contains("R3"))
  // R4 A session alone never sets or replaces credentials on a row that has an
  //    email, a password or an account. (A code for the email of the row is a
  //    proof of that mailbox; the flag does not count it.)
  val R4 = not(broken.contains("R4"))
  // R5 No live token for a disabled or unlinked row.
  val R5 = tokens.forall(t => t.epoch == rows[t.row].epoch implies not(blocked(rows[t.row])))
  // R6 The guess budget of an address cannot be restarted: all wrong guesses
  //    for the address, through each player and each request kind, stay in
  //    the budget. Only a correct code (it deletes the challenge) starts again.
  val R6 = PERSONS.forall(a => chs.get(a).wrong <= MAX_LIFE)
  // ONCE (not in the draft): a code is redeemed one time only.
  val Once = not(broken.contains("ONCE"))
  val Sane = and {
    rows.length() <= MAX_ROWS, reqs.size() <= MAX_REQS,
    PERSONS.forall(a => rows.indices().filter(i => rows[i].email == Some(a)).size() <= 1),
    PERSONS.forall(p => rows.indices().filter(i => rows[i].ident == ExtId(p)).size() <= 1),
  }
  val Safe = and { R1, R2, R3, R4, R5, R6, Once, Sane }

  // R7 No address is held. From a sampled state, the owner of address a alone
  // finishes a signup: wait for the cooldown, sign up if there is no usable
  // code, verify with the newest code. Not necessary when the address is
  // locked, when a row has it, or when the quota is full.
  def r7Done(a: Person): bool = rowOf(a) >= 0 or chs.get(a).locked or full
  action finishOne = {
    nondet q = (if (reqs == Set()) Set(IDLE) else reqs).oneOf()
    if (q.kind == Idle) keep else any { verifyWrite(q), resetConfirmWrite(q), extFinish(q) }
  }
  action ownerVerifyWrite(a: Person): bool = {
    val mine = reqs.filter(x => x.kind == Verify and x.who == a and x.addr == a and x.row < 0)
    nondet q = (if (mine == Set()) Set(IDLE) else mine).oneOf()
    if (q.kind == Idle) keep else verifyWrite(q)
  }
  run ownerFinishes(a: Person): bool =
    init.then(16.reps(_ => any { step, keep }))
      .then(MAX_REQS.reps(_ => finishOne))                   // requests in flight end
      .then(if (PERSONS.exists(x => chs.get(x).cool)) tick else keep)
      .then(if (r7Done(a) or usable(chs.get(a))) keep else signup(a))
      .then(if (r7Done(a)) keep else verifyRead(a, a, -1))
      .then(ownerVerifyWrite(a))
      .expect(r7Done(a) and Safe)
  run r7AnnTest = ownerFinishes(Ann)
  run r7BobTest = ownerFinishes(Bob)

  // ---- Replay of the old findings (README, "v2 model", has the table).
  // A test that ends with `.fail()` shows a request that the server refuses.

  run squat = init.then(anonymous(Ann)).then(link(Ann, 0, Bob))
  // Ann has player 0 with her proven email and her password.
  run owned = init.then(anonymous(Ann)).then(link(Ann, 0, Ann))
      .then(verifyRead(Ann, Ann, 0)).then(finishOne)

  // a. Ann links the address of Bob; Bob verifies: he gets a new player.
  run aSquatterTest = squat.then(verifyRead(Ann, Bob, 0).fail())
  run aTest =
    squat.then(verifyRead(Bob, Bob, -1)).then(ownerVerifyWrite(Bob))
      .expect(rows[0].email == None and rows[1].email == Some(Bob) and rows[1].pw == Some(Bob) and Safe)
      .then(link(Ann, 0, Bob).fail())

  // b. Signup stores no password: only the password in verify counts.
  run bTest =
    init.then(signup(Bob))                                    // by Ann, with her password
      .then(verifyRead(Bob, Bob, -1)).then(ownerVerifyWrite(Bob))
      .expect(rows[0].pw == Some(Bob) and Safe)
      .then(login(Ann, Bob).fail())

  // c. More signups for the address: nothing inside the cooldown, a new code
  //    after it. A verify that read the old code fails; the newest code works.
  run cCooldownTest = init.then(signup(Bob)).then(signup(Bob).fail())
  run cTest =
    init.then(signup(Bob)).then(verifyRead(Bob, Bob, -1)).then(tick).then(signup(Bob))
      .then(ownerVerifyWrite(Bob)).expect(rowOf(Bob) < 0 and reqs == Set())
      .then(verifyRead(Bob, Bob, -1)).then(ownerVerifyWrite(Bob))
      .expect(rows[0].email == Some(Bob) and Safe)

  // d. A reset code for the own address does not count after a profile change
  //    to another address: the row keeps its email until the proof.
  run dTest =
    owned.expect(rows[0].email == Some(Ann) and rows[0].pw == Some(Ann))
      .then(resetRequest(Ann)).then(tick).then(profileEmail(Ann, 0, Bob))
      .expect(rows[0].email == Some(Ann) and Safe)
      .then(resetConfirmRead(Ann, Bob).fail())

  // e. A stolen session of a player with a password: it can mint, not verify.
  run eLinkTest = owned.then(steal(Bob, 0)).then(link(Bob, 0, Bob).fail())
  run eTest =
    owned.then(steal(Bob, 0)).then(profileEmail(Bob, 0, Bob))
      .then(verifyRead(Bob, Bob, 0).fail())
  // e. A stolen session of a player with an email, an account and no password.
  //    F1 refuses it. With F1 off, the thief replaces the email (finding 1).
  run eInvitedTest =
    init.then(extRead(Ann)).then(finishOne).then(inviteLink(Ann, 0)).then(steal(Bob, 0))
      .then(signup(Bob))
      .then(verifyRead(Bob, Bob, 0).fail())

  // f. The budget follows the address: no session, then a session.
  run spent = init.then(anonymous(Ann)).then(signup(Bob))
      .then(guess(Ann, Bob, -1)).then(guess(Ann, Bob, -1))
  run fCodeUsedUpTest = spent.then(guess(Ann, Bob, 0).fail())
  run fTest =
    spent.then(tick).then(resend(Bob)).then(guess(Ann, Bob, 0))
      .expect(chs.get(Bob).locked and chs.get(Bob).wrong == MAX_LIFE and Safe)
      .then(tick).then(signup(Bob).fail())

  // g. A disabled or unlinked player: no sign-in path, no reset, no new player.
  run gone = init.then(extRead(Ann)).then(finishOne).then(link(Ann, 0, Ann))
      .then(verifyRead(Ann, Ann, 0)).then(finishOne).then(resetRequest(Ann)).then(tick)
  run gDisabled = gone.then(disable(0))
  run gUnlinked = gone.then(unlink(0))
  run gDisabledLoginTest = gDisabled.then(login(Ann, Ann).fail())
  run gDisabledExtTest = gDisabled.then(extRead(Ann).fail())
  run gDisabledResetTest = gDisabled.then(resetRequest(Ann).fail())
  run gDisabledConfirmTest = gDisabled.then(resetConfirmRead(Ann, Ann).fail())
  run gDisabledSignupTest = gDisabled.then(signup(Ann).fail())
  run gDisabledSessionTest = gDisabled.then(verifyRead(Ann, Ann, 0).fail())
  run gDisabledNewPlayerTest =                                // the old code makes no second player
    gDisabled.then(verifyRead(Ann, Ann, -1)).then(finishOne).expect(rows.length() == 1 and Safe)
  // A disabled player with no proven email: its owner makes a new, enabled
  // player with signup and verify. v2 cannot refuse this: the challenge has no
  // owner (principle 3). The code of today refuses the same through a reset.
  run gDisabledUnprovenTest =
    init.then(anonymous(Ann)).then(link(Ann, 0, Ann)).then(disable(0))
      .then(verifyRead(Ann, Ann, -1)).then(finishOne)
      .expect(rows[0].disabled and rows[1].email == Some(Ann) and not(rows[1].disabled) and Safe)
  run gUnlinkedLoginTest = gUnlinked.then(login(Ann, Ann).fail())
  run gUnlinkedExtTest = gUnlinked.then(extRead(Ann).fail())
  run gUnlinkedConfirmTest = gUnlinked.then(resetConfirmRead(Ann, Ann).fail())
  run gUnlinkedSignupTest = gUnlinked.then(signup(Ann).fail())

  // h. Two verifies for one address, READ READ WRITE WRITE: one gets it.
  run hTest =
    init.then(anonymous(Bob)).then(signup(Bob))
      .then(verifyRead(Bob, Bob, 0)).then(verifyRead(Bob, Bob, -1))
      .then(finishOne).then(finishOne)
      .expect(reqs == Set() and rows.indices().filter(i => rows[i].email == Some(Bob)).size() == 1 and Safe)

  // h. The owner and a thief verify on one player with no credentials, each
  //    with its own address. The first WRITE gets the player; F3 refuses the
  //    second (with F3 off it replaces the email).
  run thiefRaceTest =
    init.then(anonymous(Ann)).then(steal(Bob, 0)).then(signup(Ann)).then(signup(Bob))
      .then(verifyRead(Ann, Ann, 0)).then(verifyRead(Bob, Bob, 0))
      .then(finishOne).then(finishOne)
      .expect(reqs == Set() and rows[0].email == rows[0].pw and Safe)

  // i. A player with a session and a caller with no session hold the same code
  //    (it leaked to Ann). The first WRITE gets the address; never the two.
  run iTest =
    squat.then(leakCode(Bob)).then(verifyRead(Ann, Bob, 0)).then(verifyRead(Bob, Bob, -1))
      .then(finishOne).then(finishOne)
      .expect(reqs == Set() and rows.indices().filter(i => rows[i].email == Some(Bob)).size() == 1 and Once)
}
