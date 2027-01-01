// -*- mode: Bluespec; -*-

// A fleet connection of a Game Project: the address and the sealed
// credentials of a cluster of the tenant. A fleet can point at a connection.
// A start runs the game server on the connection of the fleet, and a stop
// uses the connection that the allocation row records.
//
// Sources of the steps that the code has:
// internal/fleet/manager.go (Manager.Allocate, endNotUsed, cleanupTry,
// cleanupAfterMarkReadyFailure, markFailed, Manager.Deallocate, stopByLabel,
// release), internal/fleet/target.go (startTarget, checkGrant,
// checkConnection, stopTarget), internal/fleet/store.go (InsertPending,
// recheckConnection), internal/fleet/plugin/errors.go (checkEcho),
// internal/rbac/rbac.go (FeatureEnabled, which answers from the cache of the
// process, and FeatureGrantedTx, which reads the row),
// internal/db/queries/fleet.sql (LockProjectForAllocationCap,
// CountUnreleasedAllocationsForProject, CreatePendingAllocation,
// MarkAllocationReady, MarkAllocationFailed,
// ReleasePendingAllocationWithoutRef),
// internal/db/queries/fleet_connections.sql (GetFleetConnection),
// internal/fleet/admin.go (DeleteFleet, a soft delete with no project lock
// that live rows do not stop).
//
// From the design, code not yet written: the delete of a connection, the
// change of a locked field, the replace of a credential, the move of a fleet
// to another connection, the stop of the game servers after the removal of
// the fleet_connections grant (stopRevokedConnections), and the release of a
// row by a platform admin. The actions of these steps say so. When that code
// is written, compare each of these actions with it.
//
// InsertPending does not read the fleet again. A fleet that moves or is
// deleted after the first read does not stop the start: the start and its
// row keep the connection of the first read. The history flag fleetChanged
// records this case, and all properties are checked with it.
//
// One project, one fleet, two connections of the project, two starts. Each
// transaction runs READ COMMITTED (db.Pool.Q). A row is live while
// released_at IS NULL. The variable srv of a start is the truth that the
// code cannot see: where a server of the start can run.
//
// InsertPending has one step for each statement: the project lock, the
// second read of the connection, the grant read with no cache, and the count
// with the insert and the commit. The count and the insert are one step,
// because each other writer that reads the rows takes the lock. The grant
// writers take no lock, so a grant removal can commit between the grant read
// and the commit.
//
// Manager.Deallocate is one step. It reads the row, calls the plugin and
// releases the row. An order with a step of another actor between these
// parts gives the same result in the model: ReleasePendingWithoutRef
// releases a pending row only while it has no reference, and the code reads
// the row again when it changed.
//
// Not in the model: the retries of Allocate, a start that the plugin refuses
// with no server or with ErrCapacity (the row ends and no server runs), a
// lost answer that the label search cleans up, a crash of the process, the
// cleanup job (the reconcile of each connection is not written yet), a
// connection of another tenant or project (the fleet write refuses it, and
// the second read compares the tenant and the project once: no race), the
// platform default backend, the call limit of each connection
// (ErrConnectionBusy ends a start before the insert), Watch, a grant that is
// given back. The grant cache is one value for all hosts; refreshCache can
// run at any time, so one start can read it stale and the other fresh.
module fleet_connection {
  // true: InsertPending reads the connection again under the project lock
  // and refuses a deleted connection or a changed locked version
  // (recheckConnection).
  const RECHECK_CONNECTION: bool
  // true: the grant read in the insert transaction reads the row
  // (FeatureGrantedTx). false: it answers from the cache (FeatureEnabledTx).
  const UNCACHED_SECOND_READ: bool
  // true: InsertPending always takes the project lock. false: only when a
  // live limit is set, as the code did before project connections.
  const ALWAYS_LOCK: bool
  // true: the live limit counts each row with released_at IS NULL
  // (CountUnreleasedAllocationsForProject). false: only pending and ready
  // rows.
  const LIMIT_COUNTS_UNRELEASED: bool
  // true: the start call sends the connection row of the second read.
  // false: the row of the first read (startTarget).
  const START_USES_SECOND_READ: bool
  // true: a stop goes to the connection of the row (stopTarget). false: to
  // the connection of the fleet now.
  const STOP_USES_ROW_CONNECTION: bool
  // true: the host refuses an answer that does not name the connection of
  // the request (checkEcho). false: it accepts the answer as a good start.
  const ECHO_CHECK: bool
  // true: endNotUsed marks the row failed with mayRun, so the row stays
  // live. false: the row is released.
  const NOT_USED_KEEPS_ROW: bool
  // true: the plugin has a label search (CleanupResolution). false:
  // cleanupTry gets ErrUnsupported and Allocate marks the row failed with
  // mayRun false when the answer was lost.
  const PLUGIN_LABEL_SEARCH: bool
  // Proposed, not in the code: Manager.Deallocate does not release a row on
  // a connection that is pending with no reference, because its start can
  // still send the call.
  const PENDING_STOP_WAITS: bool
  // Design: the delete and the change of a connection take the project lock
  // of LockProjectForAllocationCap.
  const OWNER_TAKES_PROJECT_LOCK: bool
  // Design: the delete and the change of a locked field count each row of
  // the connection with released_at IS NULL. false: only pending and ready
  // rows.
  const OWNER_COUNTS_UNRELEASED: bool
  // Design: the stop after the grant removal reads "no live row" with the
  // project lock.
  const SWEEP_TAKES_PROJECT_LOCK: bool
  // FLEET_MAX_LIVE_ALLOCATIONS of the project. 0: no limit.
  const MAX_LIVE: int
  // Scenario: the owner deletes and changes connections and moves the
  // fleet.
  const OWNER_ACTIONS: bool
  // Scenario: a platform admin removes the grant, and the stop after the
  // removal runs.
  const GRANT_ACTIONS: bool
  // Scenario: the owner deletes the fleet (DeleteFleet). Off in
  // fleet_connection_current only to keep its state space small; on in
  // fleet_connection_current_no_limit and fleet_connection_fixed.
  const FLEET_DELETE: bool

