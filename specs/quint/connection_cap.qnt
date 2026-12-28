// -*- mode: Bluespec; -*-

// Model of the leased connection cap: internal/ratelimit/leased_connection_cap.go
// (the process side) and internal/ratelimit/postgres_connection_cap.go (the
// shared grant store). Each application process ("holder") keeps permits in
// memory and talks to the store only to get capacity, to renew its lease, or
// to give capacity back.
//
// Not in the model: the burst budget (sustained == ceiling here), a change of
// the caps, clock skew, and the duration of a store call (a call is one step).
module connection_cap {
  // The renew loop does a full Sync for a tenant that Renew did not return.
  const RENEW_RESYNCS: bool
  // A Sync that returns an error drops the local headroom (allocated = used).
  const SYNC_ERROR_DROPS_HEADROOM: bool

  pure val HOLDERS = Set("a", "b")
  pure val CEILING = 4
  // grantBlockSize: the permits a holder asks for above its use.
  pure val BLOCK = 1
  // The database lease and localGrantValidity (lease * 2 / 3), in ticks.
  // The renew loop runs one time in each tick.
  pure val LEASE = 3
  pure val VALIDITY = 2
  // emergencyAllowance: admissions a holder may make when the store fails.
  pure val EMERGENCY = 1
  pure val MAX_TIME = 5
  // Store calls that may fail in one run. This keeps the state space small.
  pure val MAX_FAULTS = 2
  // Ticks without a store fault after which the store must know each holder.
  pure val HEAL = 2

  // realtime_connection_grants, one row for each holder.
  type Row = { live: bool, allocated: int, used: int, expiresAt: int }
  // localGrant.
  type Grant = { allocated: int, used: int, emergency: int, expiresAt: int }
  // Ambiguous: the store committed, but the caller got an error (a timeout
  // or a lost connection after COMMIT was sent).
  type Outcome = Ok | Fail | Ambiguous

  type SyncResult = { rows: str -> Row, allocated: int }
  type Effect = { grant: Grant, rows: str -> Row, enabled: bool, admitted: bool, fault: bool }

  pure val noRow: Row = { live: false, allocated: 0, used: 0, expiresAt: 0 }
  pure val noGrant: Grant = { allocated: 0, used: 0, emergency: 0, expiresAt: 0 }

  pure def min(a: int, b: int): int = if (a < b) a else b
  pure def max(a: int, b: int): int = if (a > b) a else b

  // postgresGrantStore.Sync: prune expired rows, then give the holder
  // min(used + requested, ceiling - allocated to others), but never less
  // than the connections it reports.
  pure def storeSync(rows: str -> Row, h: str, used: int, requested: int, t: int): SyncResult = {
    pure val pruned = rows.keys().mapBy(x =>
      if (rows.get(x).live and rows.get(x).expiresAt <= t) noRow else rows.get(x))
    pure val other = HOLDERS.exclude(Set(h)).fold(0, (sum, x) => sum + pruned.get(x).allocated)
    pure val allocated = max(min(used + requested, max(0, CEILING - other)), used)
    {
      rows: if (allocated > 0 or used > 0)
              pruned.set(h, { live: true, allocated: allocated, used: used, expiresAt: t + LEASE })
            else pruned,
      allocated: allocated,
    }
  }

  // The local grant after a Sync that returned an error. The store row can
  // have a smaller allocation than the local grant, but never less than `used`.
  pure def syncFailed(g: Grant): Grant =
    if (SYNC_ERROR_DROPS_HEADROOM) { ...g, allocated: g.used } else g

  // acquireEmergency, after the Sync of Acquire returned an error.
  pure def emergencyAdmit(g: Grant, rows: str -> Row): Effect = {
    pure val g1 = syncFailed(g)
    if (g1.emergency < EMERGENCY)
      { grant: { ...g1, emergency: g1.emergency + 1 }, rows: rows, enabled: true, admitted: false, fault: true }
    else
      { grant: g1, rows: rows, enabled: true, admitted: false, fault: true }
  }

  pure def admitAfterSync(g: Grant, s: SyncResult, t: int): Effect = {
    pure val synced = { ...g, allocated: s.allocated, expiresAt: t + VALIDITY }
    if (synced.used >= synced.allocated)
      { grant: synced, rows: s.rows, enabled: true, admitted: false, fault: false }
    else
      { grant: { ...synced, used: synced.used + 1 }, rows: s.rows, enabled: true, admitted: true, fault: false }
  }

