// -*- mode: Bluespec; -*-

// Model of the budget for credentials that do not exist, for one source
// address and one server process. The credentials are an API key (each API
// route, and /v1/ws with headers) and a realtime ticket (/v1/ws?ticket=...).
// Sources: internal/tenant/middleware.go (NewLimited),
// internal/tenant/cache.go (KeyCache.Lookup), internal/ratelimit/badkey.go
// (badKeyLimiter), internal/ratelimit/cache.go (CacheLimiter),
// internal/cache/memory/memory.go (Store.TokenBucket) and
// internal/httpapi/realtime_ticket.go (realtimeTicketAuth, realtimeRoute).
//
// The rule: from one source address, the number of lookups for a credential
// that does not exist stays inside a fixed budget, also when the requests
// arrive at the same time. A request with a valid credential is not refused
// when its source address made no wrong attempt.
//
// The two routes call the same gate and the same charge on the same bucket.
// The model has one kind of request for both: "a credential that does not
// exist". The cache holds only API keys, so the step arriveAgain is for a key.
//
// One call of Store.TokenBucket runs under one mutex and does no I/O: it is
// one step and it cannot fail. badKeyLimiter.Allow makes two calls (it takes
// a token, then it gives the token back), so the gate is two steps. The
// charge (badKeyLimiter.Fail) is a third call, after the database lookup.
// A lookup that the database did and whose answer was lost is the same step
// as a lookup that failed: the outcome Fail.
//
// One source address is one IPv4 address or one IPv6 /64
// (ratelimit.AddressGroup).
//
// Writers of the bucket: the three calls above and the refill by time. Not
// in the model: the janitor (it removes a bucket after 10 idle minutes, and
// the refill made that bucket full after 60 seconds), Store.Delete (no caller
// gives it this key), a restart of the process (the bucket is in memory, so
// a restart gives a full bucket), and the second server process (it has its
// own bucket, so an address has one budget for each process).
// Also not in the model: a revoked key (403, no charge), a request with no
// Authorization header (401 before the gate, no lookup), and a lookup error
// for a valid key (500, the bucket does not change).
module credential_budget {
  // ratelimit.BadKeyBurst: the size of the bucket (60 in the code).
  const BUDGET: int
  // The requests of the address that the server handles at the same time.
  const IN_FLIGHT: int
  // The lookups of an unknown credential that can end in a database error.
  const MAX_FAULTS: int
  // The ticket route has the gate and the charge. false: the code before,
  // where a wrong ticket got a lookup with no gate and no charge.
  const TICKET_HAS_GATE: bool

  // ratelimit.BadKeyRate gives one token back in each second. The model
  // gives back at most this many tokens.
  pure val MAX_REFILLS = 1
  // No new unknown credential after this many lookups. This ends the model.
  pure val MAX_LOOKUPS = 10

  type Kind = Unknown | Valid
  // Fail: the caller got an error (a timeout, a lost connection).
  type Outcome = Ok | Fail
  // pc: "idle"; "gate" (Allow did not run yet); "held" (Allow took a token
  // and did not give it back yet); "lookup" (the gate is open, the database
  // lookup did not run yet); "charge" (the credential is unknown, Fail did
  // not run yet).
  type Req = { pc: str, kind: Kind }

  pure val idle: Req = { pc: "idle", kind: Valid }
  pure def min(a: int, b: int): int = if (a < b) a else b

  val REQS = 1.to(IN_FLIGHT)

  // The bucket ratelimit:ip:badkey:<address> of this process.
  var tokens: int
  var reqs: int -> Req
  // KeyCache has an entry for the valid key.
  var validCached: bool
  // History variables. They are not in the real code. A property reads them.
  // Database lookups, behind the gate, for a credential that does not exist.
  var gatedLookups: int
  // Database lookups for a ticket that does not exist, with no gate.
  var openLookups: int
  var refills: int
  var faults: int
  // The address sent an unknown credential.
  var wrongSeen: bool
  // A valid key got 429 from an address that sent no unknown credential.
  var validRefused: bool
  // A charge found no token while the gate of another request held one.
  var heldDrop: bool

  action init = all {
    tokens' = BUDGET,
    reqs' = REQS.mapBy(_ => idle),
    validCached' = false,
    gatedLookups' = 0,
    openLookups' = 0,
    refills' = 0,
    faults' = 0,
    wrongSeen' = false,
    validRefused' = false,
    heldDrop' = false,
  }

  // tenant.NewLimited, KeyCache.Lookup: the cache has no entry for the key.
  // The address sends a new unknown key each time, so the cache never has
  // it. A valid key that the cache holds does not come to the gate.
  // realtimeTicketAuth: each ticket comes to the gate.
  action arrive(r: int, kind: Kind): bool = all {
    reqs.get(r).pc == "idle",
    if (kind == Unknown) gatedLookups < MAX_LOOKUPS else not(validCached),
    reqs' = reqs.set(r, { pc: "gate", kind: kind }),
    wrongSeen' = (wrongSeen or kind == Unknown),
    tokens' = tokens, validCached' = validCached, gatedLookups' = gatedLookups,
    openLookups' = openLookups, refills' = refills, faults' = faults,
    validRefused' = validRefused, heldDrop' = heldDrop,
  }

