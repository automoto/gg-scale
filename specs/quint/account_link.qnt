// -*- mode: Bluespec; -*-

// Model of the link between a player and a player account
// (project_players.player_account_id), for one address.
//
// A player is one person in one game. A player account is the account of that
// person on the player website, for all games. A session of a linked player
// reads and changes the friend list of the player account through the game
// API. Game clients use the game API, and the platform does not trust a game
// client. The model follows each statement that writes the link, and each
// statement of a tenant ban.
//
// Sources: internal/httpapi/auth.go (authSignup, authVerify, authLogin,
// playerBanCheck, authAnonymous), internal/httpapi/auth_link.go
// (authLinkEmail, attachVerifiedAccount), internal/httpapi/profile.go
// (mintProfileEmail), internal/players/invite.go (inviteAcceptHandler),
// internal/players/account.go (accountSignup, accountLogin, accountVerify,
// confirmAccountCode), internal/players/account_password_reset.go
// (accountResetPassword), internal/jobs/password_reset.go
// (sendPlayerAccountPasswordReset), internal/httpapi/auth_password_reset.go
// (resetRequest and resetConfirm, for a player with no password),
// internal/projectadmin/players.go (PlayerInviter.Invite),
// internal/controlpanel/players.go (playerToggleBanHandler), and
// internal/db/queries/player_accounts.sql, player_bans.sql,
// players_control_panel.sql, friends.sql (FindAccountIDByEmail), auth.sql.
//
// The modules account_link_current* follow the code as built. The modules
// account_link_before* follow the code before the fixes: each fix is a
// const flag, and each flag is false there. Each other module differs from
// them in one or two flags, and its comment says how.
//
// The properties, in plain words:
//
//   Rule 1. A code that a person types in a game can make a new player
//   account, but it never links a player to a player account that exists.
//   A player account that exists is a row whose address somebody proved
//   (email_verified_at is set). A row from a sign-up on the player website
//   that never typed the code is not such an account: a verify claims it.
//   When the address has a player account, the verify proves the address
//   for the player and makes no link.
//
//   Rule 2. A person whose player account is banned in a tenant cannot prove
//   the address of that account for a player in a game of that tenant, and
//   cannot get a player in that tenant that is linked to that account.
//   When a verify or an accept locks the account row before the ban does,
//   it commits before the ban, and the ban then applies to its player
//   through the link or the address. So while the ban stands, no player of
//   the tenant that has the link or the proven address has a session that
//   passes the epoch check, and no sign-in with the address to a game of
//   the tenant is accepted.
//
//   Rule 3. Nothing that another person placed on an account row before its
//   address was proven gives that person access to the account after it.
//
//   After a game verify or the accept of an invite claimed a row, no verify
//   on the player website for that row ends with a session.
//
//   The password of a player account is never a password that a game
//   client held. A game client keeps each password that a person types in
//   it. A player account gets its password from a sign-up on the player
//   website, from the accept form of an invite and from the forgot-password
//   mail. A verify in a game makes or claims the player account with no
//   password (its call of ClaimVerifiedPlayerAccount writes NULL), and the
//   person sets one with the forgot-password mail. Before, the claim copied
//   the password hash of the player of the game. The player in the game
//   keeps its own password. The accept of an invite runs the same statement
//   with the password of its form.
//
//   A person with a new address and no ban still gets a player and a new
//   player account.
//
// The statements that write the link, and who takes part in each:
//
//   BindPlayerLinkedEmail    attachVerifiedAccount (game API verify): the game
//                            client and one code. inviteAcceptHandler (link
//                            invite): the studio and the link in the mail.
//   LinkPlayerToAccount      inviteAcceptHandler: the studio and the mail.
//   CreateLinkedPlayer       inviteAcceptHandler: the studio and the mail.
//   UnlinkPlayerFromAccount  The owner, signed in on the player website. It
//                            removes a link and blocks the player. It locks the
//                            account and refuses while a ban of the studio is
//                            in force. Not in the model.
//   ON DELETE SET NULL       The only DELETE of player_accounts
//                            (DeleteUndeliveredPlayerAccount) removes a row
//                            that is not verified. Such a row has no link.
//                            Not in the model.
//
// Steam sign-in, custom-token sign-in, anonymous sign-in and password reset
// do not write the link.
//
// An assumption about a person, not a part of the model: the code of the
// player website reaches only the person who reads the mailbox, and that
// person types it only on the player website. If it does not hold, the other
// person who made a row on the player website (with the address of the
// person and an own password) proves the row with that code. That person
// then has a session and the password of the player account of the address,
// and rule 3 does not hold. Each later link of a player to that account
// gives that person the data of the player: the accept of an invite, and
// before LINK_ONLY_NEW_ACCOUNT also a verify of the address in a game. The
// model has the same assumption for the link of the forgot-password mail.
//
// Transactions run at READ COMMITTED. Each statement is one step. A read sees
// committed rows and the rows that its own transaction wrote. A write to a
// locked row waits for the lock. A transaction can stop at any point (abort).
//
// player_accounts has no tenant. The games of the model are in one tenant,
// because a ban is for one tenant. For rule 1 the games can be in two
// tenants: the statements of a verify that make, claim and link the account
// do not read the tenant. Only the ban read of a verify (attachBanCheck)
// reads the tenant, and that read is for rule 2.
//
// A ban is a row for an account in a tenant. It applies to a player of the
// tenant that has the link to the account, or whose proven email is the
// proven address of the account (IsPlayerBannedByTenant). Sign-in, refresh,
// external sign-in, the session verify of game servers, the relay and the
// matchmaker read the ban with that query. The model has sign-in for all of
// them. The ban raises the epoch of the same players
// (BumpAccountPlayerEpochsInTenant), so their access tokens fail the epoch
// check. The ban takes the account from the link of the player, or from the
// proven email of a player with no link (FindVerifiedAccountIDByEmail).
//
// The ban locks the account row (LockPlayerAccount) before it writes. A
// verify holds that lock from its claim (ClaimVerifiedPlayerAccount) to its
// commit, and reads the ban when the claim made no row. An accept holds the
// lock from its claim of the account, or from the lock that follows its find
// of a verified account, to its commit, and reads the ban after the lock. So
// a ban, a verify and an accept of the account run one after the other.
// Before the fix of the ban, the query and the bump read the link only, and
// the ban took no lock.
//
// The verify in the code as built also locks an account row that exists
// before it checks the code (LockPlayerAccountByEmail), so that it takes the
// account and then the player, as the ban does. The model has no such step:
// its verify locks the account in the claim. So the model has more orders
// than the code, and a property that holds in the model holds for the code.
//
// The bump of the ban is one step in the model. It waits until no player row
// of its set is locked, and then takes its set from the committed rows.
// Postgres takes the set from the snapshot of the statement and checks a
// locked row again after the wait, so it does not bump a row that starts to
// match while it waits. With the account lock of the ban, no row starts to
// match then: a verify or an accept commits a proof or a link of the address
// only after it locked the account row (a player that has the link matches
// already).
//
// The first statement of the verify on the player website
// (GetPlayerAccountVerificationState) locks the row in the code as built.
// The model keeps a plain read for it. So the model has more orders than the
// code, and a property that holds in the model holds for the code.
//
// A game has one player in the model: the player that gets the address. A
// verify with no session needs a game with no player. Runs where a game has
// a second player with no address are not in the model; that player takes no
// part.
//
// Not in the model: a second address and a second player account, the code
// itself (a verify step means that the correct code came with the request),
// code and token expiry, attempt limits, resend, unban, unlink, the friend
// rows, two-factor authentication, and a mint that waits for a verify of the
// same game (the email unique index of project_players refuses the second
// player). With a second address, a player that has a link and a password
// can prove another address (ChangePlayerProvenEmail has no guard on the
// link). attachVerifiedAccount then makes no claim and no link, but it locks
// the account of the other address and reads its ban; a ban of the player
// then acts on both accounts (playerBanAccounts). A ban that commits while
// such a verify runs raises the epoch, and the write of the verify then
// finds no row. Integration tests cover these cases.
//
// Also not in the model: the sign-up with Google on the player website
// (ssoSignUp). It makes a verified row with no password in one INSERT, only
// for an address that has no row. For rule 1 that row is an account that its
// owner made and proved on the player website. And a person who types one
// password in two places: the model gives each place its own password. And
// the forgot-password mail for a row that is not verified: the reset gives
// the row the password of the person who reads the mailbox, and the row
// stays not verified.
module account_link {
  // The games of the tenant. The verify of game g is transaction g.
  const GAMES: Set[int]
  // The actors of a run. A switch makes the state space smaller. It is not a
  // change to the code.
  // Sign-up and verify on the player website.
  const WEBSITE: bool
  // The studio invites the address, and the invite is accepted.
  const INVITES: bool
  // The studio bans the player account in the tenant.
  const BANS: bool
  // The games that can start with a player from an old release: a password,
  // a proven address and no link.
  const OLD_PLAYER_GAMES: Set[int]
  // The fixes. Each one is true in the code as built and false in the code
  // before.
  // MarkPlayerAccountVerified has the guard email_verified_at IS NULL, and 0
  // rows ends the request with no session.
  const MARK_HAS_GUARD: bool
  // attachVerifiedAccount links the player only when
  // ClaimVerifiedPlayerAccount made or claimed a row (1 row). For 0 rows (a
  // verified player account has the address) it reads the ban of that
  // account (IsAccountBannedInTenant): a ban fails the verify, and with no
  // ban the verify succeeds with no link. Before, it linked the player to
  // the row in each case and read no ban.
  const LINK_ONLY_NEW_ACCOUNT: bool
  // The ban applies to a player that has the link or the proven address of
  // the account: IsPlayerBannedByTenant, the account that the ban takes, and
  // BumpAccountPlayerEpochsInTenant. Before, each one read the link only.
  const BAN_FOLLOWS_ADDRESS: bool
  // The ban locks the account row (LockPlayerAccount) before it writes. The
  // accept locks it after it finds the account and before it reads the ban.
  // Before, neither took that lock.
  const BAN_LOCKS_ACCOUNT: bool
  // A verify in a game makes or claims the player account with no password:
  // its call of ClaimVerifiedPlayerAccount writes NULL for a new row and for
  // a row that it claims. The person sets one with the forgot-password mail.
  // Before, the claim copied the password hash of the player of the game.
  // The accept of an invite runs the same statement with the password of its
  // form.
  const CLAIM_HAS_NO_PASSWORD: bool
  // The reset in a game gives a first password to a player with no password
  // that an invite made. Before, the reset mailed no code to a player with no
  // password, so no sign-in of a game opened the player that an invite made.
  // The model gives the reset to each player with the address and no
  // password. The code also requires the kind generated and a user_ id, so
  // the model has more runs than the code, not fewer.
  const RESET_GIVES_FIRST_PASSWORD: bool

