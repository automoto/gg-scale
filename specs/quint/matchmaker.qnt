// -*- mode: Bluespec; -*-

// Model of the matchmaker for one fleet_allocation bucket: workers claim
// queued tickets, start a server, and commit the match. A sweeper releases
// expired claims, players cancel, and two jobs clean up servers. Sources:
// internal/matchmaker/worker.go, internal/matchmaker/pgqueue.go,
// internal/db/queries/matchmaker.sql, internal/jobs/matchmaker_gc.go and
// internal/jobs/matchmaker_resolutions.go.
//
// Not in the model: parties, ticket expiry, the per-player fleet caps, group
// formation rules, the match_only and game_session modes, and a normal stop of
// a worker, which gives the tickets back as a full fleet does. A crash, which
// leaves the claim, is in the model. Also not in the model: a failed start that
// left a server (Manager.Allocate keeps its row live, and
// internal/jobs/fleet_cleanup.go stops the server), the server limit of a
// project, and a message to the players whose claim fails (notifyAndClaim tries
// it again).
//
// A worker reads the waiting tickets with no lock (ListWaiting), forms the
// groups, and then claims the tickets of these groups. The claim checks each
// ticket again, so the model starts at the claim. When a ticket of a group is
// not free any more, the worker drops the group and gives its other tickets
// back (wholeGroups). In the model, such a claim does not occur.
module matchmaker {
  // The match transaction can commit while the worker gets an error.
  const AMBIGUOUS_COMMIT: bool
  // After a commit error the worker reads the tickets again (didCommit), and it
  // keeps the server when they are matched with its match id. When it cannot
  // read them, it leaves the server to the resolution row, as after a crash.
  const VERIFY_BEFORE_DISCARD: bool
  // ClaimBucket cancels the tickets of blocked players (cancelBlocked), and
  // commitTicketsTx refuses a group that has one.
  const CHECK_BLOCKED: bool

  pure val TICKETS = Set(1, 2, 3)
  pure val WORKERS = Set(1, 2)
  pure val GROUP = 2
  // The ticket whose player can be banned. One is enough: the tickets are alike.
  pure val BANNED = 1
  pure val CLAIM_TTL = 1
  pure val MATCH_TTL = 2
  // Longer than a claim, so that the row outlives the start that it covers.
  pure val RESOLUTION_TTL = 2
  pure val MAX_ATTEMPTS = 2
  pure val MAX_TIME = 4
  // Match ids. A server, its match row and its resolution row share the id.
  pure val MAX_MATCHES = 2

  type TicketStatus = Queued | Matched | Cancelled | Failed
  // claim: 0 is "no claim".
  type Ticket = { status: TicketStatus, claim: int, claimExpires: int, attempts: int, matchId: int }
  // pc: "idle", "claimed", "allocated", or "cleanup" with the reason in `why`
  // ("drift": no ticket committed, "short": some did not, "error").
  type Worker = { pc: str, claim: int, group: Set[int], matchId: int, why: str }
  // aborted: the row that RecordAbortedFleetStart writes (it is claimed).
  // gone: the row was deleted.
  type Match = { claimed: bool, expiresAt: int, aborted: bool, gone: bool }
  type Outcome = Ok | Fail | Ambiguous

  pure val idleWorker: Worker = { pc: "idle", claim: 0, group: Set(), matchId: 0, why: "" }

  // ReleaseMatchmakerTickets and SweepStaleMatchmakerClaims: clear the
  // claim, count an attempt, fail the ticket on the last attempt.
  pure def bump(t: Ticket): Ticket = {
    ...t, claim: 0, claimExpires: 0, attempts: t.attempts + 1,
    status: if (t.attempts + 1 >= MAX_ATTEMPTS) Failed else t.status,
  }

  pure def holds(t: Ticket, claim: int): bool = t.status == Queued and t.claim == claim

  // ReleaseTickets (attempt) or ReturnTickets (no attempt) for one group.
  pure def unclaim(ts: int -> Ticket, w: Worker, attempt: bool): int -> Ticket =
    ts.keys().mapBy(id => {
      pure val t = ts.get(id)
      if (w.group.contains(id) and holds(t, w.claim))
        if (attempt) bump(t) else { ...t, claim: 0, claimExpires: 0 }
      else t
    })