  pure val ACTORS = Set("x", "y")
  pure val CONNS = Set("c1", "c2")
  // The place of a server that the plugin started on its own cluster and
  // not on the connection.
  pure val ELSEWHERE = "else"
  pure val MAX_VER = 2
  pure val MAX_FAULTS = 1

  type Pc = Idle | Resolved | Locked | ConnRead | GrantRead | Pending | Called | Running | Done
  type Status = NoRow | PendingRow | ReadyRow | FailedRow | ShutdownRow
  type Outcome = Started | Lost | NotUsed
  // ver is the version of the row, lockedVer its locked version. A change
  // of a locked field (the address) raises both, the replace of a
  // credential only ver.
  type Conn = { live: bool, ver: int, lockedVer: int }
  type Alloc = {
    pc: Pc,
    // The connection that the first read found, and its locked version: the
    // address where the server of the start runs.
    conn: str,
    lockedVer: int,
    // The version of the row that the start call will send. 0 after the
    // insert.
    credVer: int,
    status: Status,
    live: bool,
    hasRef: bool,
    // Where a server of the start can run: "", a connection, or ELSEWHERE.
    srv: str,
    // History: the first read ran after the grant removal.
    afterRevoke: bool,
    // History: the grant read of the insert ran after the grant removal.
    revokedAtGrantRead: bool,
    // History: the grant was removed when the insert committed.
    revokedAtCommit: bool,
    // History: when the insert committed, the connection was deleted or its
    // locked version was not the one that the first read found.
    goneAtInsert: bool,
    // History: the start call sends an older row version than the one that
    // was stored when the insert committed.
    staleCreds: bool,
    // History: the start call was sent.
    called: bool,
    // History: when the start call was sent, the connection was deleted or
    // its locked version was not the one of the start.
    calledGone: bool,
    // History: the step that refused the start: "conn", "grant", "limit".
    refusedBy: str,
    // History: when the insert committed, the fleet was "deleted", or it
    // pointed at another connection than the one of the first read ("moved").
    // "": neither.
    fleetChanged: str,
    // History: a platform admin released the row.
    adminReleased: bool,
  }

  pure val IDLE: Alloc = {
    pc: Idle, conn: "", lockedVer: 0, credVer: 0, status: NoRow, live: false, hasRef: false, srv: "",
    afterRevoke: false, revokedAtGrantRead: false, revokedAtCommit: false, goneAtInsert: false,
    staleCreds: false, called: false, calledGone: false, refusedBy: "", fleetChanged: "",
    adminReleased: false,
  }