  // Who typed a password, and which request inserted an account row. 1 and
  // 2: the client of that game (a password), the verify of that game (a row).
  pure val NOBODY = 0
  // The person who reads the mailbox of the address, on the player website.
  pure val OWNER = 10
  // Another person, on the player website.
  pure val OTHER = 11
  // The accept of an invite, as the request that inserted a row.
  pure val ACCEPT = 12

  // The transactions that are not a verify.
  pure val NO_TX = 0
  pure val ACCEPT_TX = 12
  pure val BAN_TX = 13
  pure val WEB_TX = 14

  pure val NO_TOKEN = -1

  // The player_accounts row of the address. state: "none" (no row),
  // "unverified" (email_verified_at IS NULL) or "verified". madeBy and pw are
  // ghost fields: the request that inserted the row, and who typed the
  // password that the row has.
  type Account = { state: str, madeBy: int, pw: int }

  // The player of one game. email: "none", "a" (the address of the model as
  // a proven email) or "other" (a proven address that is not in the model).
  // pw: who typed the password. linked: player_account_id is the account row
  // of the address. epoch: session_epoch.
  //
  // Ghost fields. proofBy is the request that put the address on the player:
  // "none", "old" (an old release), "verify" or "invite". linkKind is the
  // request that made the
  // link. "made": a verify linked the row that it inserted. "claimed": a
  // verify linked a row that was not verified, and made it verified.
  // "existing": a verify linked a row that was verified when the request
  // started. "raced": a verify linked a row that another request made
  // verified while the verify ran. "invite": the accept of an invite.
  // proofBan and linkBan are the ban when the proof and the link committed.
  // "clear": no ban. "banned": the ban was there when the request started.
  // "arrived": the ban committed while the request ran.
  type Player = {
    exists: bool, email: str, pw: int, linked: bool, epoch: int,
    proofBy: str, proofBan: str, linkKind: str, linkBan: str,
  }

  // The committed rows.
  type Rows = {
    account: Account,
    players: int -> Player,
    // email_challenges: a live code for the address in the game.
    challenge: int -> bool,
    // player_invitations: "none", "email" (an invite for the address),
    // "player" (a link invite for the player of the game) or "accepted".
    invite: int -> str,
    // tenant_player_bans: the row for the account in the tenant.
    banned: bool,
  }

  // Row locks: the transaction that holds the lock. player: the row of the
  // game, or the key of the email unique index when the row is new.
  type Locks = { account: int, player: int -> int }

  // An open verify (authVerify). pc: "idle", "reserved", "credentials",
  // "deleted", "written", "linkRead", "passwordRead", "claimed", "found",
  // "bound", "attached". player and account are the rows as this request
  // wrote them. epoch is the epoch of the session, which the middleware
  // compared at the start. rowAtStart, rowAtClaim and banAtStart are ghost fields.
  type Verify = {
    pc: str, session: bool, hadPassword: bool, epoch: int,
    player: Player, wroteAccount: bool, account: Account,
    rowAtStart: str, rowAtClaim: str, banAtStart: bool,
  }

  // An open accept of an invite (inviteAcceptHandler). pc: "idle", "looked",
  // "noVerified", "claimed", "resolved", "banChecked", "hasPlayer",
  // "noPlayer", "linked", "marked". newLink, newProof and banAtStart are
  // ghost fields.
  type Accept = {
    pc: str, game: int, kind: str,
    player: Player, wrotePlayer: bool, wroteAccount: bool, account: Account,
    newLink: bool, newProof: bool, banAtStart: bool, tookPassword: bool,
  }

  // An open ban (playerToggleBanHandler). pc: "idle", "read", "locked",
  // "created", "bumped". bumped: the players whose epoch the UPDATE raised.
  type Ban = { pc: str, bumped: Set[int] }

  // Ghost: results of requests that a property reads. webEnd is the end of
  // the verify on the player website that reached its last statement:
  // "none", "session" (a session, and no other request claimed the row),
  // "sessionAfterClaim" (a session, and another request claimed the row
  // before) or "refused" (no session, because another request claimed it).
  type Seen = {
    loginWhileBanned: bool, banRefusedLogin: bool, banRefusedAccept: bool, webEnd: str,
    // An accept took a password in its form, and its claim changed no row.
    acceptDroppedPassword: bool,
    // The ban read of a verify (attachBanCheck) refused the verify.
    banRefusedVerify: bool,
    // A sign-in with the address and a password opened a player that an
    // invite gave the address.
    invitedLogin: bool,
  }

  pure val noAccount: Account = { state: "none", madeBy: NOBODY, pw: NOBODY }
  pure val noPlayer: Player = {
    exists: false, email: "none", pw: NOBODY, linked: false, epoch: 0,
    proofBy: "none", proofBan: "none", linkKind: "none", linkBan: "none",
  }
  pure val idleVerify: Verify = {
    pc: "idle", session: false, hadPassword: false, epoch: 0,
    player: noPlayer, wroteAccount: false, account: noAccount,
    rowAtStart: "none", rowAtClaim: "none", banAtStart: false,
  }
  pure val idleAccept: Accept = {
    pc: "idle", game: 0, kind: "none",
    player: noPlayer, wrotePlayer: false, wroteAccount: false, account: noAccount,
    newLink: false, newProof: false, banAtStart: false, tookPassword: false,
  }
  pure val idleBan: Ban = { pc: "idle", bumped: Set() }

  // ClaimVerifiedPlayerAccount: INSERT ... ON CONFLICT (email) DO UPDATE ...
  // WHERE email_verified_at IS NULL. A row that is not verified keeps its id
  // and gets the new password, a new epoch and no display name. A verified
  // row does not change.
  pure def claim(row: Account, by: int, password: int): Account =
    if (row.state == "none") { state: "verified", madeBy: by, pw: password }
    else if (row.state == "unverified") { ...row, state: "verified", pw: password }
    else row

  // The ghost value for a proof or a link that commits now.
  pure def banStamp(banned: bool, atStart: bool): str =
    if (not(banned)) "clear" else if (atStart) "banned" else "arrived"

  // The locks after transaction tx ends.
  pure def release(l: Locks, tx: int): Locks = {
    account: if (l.account == tx) NO_TX else l.account,
    player: l.player.keys().mapBy(g => if (l.player.get(g) == tx) NO_TX else l.player.get(g)),
  }

  var rows: Rows
  var locks: Locks
  var verifies: int -> Verify
  var accept: Accept
  var ban: Ban
  // The session_epoch claim of an access token that a game client holds for
  // the player of the game.
  var tokens: int -> int
  var seen: Seen
  // An open verify on the player website (accountVerify, confirmAccountCode).
  // "idle", "read" or "reserved".
  var web: str