  // KeyCache.Lookup keeps an unknown key for the cache TTL. The same unknown
  // key again gets 401 from the cache: no gate, no lookup, only the charge.
  action arriveAgain(r: int): bool = all {
    reqs.get(r).pc == "idle",
    gatedLookups > faults,
    reqs' = reqs.set(r, { pc: "charge", kind: Unknown }),
    tokens' = tokens, validCached' = validCached, gatedLookups' = gatedLookups,
    openLookups' = openLookups, refills' = refills, faults' = faults,
    wrongSeen' = wrongSeen, validRefused' = validRefused, heldDrop' = heldDrop,
  }

  // badKeyLimiter.Allow, CacheLimiter.Allow: TokenBucket with cost 1. With
  // less than one token the answer is 429 too_many_unknown_keys.
  action gateTake(r: int): bool = {
    val q = reqs.get(r)
    all {
      q.pc == "gate",
      tokens' = if (tokens >= 1) tokens - 1 else tokens,
      reqs' = reqs.set(r, if (tokens >= 1) { ...q, pc: "held" } else idle),
      validRefused' = (validRefused or (tokens < 1 and q.kind == Valid and not(wrongSeen))),
      validCached' = validCached, gatedLookups' = gatedLookups, openLookups' = openLookups,
      refills' = refills, faults' = faults, wrongSeen' = wrongSeen, heldDrop' = heldDrop,
    }
  }

  // badKeyLimiter.Allow, CacheLimiter.Refund: TokenBucket with cost -1.
  action gateRefund(r: int): bool = all {
    reqs.get(r).pc == "held",
    tokens' = min(BUDGET, tokens + 1),
    reqs' = reqs.set(r, { ...reqs.get(r), pc: "lookup" }),
    validCached' = validCached, gatedLookups' = gatedLookups, openLookups' = openLookups,
    refills' = refills, faults' = faults, wrongSeen' = wrongSeen,
    validRefused' = validRefused, heldDrop' = heldDrop,
  }

  // KeyCache.Lookup: the inner lookup (GetAPIKeyByHash), then the cache
  // write. realtimeTicketAuth: RedeemRealtimeTicket. Fail: the lookup
  // returned an error. The answer is 500 and nothing is charged.
  action lookup(r: int, outcome: Outcome): bool = {
    val q = reqs.get(r)
    all {
      q.pc == "lookup",
      outcome == Ok or (q.kind == Unknown and faults < MAX_FAULTS),
      faults' = if (outcome == Ok) faults else faults + 1,
      gatedLookups' = if (q.kind == Unknown) gatedLookups + 1 else gatedLookups,
      validCached' = (validCached or q.kind == Valid),
      reqs' = reqs.set(r, if (q.kind == Unknown and outcome == Ok) { ...q, pc: "charge" } else idle),
      tokens' = tokens, openLookups' = openLookups, refills' = refills,
      wrongSeen' = wrongSeen, validRefused' = validRefused, heldDrop' = heldDrop,
    }
  }

  // badKeyLimiter.Fail, CacheLimiter.Allow: TokenBucket with cost 1. With
  // less than one token the bucket does not change, and Fail drops the answer.
  action charge(r: int): bool = all {
    reqs.get(r).pc == "charge",
    tokens' = if (tokens >= 1) tokens - 1 else tokens,
    heldDrop' = (heldDrop or (tokens < 1 and REQS.exists(x => reqs.get(x).pc == "held"))),
    reqs' = reqs.set(r, idle),
    validCached' = validCached, gatedLookups' = gatedLookups, openLookups' = openLookups,
    refills' = refills, faults' = faults, wrongSeen' = wrongSeen, validRefused' = validRefused,
  }

  // TokenBucket adds elapsed * BadKeyRate, up to the size of the bucket.
  action refill = all {
    refills < MAX_REFILLS,
    tokens < BUDGET,
    tokens' = tokens + 1,
    refills' = refills + 1,
    reqs' = reqs, validCached' = validCached, gatedLookups' = gatedLookups,
    openLookups' = openLookups, faults' = faults, wrongSeen' = wrongSeen,
    validRefused' = validRefused, heldDrop' = heldDrop,
  }

  // The entry of the valid key leaves KeyCache: its TTL ends (30 s),
  // Invalidate or InvalidateAll runs, or the full cache evicts one entry at
  // random (unknown keys go into the same cache).
  action cacheDrop = all {
    validCached,
    validCached' = false,
    tokens' = tokens, reqs' = reqs, gatedLookups' = gatedLookups,
    openLookups' = openLookups, refills' = refills, faults' = faults,
    wrongSeen' = wrongSeen, validRefused' = validRefused, heldDrop' = heldDrop,
  }