  var conns: str -> Conn
  var fleetConn: str
  // The fleet is not soft-deleted (deleted_at IS NULL).
  var fleetLive: bool
  // The fleet_connections grant row of the tenant.
  var grant: bool
  // The value that the grant cache of the process holds.
  var cache: bool
  // The holder of the project lock. "": free.
  var lock: str
  var allocs: str -> Alloc
  var faults: int
  // A run of the stop after the grant removal found no live row.
  var sweepDone: bool

  action init = all {
    conns' = CONNS.mapBy(_ => { live: true, ver: 1, lockedVer: 1 }),
    fleetConn' = "c1",
    fleetLive' = true,
    grant' = true,
    cache' = true,
    lock' = "",
    allocs' = ACTORS.mapBy(_ => IDLE),
    faults' = 0,
    sweepDone' = false,
  }

  pure def isConn(place: str): bool = CONNS.contains(place)

  // A start that ended with no live row and no server keeps only its
  // history. This makes the state space smaller and changes no step: no
  // action reads such a start again.
  pure def settle(me: Alloc): Alloc =
    if (me.pc == Done and not(me.live) and me.srv == "")
      { ...IDLE, pc: Done, afterRevoke: me.afterRevoke, revokedAtGrantRead: me.revokedAtGrantRead,
        revokedAtCommit: me.revokedAtCommit, goneAtInsert: me.goneAtInsert, staleCreds: me.staleCreds,
        called: me.called, calledGone: me.calledGone, refusedBy: me.refusedBy,
        fleetChanged: me.fleetChanged, adminReleased: me.adminReleased }
    else me

  // allocs with the start a set to me, settled.
  def setAlloc(a: str, me: Alloc): str -> Alloc = allocs.set(a, settle(me))

  // The lock after a that ends its transaction.
  def freeLock(a: str): str = if (lock == a) "" else lock

  // MarkAllocationFailed: a shutdown row does not change. mayRun keeps the
  // row live (released_at NULL), else the row is released.
  pure def markFailed(me: Alloc, ref: bool, mayRun: bool): Alloc =
    if (me.status == ShutdownRow) me
    else me.with("status", FailedRow).with("live", mayRun).with("hasRef", me.hasRef or ref)