  var now: int
  var tickets: int -> Ticket
  var workers: int -> Worker
  // true: the server runs. false: it was deallocated.
  var servers: int -> bool
  var matches: int -> Match
  // matchmaking_resolutions: match id -> expires_at.
  var resolutions: int -> int
  // The player of BANNED is banned.
  var blocked: bool
  // A match was committed with a banned player.
  var blockedMatch: bool

  val nextMatch = servers.keys().size() + 1
  // A new claim id is random. The smallest number that no ticket and no worker
  // has is the same thing, and it keeps the number of states finite: a full
  // fleet gives a group back with no attempt, so claims have no limit.
  val nextClaim = 1.to(6).fold(6, (least, c) =>
    if (c < least and not(TICKETS.exists(id => tickets.get(id).claim == c)) and not(WORKERS.exists(w => workers.get(w).claim == c)))
      c else least)

  action init = all {
    now' = 0,
    tickets' = TICKETS.mapBy(_ => { status: Queued, claim: 0, claimExpires: 0, attempts: 0, matchId: 0 }),
    workers' = WORKERS.mapBy(_ => idleWorker),
    servers' = Map(),
    matches' = Map(),
    resolutions' = Map(),
    blocked' = false,
    blockedMatch' = false,
  }

  // ClaimBucket: only queued tickets with no claim. A group with a banned
  // player loses that ticket, and the rest goes back.
  action claim(w: int): bool = {
    val free = TICKETS.filter(id => holds(tickets.get(id), 0))
    nondet group = free.powerset().filter(g => g.size() == GROUP).oneOf()
    if (CHECK_BLOCKED and blocked and group.contains(BANNED)) all {
      workers.get(w).pc == "idle",
      tickets' = tickets.set(BANNED, { ...tickets.get(BANNED), status: Cancelled }),
      now' = now, workers' = workers, servers' = servers, matches' = matches,
      resolutions' = resolutions,
      blocked' = blocked, blockedMatch' = blockedMatch,
    } else all {
      workers.get(w).pc == "idle",
      tickets' = tickets.keys().mapBy(id =>
        if (group.contains(id)) { ...tickets.get(id), claim: nextClaim, claimExpires: now + CLAIM_TTL }
        else tickets.get(id)),
      workers' = workers.set(w, { ...idleWorker, pc: "claimed", claim: nextClaim, group: group }),
      blocked' = blocked, blockedMatch' = blockedMatch,
      now' = now, servers' = servers, matches' = matches, resolutions' = resolutions,
    }
  }

  // BeginResolution, then Allocate. A failed Allocate releases the group. A full
  // fleet, and a claim with too little time left for a start, give the group
  // back without an attempt.
  action allocate(w: int, ok: bool, full: bool): bool = {
    val wk = workers.get(w)
    all {
      wk.pc == "claimed",
      if (ok) all {
        nextMatch <= MAX_MATCHES,
        resolutions' = resolutions.put(nextMatch, now + RESOLUTION_TTL),
        servers' = servers.put(nextMatch, true),
        workers' = workers.set(w, { ...wk, pc: "allocated", matchId: nextMatch }),
        tickets' = tickets,
      } else all {
        tickets' = unclaim(tickets, wk, not(full)),
        workers' = workers.set(w, idleWorker),
        resolutions' = resolutions, servers' = servers,
      },
      now' = now, matches' = matches,
      blocked' = blocked, blockedMatch' = blockedMatch,
    }
  }

  // CommitMatch: insert the match row, flip the tickets that still hold a
  // live claim, delete the resolution row. All or nothing.
  action commit(w: int, o: Outcome): bool = {
    val wk = workers.get(w)
    val held = wk.group.filter(id => holds(tickets.get(id), wk.claim) and tickets.get(id).claimExpires > now)
    val hasBlocked = blocked and wk.group.contains(BANNED)
    val refused = CHECK_BLOCKED and hasBlocked
    val written = held == wk.group and o != Fail and not(refused)
    all {
      wk.pc == "allocated",
      // Only a full commit talks to the database long enough to fail.
      (held == wk.group and not(refused)) or o == Ok,
      o == Ambiguous implies AMBIGUOUS_COMMIT,
      tickets' = if (written)
          tickets.keys().mapBy(id =>
            if (wk.group.contains(id))
              { ...tickets.get(id), status: Matched, matchId: wk.matchId, claim: 0, claimExpires: 0 }
            else tickets.get(id))
        else tickets,
      matches' = if (written)
          matches.put(wk.matchId, { claimed: false, expiresAt: now + MATCH_TTL, aborted: false, gone: false })
        else matches,
      resolutions' = if (written) resolutions.keys().exclude(Set(wk.matchId)).mapBy(id => resolutions.get(id))
        else resolutions,
      workers' = workers.set(w,
        if (held == wk.group and refused) { ...wk, pc: "cleanup", why: "short" }
        else if (held == wk.group and o == Ok) idleWorker
        else if (held == wk.group) { ...wk, pc: "cleanup", why: "error" }
        else if (held == Set()) { ...wk, pc: "cleanup", why: "drift" }
        else { ...wk, pc: "cleanup", why: "short" }),
      blockedMatch' = (blockedMatch or (written and hasBlocked)),
      now' = now, servers' = servers, blocked' = blocked,
    }
  }

  // The failure branches of commitFleetAllocation: recordAbortedStart,
  // discardOrphanMatch, then ReturnTickets or ReleaseTickets.
  action cleanup(w: int, deallocated: bool): bool = {
    val wk = workers.get(w)
    val m = wk.matchId
    val committed = wk.group.forall(id => tickets.get(id).status == Matched and tickets.get(id).matchId == m)
    val keep = VERIFY_BEFORE_DISCARD and wk.why == "error" and committed
    val row = matches.get(m)
    all {
      wk.pc == "cleanup",
      keep implies deallocated,
      servers' = if (deallocated and not(keep)) servers.set(m, false) else servers,
      matches' =
        if (wk.why != "error")
          matches.put(m, { claimed: true, expiresAt: resolutions.get(m), aborted: true, gone: false })
        else if (deallocated and not(keep) and matches.keys().contains(m) and not(row.claimed))
          // DeleteUnclaimedMatch.
          matches.set(m, { ...row, gone: true })
        else matches,
      tickets' = if (wk.why == "drift") tickets else unclaim(tickets, wk, wk.why == "error"),
      workers' = workers.set(w, idleWorker),
      now' = now, resolutions' = resolutions,
      blocked' = blocked, blockedMatch' = blockedMatch,
    }
  }

  // The worker process stops. Its claim, server and resolution row stay.
  action crash(w: int): bool = all {
    workers.get(w).pc != "idle",
    workers' = workers.set(w, idleWorker),
    now' = now, tickets' = tickets, servers' = servers, matches' = matches,
    resolutions' = resolutions,
    blocked' = blocked, blockedMatch' = blockedMatch,
  }

  // CreateTenantPlayerBan, or a disable of the player.
  action ban = all {
    not(blocked),
    blocked' = true,
    now' = now, tickets' = tickets, workers' = workers, servers' = servers,
    matches' = matches, resolutions' = resolutions,
    blockedMatch' = blockedMatch,
  }

  // CancelMatchmakingTicket: a claimed ticket can be cancelled.
  action cancel(id: int): bool = all {
    tickets.get(id).status == Queued,
    tickets' = tickets.set(id, { ...tickets.get(id), status: Cancelled, claim: 0, claimExpires: 0 }),
    now' = now, workers' = workers, servers' = servers, matches' = matches,
    resolutions' = resolutions,
    blocked' = blocked, blockedMatch' = blockedMatch,
  }

  // SweepStaleMatchmakerClaims.
  action sweep = {
    val stale = TICKETS.filter(id => {
      val t = tickets.get(id)
      t.status == Queued and t.claim != 0 and t.claimExpires < now
    })
    all {
      stale != Set(),
      tickets' = tickets.keys().mapBy(id => if (stale.contains(id)) bump(tickets.get(id)) else tickets.get(id)),
      now' = now, workers' = workers, servers' = servers, matches' = matches,
      resolutions' = resolutions,
      blocked' = blocked, blockedMatch' = blockedMatch,
    }
  }

  // ClaimMatchmakerMatch: a poll or a realtime delivery claims a live match.
  action deliver(m: int): bool = {
    val row = matches.get(m)
    all {
      not(row.gone), not(row.claimed), row.expiresAt > now,
      matches' = matches.set(m, { ...row, claimed: true }),
      now' = now, tickets' = tickets, workers' = workers, servers' = servers,
      resolutions' = resolutions,
      blocked' = blocked, blockedMatch' = blockedMatch,
    }
  }

  // ExpireUnclaimedFleetMatches: a match that no player asked for ends early.
  action endUnclaimed(m: int): bool = {
    val row = matches.get(m)
    all {
      not(row.gone), not(row.claimed), row.expiresAt > now,
      matches' = matches.set(m, { ...row, expiresAt: now }),
      now' = now, tickets' = tickets, workers' = workers, servers' = servers,
      resolutions' = resolutions,
      blocked' = blocked, blockedMatch' = blockedMatch,
    }
  }

  // SweepMatchmakerRecords: deallocate an expired match that nobody claimed,
  // then delete its row.
  action gcMatch(m: int): bool = {
    val row = matches.get(m)
    all {
      not(row.gone), not(row.claimed), row.expiresAt < now,
      servers' = servers.set(m, false),
      matches' = matches.set(m, { ...row, gone: true }),
      now' = now, tickets' = tickets, workers' = workers,
      resolutions' = resolutions,
      blocked' = blocked, blockedMatch' = blockedMatch,
    }
  }

  // sweepMatchmakerResolutions: deallocate the servers of an expired
  // resolution. The row stays as a tombstone.
  action gcResolution(m: int): bool = all {
    resolutions.get(m) < now,
    servers.get(m),
    servers' = servers.set(m, false),
    now' = now, tickets' = tickets, workers' = workers, matches' = matches,
    resolutions' = resolutions,
    blocked' = blocked, blockedMatch' = blockedMatch,
  }

  action tick = all {
    now < MAX_TIME,
    now' = now + 1,
    tickets' = tickets, workers' = workers, servers' = servers, matches' = matches,
    resolutions' = resolutions,
    blocked' = blocked, blockedMatch' = blockedMatch,
  }

  action step = any {
    tick,
    sweep,
    ban,
    { nondet id = TICKETS.oneOf() cancel(id) },
    { nondet m = matches.keys().oneOf() any { deliver(m), endUnclaimed(m), gcMatch(m) } },
    { nondet m = resolutions.keys().oneOf() gcResolution(m) },
    {
      nondet w = WORKERS.oneOf()
      nondet ok = Set(true, false).oneOf()
      nondet full = Set(true, false).oneOf()
      nondet o = Set(Ok, Fail, Ambiguous).oneOf()
      any { claim(w), allocate(w, ok, full), commit(w, o), cleanup(w, ok), crash(w) }
    },
  }

  // --- Properties ---

  // A matched ticket points to a server that runs, until the match expires
  // with no claim.
  val matchedTicketsHaveServer = TICKETS.forall(id => {
    val t = tickets.get(id)
    val row = matches.get(t.matchId)
    t.status == Matched implies and {
      row.gone implies row.expiresAt < now,
      (not(row.gone) and (row.claimed or row.expiresAt >= now)) implies servers.get(t.matchId),
    }
  })

  // A match is committed for its whole group or not at all.
  val matchesAreWhole = matches.keys().forall(m =>
    not(matches.get(m).aborted) implies
      TICKETS.filter(id => tickets.get(id).status == Matched and tickets.get(id).matchId == m).size() == GROUP)

  // Each server that runs has an owner that will end it or that uses it: a
  // worker in flight, a resolution row, or a committed match.
  val noOrphanServer = servers.keys().forall(m => servers.get(m) implies or {
    WORKERS.exists(w => workers.get(w).pc != "idle" and workers.get(w).matchId == m),
    resolutions.keys().contains(m),
    matches.keys().contains(m) and not(matches.get(m).gone) and not(matches.get(m).aborted),
  })

  // A ticket fails on the last attempt and not before.
  val attemptsBounded = TICKETS.forall(id => {
    val t = tickets.get(id)
    t.attempts <= MAX_ATTEMPTS and (t.status == Queued implies t.attempts < MAX_ATTEMPTS)
  })

  // No match has a player who was banned before the commit.
  val noBlockedMatch = not(blockedMatch)

  // Not a property. A violation shows that the model can commit a match.
  val neverMatches = TICKETS.forall(id => tickets.get(id).status != Matched)
}

// The Go code as it is. The database can commit while the worker gets an error.
module matchmaker_current {
  import matchmaker(AMBIGUOUS_COMMIT = true, VERIFY_BEFORE_DISCARD = true, CHECK_BLOCKED = true).*
}

// The Go code before the check of the tickets after a commit error.
module matchmaker_no_verify {
  import matchmaker(AMBIGUOUS_COMMIT = true, VERIFY_BEFORE_DISCARD = false, CHECK_BLOCKED = true).*
}

// The Go code without the checks for blocked players.
module matchmaker_no_block_check {
  import matchmaker(AMBIGUOUS_COMMIT = true, VERIFY_BEFORE_DISCARD = true, CHECK_BLOCKED = false).*
}
