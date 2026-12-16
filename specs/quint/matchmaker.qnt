// -*- mode: Bluespec; -*-

// Model of the matchmaker for one fleet_allocation bucket: workers claim
// queued tickets, start a server, and commit the match. A sweeper releases
// expired claims, players cancel, and two jobs clean up servers. Sources:
// internal/matchmaker/worker.go, internal/matchmaker/pgqueue.go,
// internal/db/queries/matchmaker.sql, internal/jobs/matchmaker_gc.go and
// internal/jobs/matchmaker_resolutions.go.
//
// Not in the model: parties, ticket expiry, the per-player fleet caps, group
// formation rules, and the match_only and game_session modes.
module matchmaker {
  // The match transaction can commit while the worker gets an error.
  const AMBIGUOUS_COMMIT: bool
  // After a commit error the worker reads the tickets again, and it keeps
  // the server when they are matched with its match id.
  const VERIFY_BEFORE_DISCARD: bool

  pure val TICKETS = Set(1, 2, 3)
  pure val WORKERS = Set(1, 2)
  pure val GROUP = 2
  pure val CLAIM_TTL = 1
  pure val MATCH_TTL = 2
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
  var nextClaim: int

  val nextMatch = servers.keys().size() + 1

  action init = all {
    now' = 0,
    tickets' = TICKETS.mapBy(_ => { status: Queued, claim: 0, claimExpires: 0, attempts: 0, matchId: 0 }),
    workers' = WORKERS.mapBy(_ => idleWorker),
    servers' = Map(),
    matches' = Map(),
    resolutions' = Map(),
    nextClaim' = 1,
  }

