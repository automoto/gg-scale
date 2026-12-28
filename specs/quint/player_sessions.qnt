// -*- mode: Bluespec; -*-

// Model of player sessions for one player: login, refresh-token rotation,
// logout, and the paths that revoke every session (change-password, password
// reset, refresh-token reuse). Sources: internal/httpapi/auth.go,
// internal/httpapi/auth_account.go, internal/httpapi/auth_password_reset.go
// and internal/db/queries/auth.sql.
//
// Transactions run at READ COMMITTED. Each statement is one step. A read sees
// committed rows only. A write to a locked row waits for the lock. A
// transaction can also stop at any point (abort).
//
// Not in the model: token expiry, bans, the epoch cache, more than one player.
module player_sessions {
  // Refresh needs sessions.session_generation = project_players.session_generation.
  const CHECK_GENERATION: bool
  // Change-password also bumps session_epoch (password reset does this).
  const CHANGE_PASSWORD_BUMPS_EPOCH: bool
  // Logout with a token that was rotated revokes every session, as refresh does.
  const LOGOUT_OF_ROTATED_IS_REUSE: bool

  pure val CLIENTS = Set(1, 2)
  pure val MAX_SESSIONS = 3
  pure val MAX_ERA = 2
  // sessions.session_generation IS NULL.
  pure val NO_GEN = -1

  type SessionState = Live | Rotated | LoggedOut | Killed
  // family and era are ghost fields. family: the login that started the
  // rotation chain. era: the number of committed revoke-all operations when
  // the credential behind this session was read.
  type Session = { gen: int, state: SessionState, family: int, era: int }
  type Player = { pwd: int, gen: int, epoch: int }
  // An access token: the session_epoch claim, and the ghost era.
  type Token = { epoch: int, era: int }
  // An open request. pc: "idle", "login" (player row read), "refresh" (session
  // read), "refreshLocked" (old session row locked), "changeRead" (password
  // compared), "revoke" (player row locked, RevokeActivePlayerSessions started).
  type Tx = {
    pc: str, sid: int, pwd: int, gen: int, epoch: int, era: int,
    snapshot: Set[int], newPwd: int, bump: bool, logoutFamily: int,
  }

  pure val idle: Tx = {
    pc: "idle", sid: 0, pwd: 0, gen: 0, epoch: 0, era: 0,
    snapshot: Set(), newPwd: 0, bump: false, logoutFamily: 0,
  }

  var player: Player
  var sessions: int -> Session
  // Session rows locked by a refresh that did not commit yet.
  var locked: Set[int]
  var playerLocked: bool
  var txs: int -> Tx
  var tokens: Set[Token]
  // Ghost: committed revoke-all operations.
  var era: int
  // Ghost: families for which a logout call returned success.
  var loggedOut: Set[int]

  pure def usable(s: Session, p: Player): bool =
    s.state == Live and (s.gen == NO_GEN or s.gen == p.gen)

  // The rows that the sessions UPDATE of RevokeActivePlayerSessions sees
  // when the statement starts.
  val liveIds = sessions.keys().filter(id => sessions.get(id).state == Live)
  val nextId = sessions.keys().size() + 1

  action init = all {
    player' = { pwd: 1, gen: 0, epoch: 0 },
    sessions' = Map(),
    locked' = Set(),
    playerLocked' = false,
    txs' = CLIENTS.mapBy(_ => idle),
    tokens' = Set(),
    era' = 0,
    loggedOut' = Set(),
  }

  // authLogin, GetPlayerByEmail: one row gives the password hash, the epoch
  // and the generation. The bcrypt compare comes after this read.
  action loginRead(c: int): bool = all {
    txs.get(c).pc == "idle",
    txs' = txs.set(c, { ...idle, pc: "login", gen: player.gen, epoch: player.epoch, era: era }),
    player' = player, sessions' = sessions, locked' = locked, playerLocked' = playerLocked,
    tokens' = tokens, era' = era, loggedOut' = loggedOut,
  }