  // Manager.Allocate, startTarget: the cached grant read (checkGrant,
  // FeatureEnabled) and the first read of the connection of the fleet
  // (ConnectionSource.Get, deleted_at IS NULL).
  action resolve(a: str): bool = {
    val c = conns.get(fleetConn)
    all {
      allocs.get(a).pc == Idle,
      fleetLive,
      cache,
      c.live,
      allocs' = setAlloc(a, IDLE.with("pc", Resolved).with("conn", fleetConn).with("lockedVer", c.lockedVer)
        .with("credVer", c.ver).with("afterRevoke", not(grant))),
      conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, lock' = lock, faults' = faults, sweepDone' = sweepDone,
    }
  }

  // InsertPending: LockProjectForAllocationCap.
  action takeLock(a: str): bool = {
    val needLock = ALWAYS_LOCK or MAX_LIVE > 0
    all {
      allocs.get(a).pc == Resolved,
      not(needLock) or lock == "",
      lock' = if (needLock) a else lock,
      allocs' = setAlloc(a, allocs.get(a).with("pc", Locked)),
      conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, faults' = faults, sweepDone' = sweepDone,
    }
  }

  // recheckConnection, first part: GetFleetConnection and the compare of the
  // locked version. A refusal rolls back and frees the lock.
  action readConn(a: str): bool = {
    val me = allocs.get(a)
    val c = conns.get(me.conn)
    val ok = not(RECHECK_CONNECTION) or (c.live and c.lockedVer == me.lockedVer)
    val credVer = if (RECHECK_CONNECTION and START_USES_SECOND_READ) c.ver else me.credVer
    all {
      me.pc == Locked,
      allocs' = setAlloc(a,
        if (ok) me.with("pc", ConnRead).with("credVer", credVer)
        else me.with("pc", Done).with("refusedBy", "conn")),
      lock' = if (ok) lock else freeLock(a),
      conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, faults' = faults, sweepDone' = sweepDone,
    }
  }

  // recheckConnection, second part: the fleet_connections grant in the
  // transaction (FeatureGrantedTx).
  action readGrant(a: str): bool = {
    val me = allocs.get(a)
    val ok = if (UNCACHED_SECOND_READ) grant else cache
    all {
      me.pc == ConnRead,
      allocs' = setAlloc(a,
        if (ok) me.with("pc", GrantRead).with("revokedAtGrantRead", not(grant))
        else me.with("pc", Done).with("refusedBy", "grant")),
      lock' = if (ok) lock else freeLock(a),
      conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, faults' = faults, sweepDone' = sweepDone,
    }
  }

  // The rows that the live limit counts.
  def limitCount: int = ACTORS.filter(b => {
    val r = allocs.get(b)
    r.live and (LIMIT_COUNTS_UNRELEASED or Set(PendingRow, ReadyRow).contains(r.status))
  }).size()

  // InsertPending: CountUnreleasedAllocationsForProject (only with a limit),
  // CreatePendingAllocation with the connection id, and the commit.
  action insert(a: str): bool = {
    val me = allocs.get(a)
    val c = conns.get(me.conn)
    val full = MAX_LIVE > 0 and limitCount >= MAX_LIVE
    all {
      me.pc == GrantRead,
      allocs' = setAlloc(a,
        if (full) me.with("pc", Done).with("refusedBy", "limit").with("credVer", 0)
        else me.with("pc", Pending).with("status", PendingRow).with("live", true)
          .with("revokedAtCommit", not(grant))
          .with("goneAtInsert", not(c.live and c.lockedVer == me.lockedVer))
          .with("staleCreds", me.credVer != c.ver)
          .with("fleetChanged", if (not(fleetLive)) "deleted" else if (fleetConn != me.conn) "moved" else "")
          .with("credVer", 0)),
      lock' = freeLock(a),
      conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, faults' = faults, sweepDone' = sweepDone,
    }
  }

  // The start call (backendAllocate). It uses the connection that the start
  // holds in memory, also when the row was released or the connection was
  // deleted since.
  // Started: the plugin started the server and named the connection.
  // Lost: the plugin started the server and the answer was lost (a timeout);
  // cleanupTry then fails (a label search that does not answer) or has no
  // label search (ErrUnsupported), and markFailed runs with no reference.
  // NotUsed: the answer does not name the connection (endNotUsed); the
  // server runs on a cluster that the host does not know.
  action call(a: str, outcome: Outcome): bool = {
    val me = allocs.get(a)
    val c = conns.get(me.conn)
    val base = me.with("called", true).with("calledGone", not(c.live and c.lockedVer == me.lockedVer))
    all {
      me.pc == Pending,
      outcome == Started or faults < MAX_FAULTS,
      faults' = if (outcome == Started) faults else faults + 1,
      allocs' = setAlloc(a, match outcome {
        | Started => base.with("pc", Called).with("srv", me.conn)
        | Lost => markFailed(base, false, PLUGIN_LABEL_SEARCH).with("pc", Done).with("srv", me.conn)
        | NotUsed =>
          if (ECHO_CHECK) markFailed(base, true, NOT_USED_KEEPS_ROW).with("pc", Done).with("srv", ELSEWHERE)
          else base.with("pc", Called).with("srv", ELSEWHERE)
      }),
      conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, lock' = lock, sweepDone' = sweepDone,
    }
  }

  // MarkReady after a good answer. 0 rows (a stop released the pending row)
  // runs cleanupAfterMarkReadyFailure: a stop with the connection in memory;
  // when it fails, MarkFailed with mayRun, which changes no shutdown row.
  action markReady(a: str, stopOk: bool): bool = {
    val me = allocs.get(a)
    val pending = me.status == PendingRow
    all {
      me.pc == Called,
      if (pending) stopOk else (stopOk or faults < MAX_FAULTS),
      faults' = if (stopOk) faults else faults + 1,
      allocs' = setAlloc(a,
        if (pending) me.with("pc", Running).with("status", ReadyRow).with("hasRef", true)
        else if (stopOk) me.with("pc", Done).with("srv", "")
        else markFailed(me, true, true).with("pc", Done)),
      conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, lock' = lock, sweepDone' = sweepDone,
    }
  }

  // The connection that a stop of the row of a uses.
  def stopTarget(a: str): str = if (STOP_USES_ROW_CONNECTION) allocs.get(a).conn else fleetConn

  // A stop of a live row can run: stopTarget opens the credentials only of a
  // live connection (GetForStop, then Open refuses a deleted row). A server
  // on another cluster: the plugin that did not name the connection in the
  // start does not name it in the stop, so checkEcho refuses and the row
  // stays.
  def canStop(a: str): bool = {
    val me = allocs.get(a)
    all {
      me.live,
      conns.get(stopTarget(a)).live,
      me.srv != ELSEWHERE,
      not(PENDING_STOP_WAITS) or me.status != PendingRow,
    }
  }

  // The stop removes the server when the target is the connection of the
  // server with the same locked version (address). Else the plugin finds
  // nothing there (NotFound is a good stop). Then the row is released.
  def stopped(a: str): Alloc = {
    val me = allocs.get(a)
    val t = stopTarget(a)
    val found = me.srv == t and conns.get(t).lockedVer == me.lockedVer
    me.with("srv", if (found) "" else me.srv).with("status", ShutdownRow).with("live", false)
      .with("pc", if (me.pc == Running) Done else me.pc)
  }

  // Manager.Deallocate (a stop from the API, the control panel or the
  // matchmaker): the reference, or the label search for a pending row with
  // no reference (stopByLabel), then release (ReleasePendingWithoutRef for a
  // pending row). The start of a pending row goes on.
  action stop(a: str): bool = all {
    canStop(a),
    allocs' = setAlloc(a, stopped(a)),
    conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, lock' = lock, faults' = faults, sweepDone' = sweepDone,
  }

  // The rows that refuse a delete or a change of a locked field of c.
  def ownerCount(c: str): bool = ACTORS.exists(b => {
    val r = allocs.get(b)
    r.live and r.conn == c and (OWNER_COUNTS_UNRELEASED or Set(PendingRow, ReadyRow).contains(r.status))
  })

  // From the design, code not yet written (DeleteConnection): one
  // transaction that refuses a connection with a live fleet or a counted row.
  action deleteConn(c: str): bool = all {
    OWNER_ACTIONS,
    conns.get(c).live,
    fleetConn != c or not(fleetLive),
    not(ownerCount(c)),
    not(OWNER_TAKES_PROJECT_LOCK) or lock == "",
    conns' = conns.set(c, conns.get(c).with("live", false)),
    fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, lock' = lock, allocs' = allocs, faults' = faults, sweepDone' = sweepDone,
  }

  // From the design, code not yet written (UpdateConnection with a locked
  // field): refuses a connection with a counted row.
  action changeLocked(c: str): bool = {
    val old = conns.get(c)
    all {
      OWNER_ACTIONS,
      old.live,
      old.ver < MAX_VER,
      not(ownerCount(c)),
      not(OWNER_TAKES_PROJECT_LOCK) or lock == "",
      conns' = conns.set(c, old.with("ver", old.ver + 1).with("lockedVer", old.ver + 1)),
      fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, lock' = lock, allocs' = allocs, faults' = faults, sweepDone' = sweepDone,
    }
  }

  // From the design, code not yet written (UpdateConnection with secret
  // fields only): allowed while rows are live.
  action replaceCredential(c: str): bool = {
    val old = conns.get(c)
    all {
      OWNER_ACTIONS,
      old.live,
      old.ver < MAX_VER,
      not(OWNER_TAKES_PROJECT_LOCK) or lock == "",
      conns' = conns.set(c, old.with("ver", old.ver + 1)),
      fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, lock' = lock, allocs' = allocs, faults' = faults, sweepDone' = sweepDone,
    }
  }

  // From the design, code not yet written (UpdateFleet with connection_id):
  // the fleet moves to another live connection. No project lock.
  action moveFleet(c: str): bool = all {
    OWNER_ACTIONS,
    fleetLive,
    c != fleetConn,
    conns.get(c).live,
    fleetConn' = c,
    conns' = conns, fleetLive' = fleetLive, grant' = grant, cache' = cache, lock' = lock, allocs' = allocs, faults' = faults, sweepDone' = sweepDone,
  }

  // DeleteFleet: a soft delete with no project lock. Live rows do not stop
  // it, and it stops no server. A start that read the fleet before goes on.
  action deleteFleet = all {
    OWNER_ACTIONS,
    FLEET_DELETE,
    fleetLive,
    fleetLive' = false,
    conns' = conns, fleetConn' = fleetConn, grant' = grant, cache' = cache, lock' = lock, allocs' = allocs, faults' = faults, sweepDone' = sweepDone,
  }

  // From the design, code not yet written: a platform admin releases the
  // failed row of a start whose answer did not name the connection. No stop
  // can end this row (canStop), so this is the only way out. The admin first
  // stops the server on the other cluster, outside ggscale, or finds that it
  // does not run; the model takes this as done (srv becomes ""). No project
  // lock: a release only lowers the count.
  action adminRelease(a: str): bool = {
    val me = allocs.get(a)
    all {
      me.live,
      me.status == FailedRow,
      me.srv == ELSEWHERE,
      allocs' = setAlloc(a, me.with("live", false).with("srv", "").with("adminReleased", true)),
      conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive, grant' = grant, cache' = cache, lock' = lock, faults' = faults, sweepDone' = sweepDone,
    }
  }

  // A platform admin removes the fleet_connections grant. No lock. The cache
  // keeps the old value.
  action revokeGrant = all {
    GRANT_ACTIONS,
    grant,
    grant' = false,
    conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,cache' = cache, lock' = lock, allocs' = allocs, faults' = faults, sweepDone' = sweepDone,
  }

  // The cache entry ends (FEATURE_GRANT_CACHE_TTL) or is dropped.
  action refreshCache = all {
    GRANT_ACTIONS,
    cache != grant,
    cache' = grant,
    conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, lock' = lock, allocs' = allocs, faults' = faults, sweepDone' = sweepDone,
  }

  // From the design, code not yet written (stopRevokedConnections): after
  // the grant removal, Deallocate of each live row that has a backend_ref. A
  // pending row is left for the next run.
  action sweepStop(a: str): bool = all {
    GRANT_ACTIONS,
    not(grant),
    not(sweepDone),
    allocs.get(a).status != PendingRow,
    allocs.get(a).hasRef,
    canStop(a),
    allocs' = setAlloc(a, stopped(a)),
    conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, lock' = lock, faults' = faults, sweepDone' = sweepDone,
  }

  // From the design, code not yet written: a run that lists no live row of
  // a connection.
  action sweepEnd = all {
    GRANT_ACTIONS,
    not(grant),
    not(sweepDone),
    ACTORS.forall(a => not(allocs.get(a).live)),
    not(SWEEP_TAKES_PROJECT_LOCK) or lock == "",
    sweepDone' = true,
    conns' = conns, fleetConn' = fleetConn, fleetLive' = fleetLive,grant' = grant, cache' = cache, lock' = lock, allocs' = allocs, faults' = faults,
  }

  action step = {
    nondet a = ACTORS.oneOf()
    nondet c = CONNS.oneOf()
    nondet outcome = Set(Started, Lost, NotUsed).oneOf()
    nondet ok = Set(true, false).oneOf()
    any {
      resolve(a), takeLock(a), readConn(a), readGrant(a), insert(a), call(a, outcome), markReady(a, ok), stop(a),
      // Only c1 changes: the fleet starts on c1, and a move to c2 and back
      // covers the second connection.
      deleteConn(c), changeLocked("c1"), replaceCredential("c1"), moveFleet(c), deleteFleet,
      revokeGrant, refreshCache, sweepStop(a), sweepEnd, adminRelease(a),
    }
  }

  // Properties.

  // No start call goes to a connection that was deleted, or whose locked
  // fields changed, before the insert committed.
  val noCallOnConnectionGoneBeforeInsert = ACTORS.forall(a =>
    not(allocs.get(a).called and allocs.get(a).goneAtInsert))

  // No start call goes to a connection that is deleted or changed at the
  // time of the call.
  val noCallOnGoneConnection = ACTORS.forall(a => not(allocs.get(a).calledGone))

  // A start whose first read (with the cache) ran after the grant removal
  // sends no start call.
  val noStartAfterRevoke = ACTORS.forall(a =>
    not(allocs.get(a).called and allocs.get(a).afterRevoke))

  // A start whose grant read in the insert ran after the grant removal sends
  // no start call.
  val noStartAfterRevokeBeforeGrantRead = ACTORS.forall(a =>
    not(allocs.get(a).called and allocs.get(a).revokedAtGrantRead))

  // A start whose insert committed after the grant removal sends no start
  // call.
  val noStartAfterRevokeBeforeCommit = ACTORS.forall(a =>
    not(allocs.get(a).called and allocs.get(a).revokedAtCommit))

  // The live rows of the project stay at or below the limit.
  val liveRowsUnderLimit = MAX_LIVE == 0 or ACTORS.filter(a => allocs.get(a).live).size() <= MAX_LIVE

  // After the start call and before MarkReady (pc Called) the start holds
  // its server: MarkReady makes the row ready, or the start stops the server.
  // The properties about servers leave out such a server when its row is
  // released, and see it again when the start ends.
  def held(a: str): bool = allocs.get(a).pc == Called

  // The servers that can run stay at or below the limit.
  val serversUnderLimit = MAX_LIVE == 0 or ACTORS.filter(a =>
    allocs.get(a).srv != "" and (allocs.get(a).live or not(held(a)))).size() <= MAX_LIVE

  // A stop of a live row reaches the server of the row on its connection,
  // also after the fleet moved.
  val stopReachesServerOfLiveRow = ACTORS.forall(a => {
    val me = allocs.get(a)
    val t = stopTarget(a)
    (isConn(me.srv) and me.live) implies
      (t == me.srv and conns.get(t).live and conns.get(t).lockedVer == me.lockedVer)
  })

  // Each server that can run on a connection has a live row, so a stop of
  // the row can reach it.
  val serverOnConnectionHasLiveRow = ACTORS.forall(a => {
    val me = allocs.get(a)
    (isConn(me.srv) and not(held(a))) implies (me.live and me.conn == me.srv)
  })

  // A connection with a live row is not deleted.
  val liveRowHasConnection = ACTORS.forall(a =>
    allocs.get(a).live implies conns.get(allocs.get(a).conn).live)

  // A connection where a server can run is not deleted.
  val serverHasConnection = ACTORS.forall(a =>
    (isConn(allocs.get(a).srv) and not(held(a))) implies conns.get(allocs.get(a).srv).live)

  // The locked fields do not change while a row is live.
  val addressLockedWhileActive = ACTORS.forall(a =>
    allocs.get(a).live implies conns.get(allocs.get(a).conn).lockedVer == allocs.get(a).lockedVer)

  // A ready row names the place of its server.
  val readyRowNamesItsServer = ACTORS.forall(a =>
    allocs.get(a).status == ReadyRow implies allocs.get(a).srv == allocs.get(a).conn)

  // The start call sends the credentials that were stored when the insert
  // committed.
  val noStaleCredentialCall = ACTORS.forall(a =>
    not(allocs.get(a).called and allocs.get(a).staleCreds))

  // Each server that can run has a way to end it. A server on a connection
  // has a live row whose stop reaches it. A server that the plugin started
  // on another cluster (the answer did not name the connection) has a failed
  // live row. No stop can end that row or reach that server: canStop is
  // false for it, and only adminRelease ends the row. So "a stop reaches
  // each server that can run" holds only for the servers on a connection.
  val eachServerCanBeEnded = ACTORS.forall(a => {
    val me = allocs.get(a)
    val t = stopTarget(a)
    (me.srv != "" and not(held(a))) implies (
      if (me.srv == ELSEWHERE) me.live and me.status == FailedRow
      else me.live and t == me.srv and conns.get(t).live and conns.get(t).lockedVer == me.lockedVer)
  })

  // After a run of the stop after the grant removal found no live row, no
  // server can run and no row is live.
  val noServerAfterRevokeSweep = sweepDone implies
    ACTORS.forall(a => (allocs.get(a).srv == "" or held(a)) and not(allocs.get(a).live))

  // Witnesses. A violation shows that the model reaches the state.
  val neverRunning = ACTORS.forall(a => allocs.get(a).pc != Running)
  val neverNotUsedRow = not(ACTORS.exists(a =>
    allocs.get(a).live and allocs.get(a).status == FailedRow and allocs.get(a).srv == ELSEWHERE))
  val neverLostRow = not(ACTORS.exists(a =>
    allocs.get(a).live and allocs.get(a).status == FailedRow and isConn(allocs.get(a).srv)))
  val neverDeleted = CONNS.forall(c => conns.get(c).live)
  val neverMovedWhileRunning = not(ACTORS.exists(a =>
    isConn(allocs.get(a).srv) and allocs.get(a).live and fleetConn != allocs.get(a).srv))
  val neverReplacedWhileRunning = not(ACTORS.exists(a =>
    isConn(allocs.get(a).srv) and allocs.get(a).live and conns.get(allocs.get(a).srv).ver > 1))
  val neverStaleCachePass = not(ACTORS.exists(a => allocs.get(a).afterRevoke))
  val neverRecheckRefused = not(ACTORS.exists(a => allocs.get(a).refusedBy == "conn"))
  val neverGrantRefused = not(ACTORS.exists(a => allocs.get(a).refusedBy == "grant"))
  val neverLimitRefused = not(ACTORS.exists(a => allocs.get(a).refusedBy == "limit"))
  val neverSwept = not(sweepDone)
  val neverPendingReleasedBeforeCall = not(ACTORS.exists(a =>
    allocs.get(a).pc == Pending and allocs.get(a).status == ShutdownRow))
  val neverTwoLiveRows = not(ACTORS.forall(a => allocs.get(a).live))
  val neverAdminReleased = not(ACTORS.exists(a => allocs.get(a).adminReleased))
  val neverCallAfterFleetMoved = not(ACTORS.exists(a =>
    allocs.get(a).called and allocs.get(a).fleetChanged == "moved"))
  val neverCallAfterFleetDeleted = not(ACTORS.exists(a =>
    allocs.get(a).called and allocs.get(a).fleetChanged == "deleted"))
}