  // ClaimBucket: only queued tickets with no claim.
  action claim(w: int): bool = {
    val free = TICKETS.filter(id => holds(tickets.get(id), 0))
    nondet group = free.powerset().filter(g => g.size() == GROUP).oneOf()
    all {
      workers.get(w).pc == "idle",
      tickets' = tickets.keys().mapBy(id =>
        if (group.contains(id)) { ...tickets.get(id), claim: nextClaim, claimExpires: now + CLAIM_TTL }
        else tickets.get(id)),
      workers' = workers.set(w, { ...idleWorker, pc: "claimed", claim: nextClaim, group: group }),
      nextClaim' = nextClaim + 1,
      now' = now, servers' = servers, matches' = matches, resolutions' = resolutions,
    }
  }

  // BeginResolution, then Allocate. A failed Allocate releases the group.
  action allocate(w: int, ok: bool): bool = {
    val wk = workers.get(w)
    all {
      wk.pc == "claimed",
      if (ok) all {
        nextMatch <= MAX_MATCHES,
        resolutions' = resolutions.put(nextMatch, now + MATCH_TTL),
        servers' = servers.put(nextMatch, true),
        workers' = workers.set(w, { ...wk, pc: "allocated", matchId: nextMatch }),
        tickets' = tickets,
      } else all {
        tickets' = unclaim(tickets, wk, true),
        workers' = workers.set(w, idleWorker),
        resolutions' = resolutions, servers' = servers,
      },
      now' = now, matches' = matches, nextClaim' = nextClaim,
    }
  }

  // CommitMatch: insert the match row, flip the tickets that still hold a
  // live claim, delete the resolution row. All or nothing.
  action commit(w: int, o: Outcome): bool = {
    val wk = workers.get(w)
    val held = wk.group.filter(id => holds(tickets.get(id), wk.claim) and tickets.get(id).claimExpires > now)
    val written = held == wk.group and o != Fail
    all {
      wk.pc == "allocated",
      // Only a full commit talks to the database long enough to fail.
      held == wk.group or o == Ok,
      o == Ambiguous implies AMBIGUOUS_COMMIT,
      tickets' = if (written)
          tickets.keys().mapBy(id =>
            if (wk.group.contains(id))
              { ...tickets.get(id), status: Matched, matchId: wk.matchId, claim: 0, claimExpires: 0 }
            else tickets.get(id))
        else tickets,
      matches' = if (written)
          matches.put(wk.matchId, { claimed: false, expiresAt: resolutions.get(wk.matchId), aborted: false, gone: false })
        else matches,
      resolutions' = if (written) resolutions.keys().exclude(Set(wk.matchId)).mapBy(id => resolutions.get(id))
        else resolutions,
      workers' = workers.set(w,
        if (held == wk.group and o == Ok) idleWorker
        else if (held == wk.group) { ...wk, pc: "cleanup", why: "error" }
        else if (held == Set()) { ...wk, pc: "cleanup", why: "drift" }
        else { ...wk, pc: "cleanup", why: "short" }),
      now' = now, servers' = servers, nextClaim' = nextClaim,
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
      now' = now, resolutions' = resolutions, nextClaim' = nextClaim,
    }
  }

  // The worker process stops. Its claim, server and resolution row stay.
  action crash(w: int): bool = all {
    workers.get(w).pc != "idle",
    workers' = workers.set(w, idleWorker),
    now' = now, tickets' = tickets, servers' = servers, matches' = matches,
    resolutions' = resolutions, nextClaim' = nextClaim,
  }

  // CancelMatchmakingTicket: a claimed ticket can be cancelled.
  action cancel(id: int): bool = all {
    tickets.get(id).status == Queued,
    tickets' = tickets.set(id, { ...tickets.get(id), status: Cancelled, claim: 0, claimExpires: 0 }),
    now' = now, workers' = workers, servers' = servers, matches' = matches,
    resolutions' = resolutions, nextClaim' = nextClaim,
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
      resolutions' = resolutions, nextClaim' = nextClaim,
    }
  }

  // ClaimMatchmakerMatch: a poll or a realtime delivery claims a live match.
  action deliver(m: int): bool = {
    val row = matches.get(m)
    all {
      not(row.gone), not(row.claimed), row.expiresAt > now,
      matches' = matches.set(m, { ...row, claimed: true }),
      now' = now, tickets' = tickets, workers' = workers, servers' = servers,
      resolutions' = resolutions, nextClaim' = nextClaim,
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
      resolutions' = resolutions, nextClaim' = nextClaim,
    }
  }

  // sweepMatchmakerResolutions: deallocate the servers of an expired
  // resolution. The row stays as a tombstone.
  action gcResolution(m: int): bool = all {
    resolutions.get(m) < now,
    servers.get(m),
    servers' = servers.set(m, false),
    now' = now, tickets' = tickets, workers' = workers, matches' = matches,
    resolutions' = resolutions, nextClaim' = nextClaim,
  }

  action tick = all {
    now < MAX_TIME,
    now' = now + 1,
    tickets' = tickets, workers' = workers, servers' = servers, matches' = matches,
    resolutions' = resolutions, nextClaim' = nextClaim,
  }

  action step = any {
    tick,
    sweep,
    { nondet id = TICKETS.oneOf() cancel(id) },
    { nondet m = matches.keys().oneOf() any { deliver(m), gcMatch(m) } },
    { nondet m = resolutions.keys().oneOf() gcResolution(m) },
    {
      nondet w = WORKERS.oneOf()
      nondet ok = Set(true, false).oneOf()
      nondet o = Set(Ok, Fail, Ambiguous).oneOf()
      any { claim(w), allocate(w, ok), commit(w, o), cleanup(w, ok), crash(w) }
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

  // Not a property. A violation shows that the model can commit a match.
  val neverMatches = TICKETS.forall(id => tickets.get(id).status != Matched)
}

// The Go code as it is, when a commit cannot be ambiguous.
module matchmaker_current {
  import matchmaker(AMBIGUOUS_COMMIT = false, VERIFY_BEFORE_DISCARD = false).*
}

// The Go code as it is, when the database commits but the worker gets an error.
module matchmaker_ambiguous {
  import matchmaker(AMBIGUOUS_COMMIT = true, VERIFY_BEFORE_DISCARD = false).*
}

// The Go code with the proposed change.
module matchmaker_fixed {
  import matchmaker(AMBIGUOUS_COMMIT = true, VERIFY_BEFORE_DISCARD = true).*
}