  // realtimeTicketAuth before the gate: RedeemRealtimeTicket is a
  // transaction with one DELETE for each request, and nothing limits it.
  action redeemWithNoGate = all {
    not(TICKET_HAS_GATE),
    openLookups <= BUDGET + MAX_REFILLS,
    openLookups' = openLookups + 1,
    tokens' = tokens, reqs' = reqs, validCached' = validCached,
    gatedLookups' = gatedLookups, refills' = refills, faults' = faults,
    wrongSeen' = wrongSeen, validRefused' = validRefused, heldDrop' = heldDrop,
  }

  action step = any {
    {
      nondet r = REQS.oneOf()
      nondet kind = Set(Unknown, Valid).oneOf()
      nondet outcome = Set(Ok, Fail).oneOf()
      any {
        arrive(r, kind), arriveAgain(r), gateTake(r), gateRefund(r),
        lookup(r, outcome), charge(r),
      }
    },
    refill,
    cacheDrop,
    redeemWithNoGate,
  }

  // --- Properties ---

  // The rule: each lookup for a credential that does not exist spends one
  // token, so the lookups stay inside the bucket and its refill.
  val lookupsInBudget = gatedLookups + openLookups <= BUDGET + refills

  // The same rule only for the lookups behind the gate.
  val gatedLookupsInBudget = gatedLookups <= BUDGET + refills

  // A valid key is not refused when its address sent no unknown credential.
  val validKeyNotRefused = not(validRefused)

  // The bucket does not go below zero, so no lookup is paid for later: a
  // charge that finds less than one token is lost.
  val tokensInRange = tokens >= 0 and tokens <= BUDGET

  // What the code gives when no charge is lost to a held token. The check
  // and the charge are separate, so each request in flight can pass the gate
  // on the last token: IN_FLIGHT lookups for that token and for each token
  // that comes back. A lookup that ends in an error is not charged.
  val inFlightBound = BUDGET - 1 + IN_FLIGHT + refills * IN_FLIGHT + faults
  val lookupsInFlightBound = heldDrop or gatedLookups + openLookups <= inFlightBound

  // Not a property. A violation shows that the lookups reach inFlightBound.
  val inFlightBoundNotReached = heldDrop or gatedLookups < inFlightBound

  // The same bound with no condition. A charge that finds the last token in
  // the gate of another request is lost, so this fails.
  val lookupsInFlightBoundAlways = gatedLookups <= inFlightBound

  // Not a property. A violation shows that the lookups reach the limit of
  // the model with no refill and no error: the code gives no bound.
  val lookupLimitNotReached = not(
    gatedLookups >= MAX_LOOKUPS and refills == 0 and faults == 0)

  // Not a property. A violation shows the same, and at the end no request is
  // open and the bucket is full: the address paid for none of the lookups.
  val neverFreeLookups = not(
    gatedLookups >= MAX_LOOKUPS and refills == 0 and faults == 0 and tokens == BUDGET
      and REQS.forall(r => reqs.get(r).pc == "idle"))

  // Not a property. A violation shows that a valid key gets through.
  val noValidKeyAdmitted = not(validCached)

  // Not a property. A violation shows an unknown credential at the gate of
  // an empty bucket: its next step is the answer 429.
  val noUnknownRefused = not(
    tokens < 1 and REQS.exists(r => reqs.get(r).pc == "gate" and reqs.get(r).kind == Unknown))
}

// The Go code as it is: more requests in flight than the size of the bucket.
module credential_budget_current {
  import credential_budget(BUDGET = 2, IN_FLIGHT = 3, MAX_FAULTS = 1, TICKET_HAS_GATE = true).*
}

// The same code with one request at a time and no database error.
module credential_budget_serial {
  import credential_budget(BUDGET = 2, IN_FLIGHT = 1, MAX_FAULTS = 0, TICKET_HAS_GATE = true).*
}

// The same code with one request at a time and one database error.
module credential_budget_serial_fault {
  import credential_budget(BUDGET = 2, IN_FLIGHT = 1, MAX_FAULTS = 1, TICKET_HAS_GATE = true).*
}

// The same code with as many requests in flight as the size of the bucket.
module credential_budget_at_budget {
  import credential_budget(BUDGET = 2, IN_FLIGHT = 2, MAX_FAULTS = 0, TICKET_HAS_GATE = true).*
}

// The code before the ticket route had the gate, with one request at a time.
module credential_budget_open_tickets {
  import credential_budget(BUDGET = 2, IN_FLIGHT = 1, MAX_FAULTS = 0, TICKET_HAS_GATE = false).*
}