// The code as built, with the design for the steps that have no code yet,
// and all actions of the owner and of the grant removal.
module fleet_connection_current {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = false,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = true, GRANT_ACTIONS = true, FLEET_DELETE = false).*
}

// The code as built with no live limit: InsertPending takes the lock and
// does not count.
module fleet_connection_current_no_limit {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = false,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 0, OWNER_ACTIONS = true, GRANT_ACTIONS = false, FLEET_DELETE = true).*
}

// The code as built with the proposed rule: a stop does not release a row
// that is pending with no reference.
module fleet_connection_fixed {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = true, GRANT_ACTIONS = true, FLEET_DELETE = true).*
}

// The proposed rule, with a project plugin that has no label search.
module fleet_connection_fixed_no_label_search {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = false, PENDING_STOP_WAITS = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = false, GRANT_ACTIONS = false, FLEET_DELETE = false).*
}

// Each module below turns off one rule of the code as built (or of the
// design) and keeps only the actions that its counterexample needs.

// InsertPending does not read the connection again.
module fleet_connection_no_recheck {
  import fleet_connection(RECHECK_CONNECTION = false, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = false,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = true, GRANT_ACTIONS = false, FLEET_DELETE = false).*
}

// The grant read of the insert answers from the cache (FeatureEnabledTx).
module fleet_connection_cached_grant_read {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = false, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = false,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = false, GRANT_ACTIONS = true, FLEET_DELETE = false).*
}