  // The player row and its lock. An idle accept has no game.
  def playerOf(g: int): Player = if (GAMES.contains(g)) rows.players.get(g) else noPlayer
  def lockOf(g: int): int = if (GAMES.contains(g)) locks.player.get(g) else NO_TX

  // A ban of the account applies to the committed player p: the link, or
  // with BAN_FOLLOWS_ADDRESS the proven email that is the address of the
  // verified account (IsPlayerBannedByTenant, BumpAccountPlayerEpochsInTenant).
  def banApplies(p: Player): bool =
    p.linked or (BAN_FOLLOWS_ADDRESS and p.email == "a" and rows.account.state == "verified")

  action init = all {
    rows' = {
      account: noAccount,
      players: GAMES.mapBy(_ => noPlayer),
      challenge: GAMES.mapBy(_ => false),
      invite: GAMES.mapBy(_ => "none"),
      banned: false,
    },
    locks' = { account: NO_TX, player: GAMES.mapBy(_ => NO_TX) },
    verifies' = GAMES.mapBy(_ => idleVerify),
    accept' = idleAccept,
    ban' = idleBan,
    tokens' = GAMES.mapBy(_ => NO_TOKEN),
    seen' = {
      loginWhileBanned: false, banRefusedLogin: false, banRefusedAccept: false, webEnd: "none",
      acceptDroppedPassword: false, banRefusedVerify: false, invitedLogin: false,
    },
    web' = "idle",
  }

  // --- The game client ---

  // authSignup, authLinkEmail and mintProfileEmail, MintEmailChallenge: a
  // code for the address in the game. Refused when a player of the game has
  // the address as a proven email (provenEmailPlayer) or a code is live.
  action mint(g: int): bool = all {
    not(rows.challenge.get(g)),
    verifies.get(g).pc == "idle",
    rows.players.get(g).email != "a",
    rows' = { ...rows, challenge: rows.challenge.set(g, true) },
    locks' = locks, verifies' = verifies, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
  }

  // The game has no player, and no open request can make one.
  def gameIsEmpty(g: int): bool = and {
    not(rows.players.get(g).exists),
    locks.player.get(g) == NO_TX,
    verifies.get(g).pc == "idle",
    not(accept.pc != "idle" and accept.game == g),
    rows.invite.get(g) != "email",
  }

  // authAnonymous: a new player with no address, and a session.
  action anonymous(g: int): bool = all {
    gameIsEmpty(g),
    rows' = { ...rows, players: rows.players.set(g, { ...noPlayer, exists: true }) },
    tokens' = tokens.set(g, 0),
    locks' = locks, verifies' = verifies, accept' = accept, ban' = ban, seen' = seen, web' = web,
  }

  // Not a request. A player from an old release, with a session: it has a
  // password, a proven address and no link. email: "a" (the address of the
  // model) or "other". No migration gives an old row a link. Before
  // LINK_ONLY_NEW_ACCOUNT a verify always linked, so only an old row had
  // this form. With it, a verify for an address that has a player account
  // makes the same form. The player is there before the game gets a code:
  // provenEmailPlayer refuses a code for an address that a player of the
  // game has. It is there before the ban too: the row of an old release
  // cannot come after a ban, or between the bump of a ban and its commit.
  action oldPlayer(g: int, email: str): bool = all {
    OLD_PLAYER_GAMES.contains(g),
    gameIsEmpty(g),
    not(rows.challenge.get(g)),
    ban.pc == "idle",
    not(rows.banned),
    rows' = {
      ...rows,
      players: rows.players.set(g, {
        ...noPlayer, exists: true, email: email, pw: g,
        proofBy: if (email == "a") "old" else "none",
      }),
    },
    tokens' = tokens.set(g, 0),
    locks' = locks, verifies' = verifies, accept' = accept, ban' = ban, seen' = seen, web' = web,
  }

  // authLogin: GetPlayerByEmail, the password, playerBanCheck
  // (IsPlayerBannedByTenant: the ban of the account of the link, and with
  // BAN_FOLLOWS_ADDRESS also the ban of the verified account of the proven
  // email), insertSession. One step: a ban that commits after the check
  // bumps the epoch of each player that the check reads, so the token of
  // this login then fails the epoch check. player_sessions.qnt has the order
  // of a login and an epoch bump.
  action login(g: int): bool = {
    val p = rows.players.get(g)
    val refused = rows.banned and banApplies(p)
    all {
      p.exists,
      p.email != "none",
      p.pw != NOBODY,
      tokens' = if (refused) tokens else tokens.set(g, p.epoch),
      seen' = {
        ...seen,
        loginWhileBanned: seen.loginWhileBanned or (not(refused) and rows.banned and p.email == "a"),
        banRefusedLogin: seen.banRefusedLogin or refused,
        invitedLogin: seen.invitedLogin or (not(refused) and p.proofBy == "invite"),
      },
      rows' = rows, locks' = locks, verifies' = verifies, accept' = accept, ban' = ban, web' = web,
    }
  }

  // resetRequest and resetConfirm for a player with no password
  // (RESET_GIVES_FIRST_PASSWORD). The code goes to the proven address, and
  // the person types the new password in the game, so the client of the game
  // holds it. The confirm bumps the epoch, so each session of the player
  // ends. GetPlayerPasswordResetState locks the row. The reset of a player
  // that has a password is older than this rule and is not in the model.
  action gameReset(g: int): bool = {
    val p = rows.players.get(g)
    all {
      RESET_GIVES_FIRST_PASSWORD,
      p.exists,
      p.email == "a",
      p.pw == NOBODY,
      lockOf(g) == NO_TX,
      rows' = { ...rows, players: rows.players.set(g, { ...p, pw: g, epoch: p.epoch + 1 }) },
      locks' = locks, verifies' = verifies, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // authVerify, GetEmailChallenge and ReserveEmailChallengeAttempt. The
  // UPDATE locks the challenge row until the commit, so a second verify of
  // the address in the same game waits and then finds no row. The model has
  // one verify in a game. session: the request has the session of the player
  // of the game. No session: the request makes a new player.
  action verifyReserve(g: int, session: bool): bool = all {
    verifies.get(g).pc == "idle",
    rows.challenge.get(g),
    rows.players.get(g).exists == session,
    verifies' = verifies.set(g, {
      ...idleVerify, pc: "reserved", session: session, epoch: rows.players.get(g).epoch,
      rowAtStart: rows.account.state, banAtStart: rows.banned,
    }),
    rows' = rows, locks' = locks, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
  }

  // authVerify with a session, GetPlayerAuthCredentials and
  // sessionMayTakeEmail. A player with a password proves itself with it. A
  // player with no password must have no email and no account. A refusal
  // commits the attempt and ends the request.
  action verifyCredentials(g: int): bool = {
    val t = verifies.get(g)
    val p = rows.players.get(g)
    val allowed = p.pw != NOBODY or (p.email == "none" and not(p.linked))
    all {
      t.pc == "reserved",
      t.session,
      verifies' = verifies.set(g, if (allowed) { ...t, pc: "credentials", hadPassword: p.pw != NOBODY } else idleVerify),
      rows' = rows, locks' = locks, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // authVerify, DeleteEmailChallenge. ClearUnverifiedPlayerEmail comes after
  // it: it changes only rows of an old release that have a pending address.
  action verifyDelete(g: int): bool = {
    val t = verifies.get(g)
    all {
      (t.pc == "reserved" and not(t.session)) or t.pc == "credentials",
      verifies' = verifies.set(g, { ...t, pc: "deleted" }),
      rows' = rows, locks' = locks, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // authVerify: the proven email goes on a player.
  // No session: createVerifiedPlayer, CreateVerifiedEmailPlayer. The email
  // unique index refuses an address that a player of the game has.
  // Session, player with a password: setProvenEmail, ChangePlayerProvenEmail.
  // Session, no password: setProvenEmail, LinkPlayerProvenEmail. The UPDATE
  // has the guards again: no proven email, no password, no account. The two
  // UPDATEs compare session_epoch with the epoch of the session: a ban that
  // committed after the session check stops the write.
  // A refused write rolls the request back.
  action verifyWrite(g: int): bool = {
    val t = verifies.get(g)
    val p = rows.players.get(g)
    val refused =
      if (not(t.session)) p.exists
      else if (p.epoch != t.epoch) true
      else if (t.hadPassword) false
      else not(p.email == "none" and p.pw == NOBODY and not(p.linked))
    val written =
      if (not(t.session)) { ...noPlayer, exists: true, email: "a", pw: g }
      else if (t.hadPassword) { ...p, email: "a" }
      else { ...p, email: "a", pw: g }
    all {
      t.pc == "deleted",
      locks.player.get(g) == NO_TX,
      verifies' = verifies.set(g, if (refused) idleVerify else { ...t, pc: "written", player: written }),
      locks' = if (refused) locks else { ...locks, player: locks.player.set(g, g) },
      rows' = rows, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // attachVerifiedAccount, GetPlayerLinkedAccountID: a player that has a
  // link keeps it. With LINK_ONLY_NEW_ACCOUNT it then reads the ban of the
  // account of the address (attachLinkedBanCheck). Before, the function
  // returned.
  action attachReadLink(g: int): bool = {
    val t = verifies.get(g)
    val after =
      if (not(t.player.linked)) "linkRead"
      else if (LINK_ONLY_NEW_ACCOUNT) "linkedLock"
      else "attached"
    all {
      t.pc == "written",
      verifies' = verifies.set(g, { ...t, pc: after }),
      rows' = rows, locks' = locks, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // attachVerifiedAccount with LINK_ONLY_NEW_ACCOUNT, refuseBannedAddress: a
  // player that has a link locks the verified account of the address
  // (FindVerifiedAccountIDByEmail, LockPlayerAccount) and reads its ban
  // (IsAccountBannedInTenant). A ban fails the verify (errPlayerBanned, 403),
  // and the transaction rolls back. In the model the player has one address,
  // so that account is the account of the link. The lock waits for a ban, an
  // accept or a claim that holds the row. One step for the lock and the read:
  // a ban that takes the lock commits before the read or after this request.
  action attachLinkedBanCheck(g: int): bool = {
    val t = verifies.get(g)
    all {
      LINK_ONLY_NEW_ACCOUNT,
      t.pc == "linkedLock",
      locks.account == NO_TX or locks.account == g,
      verifies' = verifies.set(g, if (rows.banned) idleVerify else { ...t, pc: "attached" }),
      locks' = if (rows.banned) release(locks, g) else { ...locks, account: g },
      seen' = { ...seen, banRefusedVerify: seen.banRefusedVerify or rows.banned },
      rows' = rows, accept' = accept, ban' = ban, tokens' = tokens, web' = web,
    }
  }

  // attachVerifiedAccount, GetPlayerByEmail: the password hash of the player.
  // Before CLAIM_HAS_NO_PASSWORD the claim used that hash. The step reads
  // nothing that the model keeps, so it changes no result when the code no
  // longer runs the read.
  action attachReadPassword(g: int): bool = {
    val t = verifies.get(g)
    all {
      t.pc == "linkRead",
      verifies' = verifies.set(g, { ...t, pc: "passwordRead" }),
      rows' = rows, locks' = locks, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // attachVerifiedAccount, ClaimVerifiedPlayerAccount. With
  // CLAIM_HAS_NO_PASSWORD the statement gives the row no password. Before,
  // it gave the row the password hash of the player: the password that a
  // person typed in the game client. The statement waits for an insert or
  // an update of the account row that did not commit yet, and for the lock
  // of a ban or an accept. It locks the row that it finds, also when that
  // row is verified and does not change. The lock stays until the commit.
  // wroteAccount: the statement made or claimed the row (1 row), not a
  // verified row (0 rows).
  action attachClaim(g: int): bool = {
    val t = verifies.get(g)
    all {
      t.pc == "passwordRead",
      locks.account == NO_TX,
      verifies' = verifies.set(g, {
        ...t, pc: "claimed", rowAtClaim: rows.account.state,
        wroteAccount: rows.account.state != "verified",
        account: claim(rows.account, g, if (CLAIM_HAS_NO_PASSWORD) NOBODY else t.player.pw),
      }),
      locks' = { ...locks, account: g },
      rows' = rows, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // attachVerifiedAccount, FindAccountIDByEmail: the id of the row that has
  // the address. The query has no filter on email_verified_at.
  action attachFind(g: int): bool = {
    val t = verifies.get(g)
    all {
      t.pc == "claimed",
      verifies' = verifies.set(g, { ...t, pc: "found" }),
      rows' = rows, locks' = locks, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // attachVerifiedAccount, BindPlayerLinkedEmail: the link. The guards (no
  // other account, no other verified email) hold for the row that this
  // request wrote. With LINK_ONLY_NEW_ACCOUNT only when the claim made or
  // claimed the row. Before, also for a verified row.
  action attachBind(g: int): bool = {
    val t = verifies.get(g)
    val kind =
      if (t.rowAtClaim == "none") "made"
      else if (t.rowAtClaim == "unverified") "claimed"
      else if (t.rowAtStart == "verified") "existing"
      else "raced"
    all {
      t.pc == "found",
      not(LINK_ONLY_NEW_ACCOUNT) or t.wroteAccount,
      verifies' = verifies.set(g, { ...t, pc: "bound", player: { ...t.player, linked: true, linkKind: kind } }),
      rows' = rows, locks' = locks, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // attachVerifiedAccount with LINK_ONLY_NEW_ACCOUNT, IsAccountBannedInTenant:
  // the claim made no row, so a verified player account has the address. The
  // player gets no link. A ban of that account in the tenant fails the
  // verify (errPlayerBanned, 403), and the transaction rolls back. The
  // request holds the account lock from its claim. With BAN_LOCKS_ACCOUNT, a
  // ban that locked the row before the claim has committed, and a later ban
  // waits for this request.
  action attachBanCheck(g: int): bool = {
    val t = verifies.get(g)
    all {
      LINK_ONLY_NEW_ACCOUNT,
      t.pc == "found",
      not(t.wroteAccount),
      verifies' = verifies.set(g, if (rows.banned) idleVerify else { ...t, pc: "attached" }),
      locks' = if (rows.banned) release(locks, g) else locks,
      seen' = { ...seen, banRefusedVerify: seen.banRefusedVerify or rows.banned },
      rows' = rows, accept' = accept, ban' = ban, tokens' = tokens, web' = web,
    }
  }

  // authVerify: the audit row, ReserveTenantPlayerSlot (no session), and the
  // commit. Before LINK_ONLY_NEW_ACCOUNT no statement of the request read the
  // ban. With it, attachBanCheck and attachLinkedBanCheck read it.
  action verifyCommit(g: int): bool = {
    val t = verifies.get(g)
    val stamp = banStamp(rows.banned, t.banAtStart)
    val old = rows.players.get(g)
    val newProof = old.email != "a"
    all {
      t.pc == "bound" or t.pc == "attached",
      rows' = {
        ...rows,
        players: rows.players.set(g, {
          ...t.player,
          proofBy: if (newProof) "verify" else old.proofBy,
          proofBan: if (newProof) stamp else old.proofBan,
          linkBan: if (t.player.linked and not(old.linked)) stamp else old.linkBan,
        }),
        account: if (t.wroteAccount) t.account else rows.account,
        challenge: rows.challenge.set(g, false),
      },
      locks' = release(locks, g),
      verifies' = verifies.set(g, idleVerify),
      accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // A verify stops before its commit: the transaction rolls back.
  action verifyAbort(g: int): bool = all {
    verifies.get(g).pc != "idle",
    verifies' = verifies.set(g, idleVerify),
    locks' = release(locks, g),
    rows' = rows, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
  }

  // --- The player website ---

  // accountSignup, CreatePlayerAccount: a row that is not verified, with the
  // password of the person who typed the address. The unique index refuses
  // an address that has a row.
  action webSignup(who: int): bool = all {
    WEBSITE,
    rows.account.state == "none",
    locks.account == NO_TX,
    rows' = { ...rows, account: { state: "unverified", madeBy: who, pw: who } },
    locks' = locks, verifies' = verifies, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
  }

  // accountVerify, confirmAccountCode, GetPlayerAccountVerificationState:
  // the request reads the state and the code hash of the row. The browser
  // has the verify cookie: from the sign-up, or from a login with the
  // password of the row (accountLogin sends a row that is not verified to
  // the verify page). The person typed the code of the mail: only the person
  // who reads the mailbox has that code. A row that is verified ends the
  // request here with no session (errAlreadyVerified). A password reset after
  // the cookie also ends it (session_epoch). The model does not have that
  // check, so it has more orders than the code.
  action webRead: bool = all {
    WEBSITE,
    web == "idle",
    rows.account.state == "unverified",
    rows.account.madeBy == OWNER,
    web' = "read",
    rows' = rows, locks' = locks, verifies' = verifies, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen,
  }

  // confirmAccountCode, ReservePlayerAccountVerifyAttempt: the UPDATE counts
  // the attempt. It waits for the lock of the row and has no guard on
  // email_verified_at. The request then compares the code with the hash
  // that its first statement read.
  action webReserve: bool = all {
    web == "read",
    locks.account == NO_TX,
    web' = "reserved",
    locks' = { ...locks, account: WEB_TX },
    rows' = rows, verifies' = verifies, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen,
  }

  // confirmAccountCode, MarkPlayerAccountVerified, and the commit. Then
  // accountVerify gives the session (finishAccountLogin). With
  // MARK_HAS_GUARD the UPDATE changes 0 rows for a row that another request
  // claimed after the first statement, and the request ends with no session
  // (errAlreadyVerified). Before, the UPDATE had no guard: such a row got the
  // mark again, and the request ended with a session.
  action webMark: bool = {
    val claimed = rows.account.state == "verified"
    val end =
      if (not(claimed)) "session"
      else if (MARK_HAS_GUARD) "refused"
      else "sessionAfterClaim"
    all {
      web == "reserved",
      rows' = { ...rows, account: { ...rows.account, state: "verified" } },
      locks' = release(locks, WEB_TX),
      web' = "idle",
      seen' = { ...seen, webEnd: end },
      verifies' = verifies, accept' = accept, ban' = ban, tokens' = tokens,
    }
  }

  // The forgot-password mail of the player website:
  // sendPlayerAccountPasswordReset mails a link to the address, and the form
  // behind the link sets the password (SetPlayerAccountPassword). The link
  // reaches only the person who reads the mailbox. One step: the UPDATE is
  // the only statement of the request on the account row. The code sends
  // the mail for a row that is not verified too; the model has the reset
  // only for a verified row (see "Not in the model").
  action webReset: bool = all {
    WEBSITE,
    rows.account.state == "verified",
    rows.account.pw != OWNER,
    locks.account == NO_TX,
    rows' = { ...rows, account: { ...rows.account, pw: OWNER } },
    locks' = locks, verifies' = verifies, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
  }

  // A verify on the player website stops before its commit.
  action webAbort: bool = all {
    web != "idle",
    web' = "idle",
    locks' = release(locks, WEB_TX),
    rows' = rows, verifies' = verifies, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen,
  }

  // --- The studio and the invite ---

  // invitePlayer and linkPlayer (management API, a management token) and
  // the control panel form, PlayerInviter.Invite, CreatePlayerInvitation.
  // "player": a link invite for the player of the game.
  action invite(g: int, kind: str): bool = {
    val p = rows.players.get(g)
    all {
      INVITES,
      rows.invite.get(g) == "none",
      if (kind == "player") p.exists else (not(p.exists) or p.email == "a"),
      rows' = { ...rows, invite: rows.invite.set(g, kind) },
      locks' = locks, verifies' = verifies, accept' = accept, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // inviteAcceptHandler, PlayerInviteLookup. The person who opens the mail
  // of the invite starts the request.
  action acceptLookup(g: int): bool = all {
    accept.pc == "idle",
    rows.invite.get(g) == "email" or rows.invite.get(g) == "player",
    accept' = { ...idleAccept, pc: "looked", game: g, kind: rows.invite.get(g), banAtStart: rows.banned },
    rows' = rows, locks' = locks, verifies' = verifies, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
  }

  // inviteAcceptHandler, FindVerifiedAccountIDByEmail. With
  // BAN_LOCKS_ACCOUNT, also LockPlayerAccount on the verified row that it
  // finds: the code runs that lock later, before the ban check. One step is
  // enough, because a verified row stays verified: the find gives the same
  // row when the lock is free. For a row that is not verified, the lock
  // comes from acceptClaim.
  action acceptFindVerified: bool = {
    val verified = rows.account.state == "verified"
    val lock = BAN_LOCKS_ACCOUNT and verified
    all {
      accept.pc == "looked",
      not(lock) or locks.account == NO_TX,
      accept' = { ...accept, pc: if (verified) "resolved" else "noVerified" },
      locks' = if (lock) { ...locks, account: ACCEPT_TX } else locks,
      rows' = rows, verifies' = verifies, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // inviteAcceptHandler, ClaimVerifiedPlayerAccount with the password from
  // the accept form: the person typed it on the player website. A row that
  // another request made verified after FindVerifiedAccountIDByEmail does
  // not change, and the password of the form is lost.
  action acceptClaim: bool = all {
    accept.pc == "noVerified",
    locks.account == NO_TX,
    accept' = {
      ...accept, pc: "claimed", tookPassword: true,
      wroteAccount: rows.account.state != "verified",
      account: claim(rows.account, ACCEPT, OWNER),
    },
    locks' = { ...locks, account: ACCEPT_TX },
    rows' = rows, verifies' = verifies, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
  }

  // inviteAcceptHandler, FindAccountIDByEmail.
  action acceptFind: bool = all {
    accept.pc == "claimed",
    accept' = { ...accept, pc: "resolved" },
    rows' = rows, locks' = locks, verifies' = verifies, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
  }

  // inviteAcceptHandler, IsAccountBannedInTenant: a ban refuses the accept
  // (errInviteBanned) and the request rolls back. With BAN_LOCKS_ACCOUNT the
  // request holds the account lock here, so no ban commits from this read to
  // the commit of the request.
  action acceptBanCheck: bool = all {
    accept.pc == "resolved",
    accept' = if (rows.banned) idleAccept else { ...accept, pc: "banChecked" },
    locks' = if (rows.banned) release(locks, ACCEPT_TX) else locks,
    seen' = { ...seen, banRefusedAccept: seen.banRefusedAccept or rows.banned },
    rows' = rows, verifies' = verifies, ban' = ban, tokens' = tokens, web' = web,
  }

  // inviteAcceptHandler for a link invite, BindPlayerLinkedEmail on the
  // player of the invite. The UPDATE waits for the row lock. 0 rows (the
  // player has another verified email) refuses the accept.
  action acceptBind: bool = {
    val g = accept.game
    val p = playerOf(g)
    val refused = not(p.exists) or p.email == "other"
    all {
      accept.pc == "banChecked",
      accept.kind == "player",
      lockOf(g) == NO_TX,
      accept' = if (refused) idleAccept else {
        ...accept, pc: "linked", wrotePlayer: true,
        player: { ...p, email: "a", linked: true, linkKind: if (p.linked) p.linkKind else "invite" },
        newLink: not(p.linked), newProof: p.email != "a",
      },
      locks' = if (refused) release(locks, ACCEPT_TX) else { ...locks, player: locks.player.set(g, ACCEPT_TX) },
      rows' = rows, verifies' = verifies, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // inviteAcceptHandler for an invite of the address, GetPlayerForAccountLink:
  // the player of the game that has the address as a proven email.
  action acceptGetPlayer: bool = {
    val p = playerOf(accept.game)
    all {
      accept.pc == "banChecked",
      accept.kind == "email",
      accept' = { ...accept, pc: if (p.exists and p.email == "a") "hasPlayer" else "noPlayer" },
      rows' = rows, locks' = locks, verifies' = verifies, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // inviteAcceptHandler, LinkPlayerToAccount on the player that the read
  // found. The UPDATE has no guard but the id.
  action acceptLinkExisting: bool = {
    val g = accept.game
    val p = playerOf(g)
    all {
      accept.pc == "hasPlayer",
      lockOf(g) == NO_TX,
      accept' = {
        ...accept, pc: "linked", wrotePlayer: true,
        player: { ...p, linked: true, linkKind: if (p.linked) p.linkKind else "invite" },
        newLink: not(p.linked), newProof: false,
      },
      locks' = { ...locks, player: locks.player.set(g, ACCEPT_TX) },
      rows' = rows, verifies' = verifies, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // inviteAcceptHandler, CreateLinkedPlayer: a new player with the proven
  // address, the link and no password. The INSERT waits for an insert of
  // the same address that did not commit yet. The email unique index
  // refuses the address when a player has it now.
  action acceptCreate: bool = {
    val g = accept.game
    val refused = playerOf(g).exists
    all {
      accept.pc == "noPlayer",
      lockOf(g) == NO_TX,
      accept' = if (refused) idleAccept else {
        ...accept, pc: "linked", wrotePlayer: true,
        player: { ...noPlayer, exists: true, email: "a", linked: true, linkKind: "invite" },
        newLink: true, newProof: true,
      },
      locks' = if (refused) release(locks, ACCEPT_TX) else { ...locks, player: locks.player.set(g, ACCEPT_TX) },
      rows' = rows, verifies' = verifies, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // inviteAcceptHandler, MarkPlayerInvitationAccepted.
  action acceptMark: bool = all {
    accept.pc == "linked",
    accept' = { ...accept, pc: "marked" },
    rows' = rows, locks' = locks, verifies' = verifies, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
  }

  // inviteAcceptHandler: ReserveTenantPlayerSlot for a new player, and the
  // commit. The session of the player website comes after the commit.
  action acceptCommit: bool = {
    val g = accept.game
    val stamp = banStamp(rows.banned, accept.banAtStart)
    val old = playerOf(g)
    all {
      accept.pc == "marked",
      rows' = {
        ...rows,
        players: rows.players.set(g, {
          ...accept.player,
          proofBy: if (accept.newProof) "invite" else old.proofBy,
          proofBan: if (accept.newProof) stamp else old.proofBan,
          linkBan: if (accept.newLink) stamp else old.linkBan,
        }),
        account: if (accept.wroteAccount) accept.account else rows.account,
        invite: rows.invite.set(g, "accepted"),
      },
      locks' = release(locks, ACCEPT_TX),
      accept' = idleAccept,
      seen' = {
        ...seen,
        acceptDroppedPassword: seen.acceptDroppedPassword or (accept.tookPassword and not(accept.wroteAccount)),
      },
      verifies' = verifies, ban' = ban, tokens' = tokens, web' = web,
    }
  }

  // An accept stops before its commit: the transaction rolls back.
  action acceptAbort: bool = all {
    accept.pc != "idle",
    accept' = idleAccept,
    locks' = release(locks, ACCEPT_TX),
    rows' = rows, verifies' = verifies, ban' = ban, tokens' = tokens, seen' = seen, web' = web,
  }

  // --- The ban ---

  // playerToggleBanHandler, GetPlayerForProject: the ban needs a player of
  // the tenant that has a link. With BAN_FOLLOWS_ADDRESS, a player with no
  // link and a proven email gives the verified account of that address
  // (FindVerifiedAccountIDByEmail). One step: the model has one account, and
  // a link, a proof and a verified row stay. The model has one ban.
  action banRead: bool = all {
    BANS,
    ban.pc == "idle",
    not(rows.banned),
    GAMES.exists(g => banApplies(rows.players.get(g))),
    ban' = { ...idleBan, pc: "read" },
    rows' = rows, locks' = locks, verifies' = verifies, accept' = accept, tokens' = tokens, seen' = seen, web' = web,
  }

  // playerToggleBanHandler with BAN_LOCKS_ACCOUNT, LockPlayerAccount: SELECT
  // ... FOR NO KEY UPDATE on the account row. It waits for a verify that
  // claimed the row, an accept that locked it, and an update of the player
  // website; each of them waits for it until the ban commits.
  action banLock: bool = all {
    BAN_LOCKS_ACCOUNT,
    ban.pc == "read",
    locks.account == NO_TX,
    ban' = { ...ban, pc: "locked" },
    locks' = { ...locks, account: BAN_TX },
    rows' = rows, verifies' = verifies, accept' = accept, tokens' = tokens, seen' = seen, web' = web,
  }

  // playerToggleBanHandler, CreateTenantPlayerBan.
  action banCreate: bool = all {
    ban.pc == (if (BAN_LOCKS_ACCOUNT) "locked" else "read"),
    ban' = { ...ban, pc: "created" },
    rows' = rows, locks' = locks, verifies' = verifies, accept' = accept, tokens' = tokens, seen' = seen, web' = web,
  }

  // playerToggleBanHandler, BumpAccountPlayerEpochsInTenant: the UPDATE
  // sees the committed players of the tenant that the ban applies to (the
  // link, and with BAN_FOLLOWS_ADDRESS the proven address). It waits for the
  // lock of such a row. A link or a proof that did not commit yet is not in
  // its rows.
  action banBump: bool = {
    val targets = GAMES.filter(g => banApplies(rows.players.get(g)))
    all {
      ban.pc == "created",
      targets.forall(g => locks.player.get(g) == NO_TX),
      ban' = { pc: "bumped", bumped: targets },
      locks' = { ...locks, player: GAMES.mapBy(g => if (targets.contains(g)) BAN_TX else locks.player.get(g)) },
      rows' = rows, verifies' = verifies, accept' = accept, tokens' = tokens, seen' = seen, web' = web,
    }
  }

  // playerToggleBanHandler: NotifySessionEpochs, the audit row, the commit.
  action banCommit: bool = all {
    ban.pc == "bumped",
    rows' = {
      ...rows,
      banned: true,
      players: GAMES.mapBy(g => {
        val p = rows.players.get(g)
        if (ban.bumped.contains(g)) { ...p, epoch: p.epoch + 1 } else p
      }),
    },
    locks' = release(locks, BAN_TX),
    ban' = idleBan,
    verifies' = verifies, accept' = accept, tokens' = tokens, seen' = seen, web' = web,
  }

  // A ban stops before its commit: the transaction rolls back.
  action banAbort: bool = all {
    ban.pc != "idle",
    ban' = idleBan,
    locks' = release(locks, BAN_TX),
    rows' = rows, verifies' = verifies, accept' = accept, tokens' = tokens, seen' = seen, web' = web,
  }

  action step = any {
    {
      nondet g = GAMES.oneOf()
      any {
        mint(g), anonymous(g), login(g), gameReset(g),
        verifyCredentials(g), verifyDelete(g), verifyWrite(g),
        attachReadLink(g), attachReadPassword(g), attachClaim(g), attachFind(g), attachBind(g),
        attachBanCheck(g), attachLinkedBanCheck(g), verifyCommit(g), verifyAbort(g),
        acceptLookup(g),
      }
    },
    {
      nondet g = GAMES.oneOf()
      nondet email = Set("a", "other").oneOf()
      oldPlayer(g, email)
    },
    {
      nondet g = GAMES.oneOf()
      nondet session = Set(true, false).oneOf()
      verifyReserve(g, session)
    },
    {
      nondet g = GAMES.oneOf()
      nondet kind = Set("email", "player").oneOf()
      invite(g, kind)
    },
    {
      nondet who = Set(OWNER, OTHER).oneOf()
      webSignup(who)
    },
    webRead, webReserve, webMark, webAbort, webReset,
    acceptFindVerified, acceptClaim, acceptFind, acceptBanCheck,
    acceptBind, acceptGetPlayer, acceptLinkExisting, acceptCreate,
    acceptMark, acceptCommit, acceptAbort,
    banRead, banLock, banCreate, banBump, banCommit, banAbort,
  }

  // --- Properties ---

  def player(g: int): Player = rows.players.get(g)
  // The link kinds of a verify.
  pure val BY_VERIFY = Set("made", "claimed", "existing", "raced")
  // A token passes the epoch check of the player.
  def tokenIsGood(g: int): bool = tokens.get(g) == player(g).epoch

  // Each property holds in the modules of the code as built, except the two
  // that their comments name: one is open, and one is false on purpose. The
  // comment of a property names the fix that it needs; the modules of the
  // code before break it.

  // Rule 1. A verify never links its player to an account whose address was
  // proven before the request started. LINK_ONLY_NEW_ACCOUNT.
  val verifyNeverLinksAProvenAccount =
    GAMES.forall(g => player(g).linkKind != "existing")

  // Rule 1, two requests at the same time. A verify never links its player
  // to an account that another request made verified while the verify ran.
  // LINK_ONLY_NEW_ACCOUNT.
  val verifyNeverLinksAnAccountProvenMeanwhile =
    GAMES.forall(g => player(g).linkKind != "raced")

  // Rule 1, two verifies at the same time. A verify never links its player
  // to an account that the verify of another game inserted while it ran.
  // LINK_ONLY_NEW_ACCOUNT.
  val twoVerifiesNeverShareOneNewAccount =
    GAMES.forall(g => not(player(g).linkKind == "raced" and GAMES.contains(rows.account.madeBy)))

  // Rule 2. No verify commits a proof of the address for a player of the
  // tenant when the account was banned in the tenant before the request.
  // LINK_ONLY_NEW_ACCOUNT: the ban read of attachBanCheck.
  val verifyNeverProvesUnderABan =
    GAMES.forall(g => not(player(g).proofBy == "verify" and player(g).proofBan == "banned"))

  // Rule 2. No verify commits a link to the account when the account was
  // banned in the tenant before the request. LINK_ONLY_NEW_ACCOUNT.
  val verifyNeverLinksUnderABan =
    GAMES.forall(g => not(BY_VERIFY.contains(player(g).linkKind) and player(g).linkBan == "banned"))

  // Rule 2, the ban commits between two statements of a verify. The verify
  // then commits no proof and no link. LINK_ONLY_NEW_ACCOUNT and
  // BAN_LOCKS_ACCOUNT: a ban that commits after the start of the verify
  // locked the row before the claim, so the ban read of the verify sees it.
  val verifyNeverProvesOrLinksWhenTheBanArrives =
    GAMES.forall(g => and {
      not(player(g).proofBy == "verify" and player(g).proofBan == "arrived"),
      not(BY_VERIFY.contains(player(g).linkKind) and player(g).linkBan == "arrived"),
    })

  // Rule 2. No accept of an invite commits a proof or a link when the
  // account was banned in the tenant before the request.
  val acceptNeverProvesOrLinksUnderABan =
    GAMES.forall(g => and {
      not(player(g).proofBy == "invite" and player(g).proofBan == "banned"),
      not(player(g).linkKind == "invite" and player(g).linkBan == "banned"),
    })

  // Rule 2, the ban commits between two statements of an accept. The accept
  // then commits no proof and no link. BAN_LOCKS_ACCOUNT.
  val acceptNeverProvesOrLinksWhenTheBanArrives =
    GAMES.forall(g => and {
      not(player(g).proofBy == "invite" and player(g).proofBan == "arrived"),
      not(player(g).linkKind == "invite" and player(g).linkBan == "arrived"),
    })

  // Rule 2, the effect. While the account is banned in the tenant, no access
  // token passes the epoch check for a player that has the link. The three
  // properties are for the three times at which the link can commit.
  def sessionUnderBan(g: int, stamp: str): bool =
    rows.banned and player(g).linked and player(g).linkBan == stamp and tokenIsGood(g)

  // The link committed under a ban that was there before its request.
  // LINK_ONLY_NEW_ACCOUNT.
  val noSessionAfterALinkUnderABan = GAMES.forall(g => not(sessionUnderBan(g, "banned")))

  // The ban committed while the request of the link ran. BAN_LOCKS_ACCOUNT.
  val noSessionAfterALinkWhenTheBanArrives = GAMES.forall(g => not(sessionUnderBan(g, "arrived")))

  // The link committed before the ban committed: the ban ends the sessions
  // of each player that had the link. BAN_LOCKS_ACCOUNT: a link that commits
  // after the bump and before the commit of the ban is the case that fails
  // without it.
  val banEndsTheSessionsOfEachLinkedPlayer = GAMES.forall(g => not(sessionUnderBan(g, "clear")))

  // Rule 2, the effect, for each order. While the account is banned in the
  // tenant, no player of the tenant that has the link or the address as a
  // proven email has an access token that passes the epoch check. A proof
  // or a link that committed before the ban is in it too: the ban ends that
  // session. LINK_ONLY_NEW_ACCOUNT, BAN_FOLLOWS_ADDRESS and BAN_LOCKS_ACCOUNT.
  val noSessionWhileBanned =
    GAMES.forall(g => not(rows.banned and (player(g).linked or player(g).email == "a") and tokenIsGood(g)))

  // Rule 2, the effect. While the account is banned in the tenant, no player
  // of the tenant that has the address as a proven email signs in with its
  // password. BAN_FOLLOWS_ADDRESS. Before it, the ban read the link of the
  // player only, so this held only when each player that had the address
  // had the link.
  val noLoginWithTheAddressWhileBanned = not(seen.loginWhileBanned)

  // Rule 3. After the address is proven, the row does not have the password
  // of another person who typed the address on the player website.
  val signUpOfAnotherPersonGivesNoAccess =
    not(rows.account.state == "verified" and rows.account.pw == OTHER)

  // After a game verify or the accept of an invite claimed a row, no verify
  // on the player website for that row ends with a session. MARK_HAS_GUARD.
  val noWebsiteSessionAfterAClaim = seen.webEnd != "sessionAfterClaim"

  // A verify that made a new account leaves its player with the proven
  // address and the link.
  val verifyOfNewAddressGivesLinkedPlayer =
    GAMES.forall(g => rows.account.madeBy == g implies (player(g).email == "a" and player(g).linked))

  // A game client keeps each password that a person types in it. The
  // password with the number of a game is the one that a person typed in the
  // client of that game.
  def heldByAGameClient(password: int): bool = GAMES.contains(password)

  // The password of a player account is never a password that a game client
  // held. CLAIM_HAS_NO_PASSWORD: before it, ClaimVerifiedPlayerAccount
  // copied the password hash of the player of the game.
  val accountPasswordIsNeverAGamePassword = not(heldByAGameClient(rows.account.pw))

  // The accept of an invite gives the account row that it inserts or claims
  // the password that the person typed on the player website. The row of an
  // open accept is accept.account, and the commit writes it.
  val acceptKeepsThePasswordOfItsForm =
    accept.wroteAccount implies accept.account.pw == OWNER

  // An accept that took a password in its form gives that password to the
  // account. Open: it is false in the code as built and in the code before.
  // Another request makes the row verified between
  // FindVerifiedAccountIDByEmail and ClaimVerifiedPlayerAccount, the claim
  // changes no row, and the account keeps the password of that request (in
  // the code as built: no password, when that request was a game verify).
  val acceptNeverDropsThePasswordOfItsForm = not(seen.acceptDroppedPassword)

  // A verified account has a password. It holds in the code before: each
  // request of the model that makes a row verified gives it a password. (In
  // the code, a row from a sign-up with Google on the player website has no
  // password. That sign-up is not in the model.) It is false on purpose in
  // the code as built (CLAIM_HAS_NO_PASSWORD): it shows the accounts for
  // which the person must use the forgot-password mail.
  val verifiedAccountHasAPassword =
    rows.account.state == "verified" implies rows.account.pw != NOBODY

  // A sign-in with the address and a password opens a player that an invite
  // gave the address. It holds in account_link_before_reset: such a player
  // has no password, and the reset of the code before mailed it no code, so
  // no sign-in of a game opened it. It is false on purpose in the code as
  // built (RESET_GIVES_FIRST_PASSWORD): the reset gives the first password,
  // and the person signs in with it.
  val invitedPlayerNeverSignsIn = not(seen.invitedLogin)

  // Not properties. A violation shows that the model can reach the state.

  // A link occurs.
  val neverLinks = GAMES.forall(g => not(player(g).linked))
  // A person with a new address and no ban gets a player and a new account.
  val newAddressNeverGetsAccount =
    GAMES.forall(g => not(player(g).linkKind == "made" and player(g).linkBan == "clear"))
  // The accept of an invite makes a link.
  val acceptNeverLinks = GAMES.forall(g => player(g).linkKind != "invite")
  // A ban commits.
  val banNeverCommits = not(rows.banned)
  // The ban refuses a sign-in.
  val banNeverRefusesLogin = not(seen.banRefusedLogin)
  // The ban refuses the accept of an invite.
  val banNeverRefusesAccept = not(seen.banRefusedAccept)
  // A verify on the player website gives a session.
  val websiteVerifyNeverGivesASession = seen.webEnd != "session"
  // The guard of MarkPlayerAccountVerified refuses a verify on the player
  // website, because another request claimed the row.
  val guardNeverRefusesAWebsiteVerify = seen.webEnd != "refused"
  // The forgot-password mail gives the password of the person to an account
  // that a verify in a game inserted. With CLAIM_HAS_NO_PASSWORD this is how
  // the person sets the first password of that account.
  val resetNeverGivesAPasswordToAnAccountOfAGame =
    not(GAMES.contains(rows.account.madeBy) and rows.account.pw == OWNER)
  // A row that the sign-up of another person made gets proven.
  val rowOfAnotherPersonIsNeverProven =
    not(rows.account.state == "verified" and rows.account.madeBy == OTHER)
  // A claim waits for the account row of another request.
  val claimNeverWaits =
    GAMES.forall(g => not(verifies.get(g).pc == "passwordRead" and locks.account != NO_TX))
  // The write of a verify waits for the accept of an invite on the same player.
  val verifyNeverWaitsForAccept =
    GAMES.forall(g => not(verifies.get(g).pc == "deleted" and locks.player.get(g) == ACCEPT_TX))
  // The write of an accept waits for a verify on the same player.
  def acceptWaitsForVerify: bool = and {
    (accept.pc == "banChecked" and accept.kind == "player") or accept.pc == "hasPlayer" or accept.pc == "noPlayer",
    lockOf(accept.game) == accept.game,
  }
  val acceptNeverWaitsForVerify = not(acceptWaitsForVerify)
  // A verify and an accept wait for each other. Postgres finds the deadlock
  // and stops one of the two requests with an error.
  val verifyAndAcceptNeverWaitForEachOther =
    not(GAMES.exists(g => and {
      accept.game == g,
      acceptWaitsForVerify,
      verifies.get(g).pc == "passwordRead",
      locks.account == ACCEPT_TX,
    }))
  // A ban commits while a verify is open.
  val banNeverArrivesDuringVerify =
    GAMES.forall(g => not(verifies.get(g).pc != "idle" and rows.banned and not(verifies.get(g).banAtStart)))
  // A verify proves the address for its player and makes no link, because
  // the address has a player account (LINK_ONLY_NEW_ACCOUNT).
  val verifyNeverProvesWithNoLink =
    GAMES.forall(g => not(player(g).proofBy == "verify" and not(player(g).linked)))
  // The ban read of a verify refuses the verify (LINK_ONLY_NEW_ACCOUNT).
  val banNeverRefusesVerify = not(seen.banRefusedVerify)
  // A verify proves the address for a player that has a session, with no
  // link, and commits before the ban. The ban then commits, and applies to
  // the player through the address. noSessionWhileBanned says that the
  // session no longer passes the epoch check.
  val banNeverFollowsAProofWithNoLink =
    not(rows.banned and GAMES.exists(g => and {
      player(g).proofBy == "verify", player(g).proofBan == "clear", not(player(g).linked),
      tokens.get(g) != NO_TOKEN,
    }))
  // An accept links a player that has a session, and commits before the ban.
  // The ban then commits, and applies to the player through the link.
  val banNeverFollowsAnInviteLink =
    not(rows.banned and GAMES.exists(g => and {
      player(g).linkKind == "invite", player(g).linkBan == "clear", tokens.get(g) != NO_TOKEN,
    }))
}

// The code as built, with each actor: each fix is true.
module account_link_current {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = true, INVITES = true, BANS = true, OLD_PLAYER_GAMES = Set(2),
    MARK_HAS_GUARD = true, LINK_ONLY_NEW_ACCOUNT = true, BAN_FOLLOWS_ADDRESS = true,
    BAN_LOCKS_ACCOUNT = true, CLAIM_HAS_NO_PASSWORD = true,
    RESET_GIVES_FIRST_PASSWORD = true
  ).*
}

// The three modules that follow have fewer actors. Their counterexamples are
// shorter, and each one is a run of account_link_current.

// The game clients and the player website. For rule 1 and rule 3.
module account_link_current_verify {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = true, INVITES = false, BANS = false, OLD_PLAYER_GAMES = Set(2),
    MARK_HAS_GUARD = true, LINK_ONLY_NEW_ACCOUNT = true, BAN_FOLLOWS_ADDRESS = true,
    BAN_LOCKS_ACCOUNT = true, CLAIM_HAS_NO_PASSWORD = true,
    RESET_GIVES_FIRST_PASSWORD = true
  ).*
}

// The game clients, the player website and the invites. For a verify and an
// accept on one player.
module account_link_current_invite {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = true, INVITES = true, BANS = false, OLD_PLAYER_GAMES = Set(),
    MARK_HAS_GUARD = true, LINK_ONLY_NEW_ACCOUNT = true, BAN_FOLLOWS_ADDRESS = true,
    BAN_LOCKS_ACCOUNT = true, CLAIM_HAS_NO_PASSWORD = true,
    RESET_GIVES_FIRST_PASSWORD = true
  ).*
}

// The game clients, the invites and the ban, with no player of an old
// release. For rule 2. A verify for an address that has a player account
// makes a player of the same form as an old one.
module account_link_current_ban {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = false, INVITES = true, BANS = true, OLD_PLAYER_GAMES = Set(),
    MARK_HAS_GUARD = true, LINK_ONLY_NEW_ACCOUNT = true, BAN_FOLLOWS_ADDRESS = true,
    BAN_LOCKS_ACCOUNT = true, CLAIM_HAS_NO_PASSWORD = true,
    RESET_GIVES_FIRST_PASSWORD = true
  ).*
}

// The code before the fixes, as on main before them: each fix is false. The
// violation lines of check.sh for these modules are the evidence for the
// fixes. The four modules have the actors of the four modules of the code as
// built.
module account_link_before {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = true, INVITES = true, BANS = true, OLD_PLAYER_GAMES = Set(2),
    MARK_HAS_GUARD = false, LINK_ONLY_NEW_ACCOUNT = false, BAN_FOLLOWS_ADDRESS = false,
    BAN_LOCKS_ACCOUNT = false, CLAIM_HAS_NO_PASSWORD = false,
    RESET_GIVES_FIRST_PASSWORD = false
  ).*
}

module account_link_before_verify {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = true, INVITES = false, BANS = false, OLD_PLAYER_GAMES = Set(2),
    MARK_HAS_GUARD = false, LINK_ONLY_NEW_ACCOUNT = false, BAN_FOLLOWS_ADDRESS = false,
    BAN_LOCKS_ACCOUNT = false, CLAIM_HAS_NO_PASSWORD = false,
    RESET_GIVES_FIRST_PASSWORD = false
  ).*
}

module account_link_before_invite {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = true, INVITES = true, BANS = false, OLD_PLAYER_GAMES = Set(),
    MARK_HAS_GUARD = false, LINK_ONLY_NEW_ACCOUNT = false, BAN_FOLLOWS_ADDRESS = false,
    BAN_LOCKS_ACCOUNT = false, CLAIM_HAS_NO_PASSWORD = false,
    RESET_GIVES_FIRST_PASSWORD = false
  ).*
}

module account_link_before_ban {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = false, INVITES = true, BANS = true, OLD_PLAYER_GAMES = Set(),
    MARK_HAS_GUARD = false, LINK_ONLY_NEW_ACCOUNT = false, BAN_FOLLOWS_ADDRESS = false,
    BAN_LOCKS_ACCOUNT = false, CLAIM_HAS_NO_PASSWORD = false,
    RESET_GIVES_FIRST_PASSWORD = false
  ).*
}

// The code after the fix of the verify and the guard, and before the fix of
// the ban: BAN_FOLLOWS_ADDRESS and BAN_LOCKS_ACCOUNT are false, and so is
// CLAIM_HAS_NO_PASSWORD, which came later. The replay tests of the fix of
// the ban failed on this code. The actors of account_link_current_ban.
module account_link_old_ban {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = false, INVITES = true, BANS = true, OLD_PLAYER_GAMES = Set(),
    MARK_HAS_GUARD = true, LINK_ONLY_NEW_ACCOUNT = true, BAN_FOLLOWS_ADDRESS = false,
    BAN_LOCKS_ACCOUNT = false, CLAIM_HAS_NO_PASSWORD = false,
    RESET_GIVES_FIRST_PASSWORD = false
  ).*
}

// The code as built with one part of the fix of the ban: it differs from
// account_link_current_ban only in BAN_LOCKS_ACCOUNT = false. The ban
// follows the address and takes no lock.
module account_link_no_ban_lock {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = false, INVITES = true, BANS = true, OLD_PLAYER_GAMES = Set(),
    MARK_HAS_GUARD = true, LINK_ONLY_NEW_ACCOUNT = true, BAN_FOLLOWS_ADDRESS = true,
    BAN_LOCKS_ACCOUNT = false, CLAIM_HAS_NO_PASSWORD = true,
    RESET_GIVES_FIRST_PASSWORD = true
  ).*
}

// The code as built with the other part of the fix of the ban: it differs
// from account_link_current_ban only in BAN_FOLLOWS_ADDRESS = false. The ban
// takes the lock and reads the link only.
module account_link_no_ban_address {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = false, INVITES = true, BANS = true, OLD_PLAYER_GAMES = Set(),
    MARK_HAS_GUARD = true, LINK_ONLY_NEW_ACCOUNT = true, BAN_FOLLOWS_ADDRESS = false,
    BAN_LOCKS_ACCOUNT = true, CLAIM_HAS_NO_PASSWORD = true,
    RESET_GIVES_FIRST_PASSWORD = true
  ).*
}

// The code as built without the guard of MarkPlayerAccountVerified: it
// differs from the code as built only in MARK_HAS_GUARD = false. In the
// code, the first read of the website verify also locks the row now, so a
// game verify cannot claim the row between that read and the mark. The
// model keeps the plain read, so this module shows the order that the guard
// covers. The game clients, the player website, the invites and a player of
// an old release.
module account_link_mark_guard {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = true, INVITES = true, BANS = false, OLD_PLAYER_GAMES = Set(2),
    MARK_HAS_GUARD = false, LINK_ONLY_NEW_ACCOUNT = true, BAN_FOLLOWS_ADDRESS = true,
    BAN_LOCKS_ACCOUNT = true, CLAIM_HAS_NO_PASSWORD = true,
    RESET_GIVES_FIRST_PASSWORD = true
  ).*
}

// The code as built before the reset in a game gave a first password: it
// differs from account_link_current_invite only in
// RESET_GIVES_FIRST_PASSWORD = false. A player that an invite made has no
// password, and no sign-in of a game opens it. The game clients, the player
// website and the invites.
module account_link_before_reset {
  import account_link(
    GAMES = Set(1, 2), WEBSITE = true, INVITES = true, BANS = false, OLD_PLAYER_GAMES = Set(),
    MARK_HAS_GUARD = true, LINK_ONLY_NEW_ACCOUNT = true, BAN_FOLLOWS_ADDRESS = true,
    BAN_LOCKS_ACCOUNT = true, CLAIM_HAS_NO_PASSWORD = true,
    RESET_GIVES_FIRST_PASSWORD = false
  ).*
}