  // authLogin, insertSession and commit, then mintSession.
  action loginCommit(c: int): bool = {
    val t = txs.get(c)
    all {
      t.pc == "login",
      nextId <= MAX_SESSIONS,
      sessions' = sessions.put(nextId, {
        gen: if (CHECK_GENERATION) t.gen else NO_GEN, state: Live, family: nextId, era: t.era,
      }),
      tokens' = tokens.union(Set({ epoch: t.epoch, era: t.era })),
      txs' = txs.set(c, idle),
      player' = player, locked' = locked, playerLocked' = playerLocked,
      era' = era, loggedOut' = loggedOut,
    }
  }

  // authRefresh, GetSessionByRefreshHash on a live session.
  action refreshRead(c: int, sid: int): bool = {
    val s = sessions.get(sid)
    all {
      txs.get(c).pc == "idle",
      s.gen == NO_GEN or s.gen == player.gen,
      s.state == Live,
      txs' = txs.set(c, { ...idle, pc: "refresh", sid: sid, gen: player.gen, epoch: player.epoch }),
      player' = player, sessions' = sessions, locked' = locked, playerLocked' = playerLocked,
      tokens' = tokens, era' = era, loggedOut' = loggedOut,
    }
  }

  // authRefresh, RevokeSession: UPDATE ... WHERE revoked_at IS NULL. It
  // waits for a row lock and checks the row again. 0 rows ends the request.
  action refreshLock(c: int): bool = {
    val t = txs.get(c)
    val stillLive = sessions.get(t.sid).state == Live
    all {
      t.pc == "refresh",
      not(locked.contains(t.sid)),
      txs' = txs.set(c, if (stillLive) { ...t, pc: "refreshLocked" } else idle),
      locked' = if (stillLive) locked.union(Set(t.sid)) else locked,
      player' = player, sessions' = sessions, playerLocked' = playerLocked,
      tokens' = tokens, era' = era, loggedOut' = loggedOut,
    }
  }

  // authRefresh, insertSession and commit, then mintSession.
  action refreshCommit(c: int): bool = {
    val t = txs.get(c)
    val old = sessions.get(t.sid)
    all {
      t.pc == "refreshLocked",
      nextId <= MAX_SESSIONS,
      sessions' = sessions.set(t.sid, { ...old, state: Rotated }).put(nextId, {
        gen: if (CHECK_GENERATION) t.gen else NO_GEN, state: Live, family: old.family, era: old.era,
      }),
      tokens' = tokens.union(Set({ epoch: t.epoch, era: old.era })),
      locked' = locked.exclude(Set(t.sid)),
      txs' = txs.set(c, idle),
      player' = player, playerLocked' = playerLocked, era' = era, loggedOut' = loggedOut,
    }
  }

  // The start of a revoke-all: the player row is locked and the sessions
  // UPDATE takes its snapshot.
  action startRevoke(c: int, newPwd: int, bump: bool, logoutFamily: int): bool = all {
    not(playerLocked),
    playerLocked' = true,
    txs' = txs.set(c, {
      ...idle, pc: "revoke", snapshot: liveIds, newPwd: newPwd, bump: bump, logoutFamily: logoutFamily,
    }),
    player' = player, sessions' = sessions, locked' = locked,
    tokens' = tokens, era' = era, loggedOut' = loggedOut,
  }

  // authRefresh with a token that rotation revoked: reuse detection.
  action refreshReplay(c: int, sid: int): bool = {
    val s = sessions.get(sid)
    all {
      txs.get(c).pc == "idle",
      s.gen == NO_GEN or s.gen == player.gen,
      s.state == Rotated,
      startRevoke(c, player.pwd, true, 0),
    }
  }

  // changePassword, playerCredentials: its own transaction. The epoch is the
  // one of the access token, which the middleware checked just before.
  action changeRead(c: int): bool = all {
    txs.get(c).pc == "idle",
    txs' = txs.set(c, { ...idle, pc: "changeRead", pwd: player.pwd, epoch: player.epoch }),
    player' = player, sessions' = sessions, locked' = locked, playerLocked' = playerLocked,
    tokens' = tokens, era' = era, loggedOut' = loggedOut,
  }

  // changePassword, UpdatePlayerPassword (compare-and-set on the hash that
  // was compared and on the epoch), then RevokeActivePlayerSessions.
  action changeStart(c: int): bool = {
    val t = txs.get(c)
    all {
      t.pc == "changeRead",
      if (player.pwd == t.pwd and player.epoch == t.epoch)
        startRevoke(c, player.pwd + 1, CHANGE_PASSWORD_BUMPS_EPOCH, 0)
      else all {
        not(playerLocked),
        txs' = txs.set(c, idle),
        player' = player, sessions' = sessions, locked' = locked, playerLocked' = playerLocked,
        tokens' = tokens, era' = era, loggedOut' = loggedOut,
      },
    }
  }

  // Password reset confirm: CompletePlayerPasswordReset bumps the epoch.
  action resetStart(c: int): bool = all {
    txs.get(c).pc == "idle",
    startRevoke(c, player.pwd + 1, true, 0),
  }

  // The sessions UPDATE gets its row locks, revokes the rows of its snapshot
  // that are still live, and the transaction commits.
  action revokeCommit(c: int): bool = {
    val t = txs.get(c)
    all {
      t.pc == "revoke",
      era < MAX_ERA,
      t.snapshot.intersect(locked) == Set(),
      sessions' = sessions.keys().mapBy(id => {
        val s = sessions.get(id)
        if (t.snapshot.contains(id) and s.state == Live) { ...s, state: Killed } else s
      }),
      player' = {
        pwd: t.newPwd, gen: player.gen + 1,
        epoch: if (t.bump) player.epoch + 1 else player.epoch,
      },
      era' = era + 1,
      playerLocked' = false,
      loggedOut' = if (t.logoutFamily > 0) loggedOut.union(Set(t.logoutFamily)) else loggedOut,
      txs' = txs.set(c, idle),
      locked' = locked, tokens' = tokens,
    }
  }

  // authLogout, RevokeSessionByRefreshHash: UPDATE ... WHERE revoked_at IS
  // NULL. It waits for a row lock. When it changes 0 rows,
  // GetSessionByRefreshHash reads the session (a session from an older
  // generation reads as unknown), and endSessionsOnTokenReuse gives a token
  // that rotation revoked the reuse response of refresh. Each path returns
  // success. With LOGOUT_OF_ROTATED_IS_REUSE = false, 0 rows returns success
  // and changes nothing.
  action logout(c: int, sid: int): bool = {
    val s = sessions.get(sid)
    val reuse = LOGOUT_OF_ROTATED_IS_REUSE and s.state == Rotated and (s.gen == NO_GEN or s.gen == player.gen)
    all {
      txs.get(c).pc == "idle",
      not(locked.contains(sid)),
      if (reuse)
        startRevoke(c, player.pwd, true, s.family)
      else all {
        sessions' = if (s.state == Live) sessions.set(sid, { ...s, state: LoggedOut }) else sessions,
        loggedOut' = loggedOut.union(Set(s.family)),
        player' = player, locked' = locked, playerLocked' = playerLocked,
        txs' = txs, tokens' = tokens, era' = era,
      },
    }
  }

  // A request stops before its commit: the transaction rolls back.
  action abort(c: int): bool = {
    val t = txs.get(c)
    all {
      t.pc != "idle",
      txs' = txs.set(c, idle),
      locked' = if (t.pc == "refreshLocked") locked.exclude(Set(t.sid)) else locked,
      playerLocked' = if (t.pc == "revoke") false else playerLocked,
      player' = player, sessions' = sessions, tokens' = tokens, era' = era, loggedOut' = loggedOut,
    }
  }

  action step = any {
    {
      nondet c = CLIENTS.oneOf()
      any {
        loginRead(c), loginCommit(c), refreshLock(c), refreshCommit(c),
        changeRead(c), changeStart(c), resetStart(c), revokeCommit(c), abort(c),
      }
    },
    {
      nondet c = CLIENTS.oneOf()
      nondet sid = sessions.keys().oneOf()
      any { refreshRead(c, sid), refreshReplay(c, sid), logout(c, sid) }
    },
  }

  // --- Properties ---

  // After a revoke-all commits, no session from before it can refresh. This
  // includes a session that a sign-in or a refresh inserted while it ran.
  val revokeAllEndsOlderSessions =
    sessions.keys().forall(id => usable(sessions.get(id), player) implies sessions.get(id).era == era)

  // Rotation keeps at most one usable refresh token for each login.
  val oneUsableSessionPerFamily =
    sessions.keys().forall(a => sessions.keys().forall(b =>
      (a != b and usable(sessions.get(a), player) and usable(sessions.get(b), player))
        implies sessions.get(a).family != sessions.get(b).family))

  // After a revoke-all commits, no access token from before it passes the
  // epoch gate.
  val revokeAllEndsOlderAccessTokens =
    tokens.forall(tok => tok.epoch == player.epoch implies tok.era == era)

  // After logout returns success, no refresh token of that login is usable.
  val logoutEndsFamily =
    sessions.keys().forall(id =>
      usable(sessions.get(id), player) implies not(loggedOut.contains(sessions.get(id).family)))
}

// The code before sessions stored the generation.
module player_sessions_no_generation {
  import player_sessions(
    CHECK_GENERATION = false, CHANGE_PASSWORD_BUMPS_EPOCH = false, LOGOUT_OF_ROTATED_IS_REUSE = false
  ).*
}

// The code before a logout with a rotated token ended the other sessions.
module player_sessions_logout_before {
  import player_sessions(
    CHECK_GENERATION = true, CHANGE_PASSWORD_BUMPS_EPOCH = false, LOGOUT_OF_ROTATED_IS_REUSE = false
  ).*
}

// The code before change-password bumped the epoch.
module player_sessions_password_change_before {
  import player_sessions(
    CHECK_GENERATION = true, CHANGE_PASSWORD_BUMPS_EPOCH = false, LOGOUT_OF_ROTATED_IS_REUSE = true
  ).*
}

// The Go code as it is.
module player_sessions_current {
  import player_sessions(
    CHECK_GENERATION = true, CHANGE_PASSWORD_BUMPS_EPOCH = true, LOGOUT_OF_ROTATED_IS_REUSE = true
  ).*
}