  // LeasedConnectionCap.Acquire.
  pure def acquireEffect(g: Grant, rows: str -> Row, h: str, t: int, o: Outcome): Effect =
    if (g.used < g.allocated and t < g.expiresAt)
      // Fast path: no store call, so only one outcome.
      { grant: { ...g, used: g.used + 1 }, rows: rows, enabled: o == Ok, admitted: true, fault: false }
    else {
      pure val s = storeSync(rows, h, g.used, BLOCK, t)
      match o {
        | Ok => admitAfterSync(g, s, t)
        | Fail => emergencyAdmit(g, rows)
        | Ambiguous => emergencyAdmit(g, s.rows)
      }
    }

  // LeasedConnectionCap.Release with shouldReclaim, reclaim and releaseStore.
  pure def releaseEffect(g: Grant, rows: str -> Row, h: str, t: int, o: Outcome): Effect = {
    pure val g1 = if (g.emergency > 0) { ...g, emergency: g.emergency - 1 } else { ...g, used: g.used - 1 }
    pure val reclaim = g1.used > 0 and g1.emergency == 0 and g1.allocated - g1.used > 2 * BLOCK
    pure val s = storeSync(rows, h, g1.used, BLOCK, t)
    pure val idle = { ...g1, allocated: 0, expiresAt: 0 }
    if (g.used + g.emergency == 0)
      { grant: g, rows: rows, enabled: false, admitted: false, fault: false }
    else if (g1.used + g1.emergency > 0 and not(reclaim))
      { grant: g1, rows: rows, enabled: o == Ok, admitted: false, fault: false }
    else if (g1.used + g1.emergency > 0)
      match o {
        | Ok => { grant: { ...g1, allocated: s.allocated, expiresAt: t + VALIDITY }, rows: s.rows,
                  enabled: true, admitted: false, fault: false }
        | Fail => { grant: syncFailed(g1), rows: rows, enabled: true, admitted: false, fault: true }
        | Ambiguous => { grant: syncFailed(g1), rows: s.rows, enabled: true, admitted: false, fault: true }
      }
    else
      match o {
        | Ok => { grant: idle, rows: rows.set(h, noRow), enabled: true, admitted: false, fault: false }
        | Fail => { grant: idle, rows: rows, enabled: true, admitted: false, fault: true }
        | Ambiguous => { grant: idle, rows: rows.set(h, noRow), enabled: true, admitted: false, fault: true }
      }
  }

  // renewAll for one tenant, with postgresGrantStore.Renew. It is one step
  // here because Sync, Renew and Release all lock the state row of the tenant
  // before they read a grant. Renew updates
  // only a row that is still live; it does not change `allocated`.
  pure def renewEffect(g: Grant, rows: str -> Row, h: str, t: int, o: Outcome): Effect = {
    pure val row = rows.get(h)
    pure val renewable = row.live and row.expiresAt > t
    pure val renewedRows = rows.set(h, { ...row, used: g.used, expiresAt: t + LEASE })
    // restoreGrant: a Sync with one block, as in Acquire.
    pure val s = storeSync(rows, h, g.used, BLOCK, t)
    if (g.used == 0)
      { grant: g, rows: rows, enabled: o == Ok, admitted: false, fault: false }
    else if (renewable)
      match o {
        | Ok => { grant: { ...g, expiresAt: t + VALIDITY }, rows: renewedRows, enabled: true, admitted: false, fault: false }
        | Fail => { grant: g, rows: rows, enabled: true, admitted: false, fault: true }
        | Ambiguous => { grant: g, rows: renewedRows, enabled: true, admitted: false, fault: true }
      }
    else if (RENEW_RESYNCS)
      match o {
        | Ok => { grant: { ...g, allocated: s.allocated, expiresAt: t + VALIDITY }, rows: s.rows,
                  enabled: true, admitted: false, fault: false }
        | Fail => { grant: syncFailed(g), rows: rows, enabled: true, admitted: false, fault: true }
        | Ambiguous => { grant: syncFailed(g), rows: s.rows, enabled: true, admitted: false, fault: true }
      }
    else
      // The row is gone or expired: Renew returns no row and the loop does nothing.
      match o {
        | Ok => { grant: g, rows: rows, enabled: true, admitted: false, fault: false }
        | Fail => { grant: g, rows: rows, enabled: true, admitted: false, fault: true }
        | Ambiguous => { grant: g, rows: rows, enabled: false, admitted: false, fault: true }
      }
  }