// InsertPending takes the project lock only with a live limit, and no limit
// is set.
module fleet_connection_lock_only_with_limit {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = false,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = false,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 0, OWNER_ACTIONS = true, GRANT_ACTIONS = false, FLEET_DELETE = false).*
}

// The live limit counts only pending and ready rows.
module fleet_connection_limit_counts_ready_rows {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = false, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = false,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = false, GRANT_ACTIONS = false, FLEET_DELETE = false).*
}

// The start call sends the connection row of the first read.
module fleet_connection_first_read_row {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = false, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = false,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = true, GRANT_ACTIONS = false, FLEET_DELETE = false).*
}

// A stop goes to the connection of the fleet now.
module fleet_connection_stop_by_fleet {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = false,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = false,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = true, GRANT_ACTIONS = false, FLEET_DELETE = false).*
}

// The host does not check the echo of the connection.
module fleet_connection_no_echo_check {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = false, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = false,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = false, GRANT_ACTIONS = false, FLEET_DELETE = false).*
}

// endNotUsed releases the row. On the proposed rule, because the code as
// built already breaks serversUnderLimit.
module fleet_connection_fixed_not_used_released {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = false, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = false, GRANT_ACTIONS = false, FLEET_DELETE = false).*
}

// Design: the delete and the change of a connection take no project lock.
module fleet_connection_owner_no_lock {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = false,
    OWNER_TAKES_PROJECT_LOCK = false, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = true, GRANT_ACTIONS = false, FLEET_DELETE = false).*
}

// Design: the delete and the change count only pending and ready rows.
module fleet_connection_owner_counts_ready_rows {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = false,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = false, SWEEP_TAKES_PROJECT_LOCK = true,
    MAX_LIVE = 1, OWNER_ACTIONS = true, GRANT_ACTIONS = false, FLEET_DELETE = false).*
}

// Design: the stop after the grant removal reads "no live row" without the
// lock. On the proposed rule, because the code as built already breaks
// noServerAfterRevokeSweep.
module fleet_connection_fixed_sweep_no_lock {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, PLUGIN_LABEL_SEARCH = true, PENDING_STOP_WAITS = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = false,
    MAX_LIVE = 1, OWNER_ACTIONS = false, GRANT_ACTIONS = true, FLEET_DELETE = false).*
}