  var now: int
  var rows: str -> Row
  var grants: str -> Grant
  // The tick in which each holder last ran its renew loop.
  var lastRenew: str -> int
  // The time of the last store fault, or -1.
  var lastFault: int
  var faults: int

  val totalUsed = HOLDERS.fold(0, (sum, h) => sum + grants.get(h).used)
  val totalEmergency = HOLDERS.fold(0, (sum, h) => sum + grants.get(h).emergency)

  action init = all {
    now' = 0,
    rows' = HOLDERS.mapBy(_ => noRow),
    grants' = HOLDERS.mapBy(_ => noGrant),
    lastRenew' = HOLDERS.mapBy(_ => 0),
    lastFault' = -1,
    faults' = 0,
  }

  action apply(h: str, e: Effect): bool = all {
    e.enabled,
    e.fault implies faults < MAX_FAULTS,
    grants' = grants.set(h, e.grant),
    rows' = e.rows,
    lastFault' = if (e.fault) now else lastFault,
    faults' = if (e.fault) faults + 1 else faults,
    now' = now,
  }

  action acquire(h: str, o: Outcome): bool = all {
    apply(h, acquireEffect(grants.get(h), rows, h, now, o)),
    lastRenew' = lastRenew,
  }

  action release(h: str, o: Outcome): bool = all {
    apply(h, releaseEffect(grants.get(h), rows, h, now, o)),
    lastRenew' = lastRenew,
  }

  action renew(h: str, o: Outcome): bool = all {
    lastRenew.get(h) < now,
    apply(h, renewEffect(grants.get(h), rows, h, now, o)),
    lastRenew' = lastRenew.set(h, now),
  }

  // Time moves only after each holder ran its renew loop in this tick. A
  // holder that is too slow to renew is the same as a renewal that fails.
  action tick = all {
    now < MAX_TIME,
    HOLDERS.forall(h => lastRenew.get(h) == now),
    now' = now + 1,
    rows' = rows,
    grants' = grants,
    lastRenew' = lastRenew,
    lastFault' = lastFault,
    faults' = faults,
  }

  action step = {
    nondet h = HOLDERS.oneOf()
    nondet o = Set(Ok, Fail, Ambiguous).oneOf()
    any {
      acquire(h, o),
      release(h, o),
      renew(h, o),
      tick,
    }
  }

  // --- Properties ---

  // A local grant that is still valid is backed by a live store row with at
  // least the same allocation. This is the purpose of localGrantValidity.
  val leaseCoversLocalGrant = HOLDERS.forall(h => {
    val g = grants.get(h)
    val row = rows.get(h)
    (g.allocated > 0 and now < g.expiresAt) implies
      (row.live and row.expiresAt > now and row.allocated >= g.allocated)
  })

  // While no store call has failed, the region admits at most the ceiling.
  val noFaultNoOverAdmission = lastFault < 0 implies totalUsed <= CEILING

  // Emergency admissions are bounded in each process.
  val emergencyBounded = HOLDERS.forall(h => grants.get(h).emergency <= EMERGENCY)

  // Some ticks after the last fault, the store has a live row for each
  // holder that has connections. If not, other holders get that capacity too.
  val storeKnowsHoldersAfterHeal = (lastFault < 0 or now - lastFault >= HEAL) implies
    HOLDERS.forall(h => {
      val g = grants.get(h)
      val row = rows.get(h)
      g.used > 0 implies (row.live and row.expiresAt > now and row.allocated >= g.used)
    })
}

// The Go code before the two fixes.
module connection_cap_before {
  import connection_cap(RENEW_RESYNCS = false, SYNC_ERROR_DROPS_HEADROOM = false).*
}

// The Go code as it is.
module connection_cap_current {
  import connection_cap(RENEW_RESYNCS = true, SYNC_ERROR_DROPS_HEADROOM = true).*
}
