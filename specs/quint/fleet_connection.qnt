// -*- mode: Bluespec; -*-

// A fleet connection of a Game Project: the address and the sealed
// credentials of a cluster of the tenant. A fleet can point at a connection.
// A start runs the game server on the connection of the fleet, and a stop
// uses the connection that the allocation row records.
//
// Sources:
// internal/fleet/manager.go (Manager.Allocate, endNotUsed, openForStart,
//   cleanupTry, cleanupAfterMarkReadyFailure, markFailed, Manager.Deallocate,
//   stopServer, release),
// internal/fleet/target.go (startTarget, checkGrant, checkConnection,
//   stopTarget),
// internal/fleet/fleets.go (configAD, connectionSealTarget, fleetRowToModel),
// internal/fleet/store.go (InsertPending, recheckConnection, MarkReady,
//   MarkFailed, MarkNotUsed, Release, ReleasePendingWithoutRef),
// internal/fleet/plugin/errors.go (checkEcho),
// internal/rbac/rbac.go (FeatureEnabled, which answers from the cache of
//   the process, and FeatureGrantedTx, which reads the row),
// internal/fleet/connection_admin.go (UpdateConnection, TestChangeValues,
//   prepareChange, checkLockedFree, DeleteConnection, lockForChange,
//   checkProjectAndGrant, ConnectionGrantOff),
// internal/fleet/admin.go (UpdateFleetWithConnection, setFleetConnectionTx,
//   checkConnectionTarget, updateFleetTx, DeleteFleet, RestoreFleet),
// internal/fleet/operator_release.go (OperatorRelease.Release for a row that
//   did not use its connection),
// internal/jobs/fleet_connections.go (stopRevokedConnections, revokedRows),
// internal/db/queries/fleet.sql (LockProjectForAllocationCap,
//   CountUnreleasedAllocationsForProject, CreatePendingAllocation,
//   MarkAllocationReady, MarkAllocationFailed, MarkAllocationNotUsed,
//   ReleaseAllocation, ReleasePendingAllocationWithoutRef),
// internal/db/queries/fleet_connections.sql (GetFleetConnection,
//   LockFleetConnectionForChange, GetFleetConnectionForShare,
//   CountUnreleasedAllocationsForConnection, CountLiveFleetsOnConnection,
//   UpdateFleetConnection, SoftDeleteFleetConnection,
//   ListConnectionAllocationsOfProject).
//
// One project, one fleet, two connections of the project, two starts. Each
// transaction runs READ COMMITTED (db.Pool.Q). A row is live while
// released_at IS NULL. The variable srv of a start is the truth that the
// code cannot see: where a server of the start can run.
//
// A start needs two grants: dedicated_servers (the fleets of the project)
// and fleet_connections (the connections of the tenant). startTarget reads
// both from the cache of the process; recheckConnection reads both again in
// the insert transaction, with no cache. InsertPending has one step for
// each statement: the project lock, the second read of the connection, the
// grant reads with no cache, and the count with the insert and the commit.
// The count and the insert are one step, because each other writer that
// reads the rows takes the lock. The grant writers take no lock, so a grant
// removal can commit between the grant read and the commit.
//
// Manager.Deallocate is one step: the read of the row, the stop call and the
// release. fleet_release.qnt has the stop in three steps, the failed stops,
// the audit rows and the operator release of failing stops. An owner change
// of a connection (UpdateConnection) is three steps: the reads and the
// locked-field check with no lock, the test call, and the save under the
// project lock; checkProjectAndGrant, the read of the connection and
// checkLockedFree are one step, because the save checks each of them again.
// The secret rule of a change is in connection_secret.qnt. The lane order of
// the cleanup job is in fleet_lanes.qnt.
//
// Not in the model: the retries of Allocate, a start that the plugin refuses
// with no server or with ErrCapacity (the row is deleted and no server
// runs), an answer that checkAnswer refuses, a crash of the process and so
// the stop of a stale pending row (the stale start age), the reconcile of
// the cleanup job, a connection of another tenant or project, the platform
// default backend, the call limit of each connection, Watch, a grant that is
// given back, the fleet config values themselves. The grant cache is one
// value for all hosts; refreshCache can run at any time, so one start can
// read it stale and the other fresh.
//
// The sealed fleet config is bound to one target: the connection and a
// digest of its plain settings (connectionSealTarget). The model takes each
// saved change of a connection as a change of its settings, so the target is
// the connection and the version of its row. setFleetConnectionTx refuses a
// move with no new config; moveFleet keeps that move, so the start check
// alone must keep the config on its target.
module fleet_connection {
  // true: InsertPending reads the connection again under the project lock
  // and refuses a deleted connection or a changed locked version
  // (recheckConnection).
  const RECHECK_CONNECTION: bool
  // true: the grant reads in the insert transaction read the rows
  // (FeatureGrantedTx). false: they answer from the cache.
  const UNCACHED_SECOND_READ: bool
  // true: InsertPending always takes the project lock. false: only when a
  // live limit is set.
  const ALWAYS_LOCK: bool
  // true: the live limit counts each row with released_at IS NULL
  // (CountUnreleasedAllocationsForProject). false: only pending and ready
  // rows.
  const LIMIT_COUNTS_UNRELEASED: bool
  // true: the start call sends the connection row of the second read
  // (openForStart). false: the row of the first read.
  const START_USES_SECOND_READ: bool
  // true: a stop goes to the connection of the row (stopTarget). false: to
  // the connection of the fleet now.
  const STOP_USES_ROW_CONNECTION: bool
  // true: the host refuses an answer that does not name the connection of
  // the request (checkEcho). false: it takes the answer as a good start.
  const ECHO_CHECK: bool
  // true: endNotUsed marks the row not used and keeps it live
  // (MarkNotUsed). false: the row is released.
  const NOT_USED_KEEPS_ROW: bool
  // true: Manager.Deallocate refuses the stop of a pending row with no
  // reference while its start can still run (ErrStartInProgress).
  const START_IN_PROGRESS_REFUSED: bool
  // true: MarkAllocationFailed with may_run and MarkAllocationNotUsed make a
  // row that was released with no reference live again.
  const REVIVE_RELEASED_ROW: bool
  // true: the delete and the change of a connection take the project lock
  // (lockForChange).
  const OWNER_TAKES_PROJECT_LOCK: bool
  // true: the delete and the change of a locked field count each row of the
  // connection with released_at IS NULL
  // (CountUnreleasedAllocationsForConnection). false: only pending and
  // ready rows.
  const OWNER_COUNTS_UNRELEASED: bool
  // true: the stop after a grant removal reads the grants and lists the rows
  // under the project lock (revokedRows).
  const SWEEP_TAKES_PROJECT_LOCK: bool
  // true: the stop after a grant removal runs when dedicated_servers or
  // fleet_connections is off (revokedRows, ConnectionGrantOff). false: only
  // when fleet_connections is off.
  const SWEEP_READS_BOTH_GRANTS: bool
  // true: the sealed config is bound to its target (configAD), and a start
  // whose connection row of the second read is not that target stops
  // (checkConnection in openForStart, ErrConfigForOtherTarget).
  const SEAL_BINDS_TARGET: bool
  // FLEET_MAX_LIVE_ALLOCATIONS_PER_PROJECT. 0: no limit.
  const MAX_LIVE: int
  // Scenario: the owner changes and deletes connections and moves the
  // fleet.
  const OWNER_ACTIONS: bool
  // Scenario: the owner deletes and restores the fleet.
  const FLEET_DELETE: bool
  // Scenario: a platform admin removes a grant, and the cleanup job stops
  // the servers after the removal of either grant.
  const GRANT_ACTIONS: bool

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
  type OwnerPc = OIdle | OPrepared | OTested
  // ver is the version of the row, lockedVer its locked version. A change
  // of a locked field (the address) raises both, a change of other fields
  // only ver. A delete raises both (SoftDeleteFleetConnection).
  type Conn = { live: bool, ver: int, lockedVer: int }
  type Alloc = {
    pc: Pc,
    // The connection that the first read found, and its locked version.
    conn: str,
    lockedVer: int,
    // The version of the row that the start call will send. 0 after the
    // insert.
    credVer: int,
    // The connection, and the version of its row, that the fleet config was
    // written for.
    cfgConn: str,
    cfgVer: int,
    status: Status,
    live: bool,
    hasRef: bool,
    // The mark of a start or stop that did not use the connection.
    notUsed: bool,
    // Where a server of the start can run: "", a connection, or ELSEWHERE.
    srv: str,
    // History: the first read ran after a grant removal.
    afterRevoke: bool,
    // History: the grant reads of the insert ran after a grant removal.
    revokedAtGrantRead: bool,
    // History: a grant was removed when the insert committed.
    revokedAtCommit: bool,
    // History: when the insert committed, the connection was deleted or its
    // locked version was not the one that the first read found.
    goneAtInsert: bool,
    // History: the start call sends an older row version than the one that
    // was stored when the insert committed.
    staleCreds: bool,
    // History: the second read passed with a fleet config written for
    // another connection or another version of its row.
    cfgOther: bool,
    // History: the start call was sent.
    called: bool,
    // History: when the start call was sent, the connection was deleted or
    // its locked version was not the one of the start.
    calledGone: bool,
    // History: the step that refused the start: "conn", "grant", "limit".
    refusedBy: str,
    // History: when the insert committed, the fleet was "deleted", or it
    // pointed at another connection than the one of the first read
    // ("moved").
    fleetChanged: str,
    // History: the insert committed after a run of the stop after the grant
    // removal read the grant off under the project lock.
    insertAfterSweepRead: bool,
    // History: a platform admin released the row.
    adminReleased: bool,
  }

  // The state that the starts share.
  type Env = {
    conns: str -> Conn,
    fleetConn: str,
    fleetLive: bool,
    // The connection, and the version of its row, that the fleet config was
    // last written for.
    fleetCfgConn: str,
    fleetCfgVer: int,
    grantDs: bool,
    grantFc: bool,
    cacheDs: bool,
    cacheFc: bool,
    // A run of the stop after the grant removal found no unreleased row
    // but the rows that did not use their connection.
    sweepDone: bool,
    // A run read a grant off under the project lock.
    sweepReadOff: bool,
    // History: the read with no lock of a run found the grants on while a
    // grant was off and a listed row could run.
    sweepSkippedOff: bool,
    // The owner change of a connection in progress.
    ownerPc: OwnerPc,
    ownerConn: str,
    ownerVer: int,
    ownerLocked: bool,
    // History: the test call of a change got a new locked value while a row
    // of the connection was not released.
    lockedTestWhileRowLive: bool,
  }

  pure val IDLE: Alloc = {
    pc: Idle, conn: "", lockedVer: 0, credVer: 0, cfgConn: "", cfgVer: 0, status: NoRow, live: false, hasRef: false,
    notUsed: false, srv: "",
    afterRevoke: false, revokedAtGrantRead: false, revokedAtCommit: false, goneAtInsert: false,
    staleCreds: false, cfgOther: false, called: false, calledGone: false, refusedBy: "", fleetChanged: "",
    insertAfterSweepRead: false, adminReleased: false,
  }

  var env: Env
  // The holder of the project lock. "": free.
  var lock: str
  var allocs: str -> Alloc
  var faults: int

  action init = all {
    env' = {
      conns: CONNS.mapBy(_ => { live: true, ver: 1, lockedVer: 1 }),
      fleetConn: "c1", fleetLive: true, fleetCfgConn: "c1", fleetCfgVer: 1,
      grantDs: true, grantFc: true, cacheDs: true, cacheFc: true,
      sweepDone: false, sweepReadOff: false, sweepSkippedOff: false,
      ownerPc: OIdle, ownerConn: "", ownerVer: 0, ownerLocked: false, lockedTestWhileRowLive: false,
    },
    lock' = "",
    allocs' = ACTORS.mapBy(_ => IDLE),
    faults' = 0,
  }

  pure def isConn(place: str): bool = CONNS.contains(place)

  def granted: bool = env.grantDs and env.grantFc
  def cachedGrants: bool = env.cacheDs and env.cacheFc

  // A start that ended with no live row and no server keeps only its
  // history. This makes the state space smaller and changes no step: no
  // action reads such a start again.
  pure def settle(me: Alloc): Alloc =
    if (me.pc == Done and not(me.live) and me.srv == "")
      { ...IDLE, pc: Done, afterRevoke: me.afterRevoke, revokedAtGrantRead: me.revokedAtGrantRead,
        revokedAtCommit: me.revokedAtCommit, goneAtInsert: me.goneAtInsert, staleCreds: me.staleCreds,
        cfgOther: me.cfgOther, called: me.called, calledGone: me.calledGone, refusedBy: me.refusedBy,
        fleetChanged: me.fleetChanged, insertAfterSweepRead: me.insertAfterSweepRead,
        adminReleased: me.adminReleased, cfgConn: me.cfgConn, conn: me.conn }
    else me

  def setAlloc(a: str, me: Alloc): str -> Alloc = allocs.set(a, settle(me))

  def freeLock(a: str): str = if (lock == a) "" else lock

  // MarkAllocationFailed: a shutdown row does not change, unless may_run
  // and no reference (REVIVE_RELEASED_ROW): then it is live again. mayRun
  // keeps the row live (released_at NULL), else the row is released.
  pure def markFailed(me: Alloc, ref: bool, mayRun: bool, revive: bool): Alloc =
    if (me.status == ShutdownRow and not(mayRun and revive and not(me.hasRef))) me
    else me.with("status", FailedRow).with("live", mayRun).with("hasRef", me.hasRef or ref)

  // MarkAllocationNotUsed: failed, live, the mark. A shutdown row with a
  // reference does not change; one with no reference comes back
  // (REVIVE_RELEASED_ROW).
  pure def markNotUsed(me: Alloc, ref: bool, revive: bool): Alloc =
    if (me.status == ShutdownRow and (me.hasRef or not(revive))) me
    else me.with("status", FailedRow).with("live", true).with("notUsed", true).with("hasRef", me.hasRef or ref)

  // Manager.Allocate, startTarget: the fleet row (live, with its config),
  // the cached reads of dedicated_servers and fleet_connections
  // (checkGrant, FeatureEnabled), and the first read of the connection of
  // the fleet (ConnectionSource.Get, deleted_at IS NULL).
  action resolve(a: str): bool = {
    val c = env.conns.get(env.fleetConn)
    all {
      allocs.get(a).pc == Idle,
      env.fleetLive,
      cachedGrants,
      c.live,
      allocs' = setAlloc(a, IDLE.with("pc", Resolved).with("conn", env.fleetConn).with("lockedVer", c.lockedVer)
        .with("credVer", c.ver).with("cfgConn", env.fleetCfgConn).with("cfgVer", env.fleetCfgVer)
        .with("afterRevoke", not(granted))),
      env' = env, lock' = lock, faults' = faults,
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
      env' = env, faults' = faults,
    }
  }

  // recheckConnection, first part: GetFleetConnection and checkRechecked.
  // A refusal rolls back and frees the lock. With SEAL_BINDS_TARGET the start
  // also stops when the fleet config was written for another connection or
  // another version of the row that the call sends (checkConnection in
  // openForStart; the code deletes the new row with no server, and the model
  // refuses before the insert, which has the same effect on each property).
  action readConn(a: str): bool = {
    val me = allocs.get(a)
    val c = env.conns.get(me.conn)
    val ok = not(RECHECK_CONNECTION) or (c.live and c.lockedVer == me.lockedVer)
    val credVer = if (RECHECK_CONNECTION and START_USES_SECOND_READ) c.ver else me.credVer
    val cfgOther = me.cfgConn != me.conn or me.cfgVer != credVer
    val sealOk = not(SEAL_BINDS_TARGET) or not(cfgOther)
    all {
      me.pc == Locked,
      allocs' = setAlloc(a,
        if (not(ok)) me.with("pc", Done).with("refusedBy", "conn")
        else if (not(sealOk)) me.with("pc", Done).with("refusedBy", "seal")
        else me.with("pc", ConnRead).with("credVer", credVer).with("cfgOther", cfgOther)),
      lock' = if (ok) lock else freeLock(a),
      env' = env, faults' = faults,
    }
  }

  // recheckConnection, second part: dedicated_servers and fleet_connections
  // in the transaction (FeatureGrantedTx).
  action readGrant(a: str): bool = {
    val me = allocs.get(a)
    val ok = if (UNCACHED_SECOND_READ) granted else cachedGrants
    all {
      me.pc == ConnRead,
      allocs' = setAlloc(a,
        if (ok) me.with("pc", GrantRead).with("revokedAtGrantRead", not(granted))
        else me.with("pc", Done).with("refusedBy", "grant")),
      lock' = if (ok) lock else freeLock(a),
      env' = env, faults' = faults,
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
    val c = env.conns.get(me.conn)
    val full = MAX_LIVE > 0 and limitCount >= MAX_LIVE
    all {
      me.pc == GrantRead,
      allocs' = setAlloc(a,
        if (full) me.with("pc", Done).with("refusedBy", "limit").with("credVer", 0)
        else me.with("pc", Pending).with("status", PendingRow).with("live", true)
          .with("revokedAtCommit", not(granted))
          .with("goneAtInsert", not(c.live and c.lockedVer == me.lockedVer))
          .with("staleCreds", me.credVer != c.ver)
          .with("fleetChanged", if (not(env.fleetLive)) "deleted" else if (env.fleetConn != me.conn) "moved" else "")
          .with("insertAfterSweepRead", env.sweepReadOff)
          .with("credVer", 0)),
      lock' = freeLock(a),
      env' = env, faults' = faults,
    }
  }

  // The start call (backendAllocate) with the connection that openForStart
  // opened, also when the row was released or the connection was deleted
  // since.
  // Started: the plugin started the server and named the connection.
  // Lost: the plugin started the server and the answer was lost (a
  // timeout); the label search (cleanupTry) fails too, and markFailed runs
  // with may_run and no reference. A project plugin always has a label
  // search (GetManifest refuses one with none).
  // NotUsed: the answer does not name the connection (endNotUsed); the
  // server runs on a cluster that the host does not know.
  action call(a: str, outcome: Outcome): bool = {
    val me = allocs.get(a)
    val c = env.conns.get(me.conn)
    val base = me.with("called", true).with("calledGone", not(c.live and c.lockedVer == me.lockedVer))
    all {
      me.pc == Pending,
      outcome == Started or faults < MAX_FAULTS,
      faults' = if (outcome == Started) faults else faults + 1,
      allocs' = setAlloc(a, match outcome {
        | Started => base.with("pc", Called).with("srv", me.conn)
        | Lost => markFailed(base, false, true, REVIVE_RELEASED_ROW).with("pc", Done).with("srv", me.conn)
        | NotUsed =>
          if (not(ECHO_CHECK)) base.with("pc", Called).with("srv", ELSEWHERE)
          else if (NOT_USED_KEEPS_ROW) markNotUsed(base, true, REVIVE_RELEASED_ROW).with("pc", Done).with("srv", ELSEWHERE)
          else markFailed(base, true, false, REVIVE_RELEASED_ROW).with("pc", Done).with("srv", ELSEWHERE)
      }),
      env' = env, lock' = lock,
    }
  }

  // MarkReady after a good answer. 0 rows (a stop released the pending row)
  // runs cleanupAfterMarkReadyFailure: a stop with the connection in memory;
  // when it fails, MarkFailed with the reference and may_run.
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
        else markFailed(me, true, true, REVIVE_RELEASED_ROW).with("pc", Done)),
      env' = env, lock' = lock,
    }
  }

  // The connection that a stop of the row of a uses.
  def stopTarget(a: str): str = if (STOP_USES_ROW_CONNECTION) allocs.get(a).conn else env.fleetConn

  // The guards of Manager.Deallocate: a live row, not marked not used
  // (ErrRowNotStoppable), not pending with no reference while its start
  // runs (ErrStartInProgress: with no crash, the start of a pending row
  // always runs), and a live target connection (stopTarget: a deleted one
  // has no credentials).
  def canStop(a: str): bool = {
    val me = allocs.get(a)
    all {
      me.live,
      not(me.notUsed),
      not(START_IN_PROGRESS_REFUSED) or me.status != PendingRow,
      env.conns.get(stopTarget(a)).live,
    }
  }

  // The stop removes the server when the target is the connection of the
  // server with the same locked version (address). Else the plugin finds
  // nothing there (NotFound is a good stop). Then the row is released.
  def stopped(a: str): Alloc = {
    val me = allocs.get(a)
    val t = stopTarget(a)
    val found = me.srv == t and env.conns.get(t).lockedVer == me.lockedVer
    me.with("srv", if (found) "" else me.srv).with("status", ShutdownRow).with("live", false)
      .with("pc", if (me.pc == Running) Done else me.pc)
  }

  // Manager.Deallocate (the API, the control panel, the matchmaker, the
  // cleanup job): stopServer by the reference or the label, then release.
  // withEcho false: the plugin answered the stop with no echo of the
  // connection; stopServer marks the row not used (MarkAllocationNotUsed)
  // and the row stays.
  action stop(a: str, withEcho: bool): bool = all {
    canStop(a),
    withEcho or faults < MAX_FAULTS,
    faults' = if (withEcho) faults else faults + 1,
    allocs' = setAlloc(a, if (withEcho) stopped(a) else markNotUsed(allocs.get(a), true, REVIVE_RELEASED_ROW)),
    env' = env, lock' = lock,
  }

  // OperatorRelease.Release for a row that did not use its connection
  // (ReasonConnectionNotUsed): no stop can end it. The admin confirms that
  // the server is gone, so srv becomes "". The release of a row whose stops
  // fail is in fleet_release.qnt.
  action adminRelease(a: str): bool = {
    val me = allocs.get(a)
    all {
      me.live,
      me.notUsed,
      allocs' = setAlloc(a, me.with("live", false).with("status", ShutdownRow).with("srv", "")
        .with("adminReleased", true).with("pc", if (me.pc == Running) Done else me.pc)),
      env' = env, lock' = lock, faults' = faults,
    }
  }

  // The rows of c that refuse a delete or a change of a locked field.
  def ownerCount(c: str): bool = ACTORS.exists(b => {
    val r = allocs.get(b)
    r.live and r.conn == c and (OWNER_COUNTS_UNRELEASED or Set(PendingRow, ReadyRow).contains(r.status))
  })

  // DeleteConnection: one transaction with the project lock and the row
  // lock: no unreleased row, no live fleet, then the soft delete. It reads
  // no grant.
  action deleteConn(c: str): bool = {
    val old = env.conns.get(c)
    all {
      OWNER_ACTIONS,
      old.live,
      env.fleetConn != c or not(env.fleetLive),
      not(ownerCount(c)),
      not(OWNER_TAKES_PROJECT_LOCK) or lock == "",
      env.ownerPc == OIdle,
      env' = env.with("conns", env.conns.set(c, { live: false, ver: old.ver + 1, lockedVer: old.lockedVer + 1 })),
      allocs' = allocs, lock' = lock, faults' = faults,
    }
  }

  // UpdateConnection (and TestChangeValues) up to the test call:
  // checkProjectAndGrant (both grants, no cache), the read of the
  // connection (its version) and checkLockedFree for a change of a locked
  // field, with no project lock.
  action ownerPrepare(c: str, locked: bool): bool = {
    val old = env.conns.get(c)
    all {
      OWNER_ACTIONS,
      env.ownerPc == OIdle,
      old.live,
      old.ver < MAX_VER,
      granted,
      not(locked) or not(ownerCount(c)),
      env' = env.with("ownerPc", OPrepared).with("ownerConn", c).with("ownerVer", old.ver).with("ownerLocked", locked),
      allocs' = allocs, lock' = lock, faults' = faults,
    }
  }

  // The test call with the new values (testValues).
  action ownerTest: bool = all {
    env.ownerPc == OPrepared,
    env' = env.with("ownerPc", OTested)
      .with("lockedTestWhileRowLive", env.lockedTestWhileRowLive or (env.ownerLocked and ownerCount(env.ownerConn))),
    allocs' = allocs, lock' = lock, faults' = faults,
  }

  // The save of UpdateConnection: checkGrant (no cache), lockForChange, the
  // version check (ErrConnectionStale), the count for a locked change
  // (noUnreleasedRows), then UpdateFleetConnection (version + 1, locked
  // version + 1 for a locked change). A refusal writes nothing.
  action ownerSave: bool = {
    val c = env.ownerConn
    val old = env.conns.get(c)
    val ok = granted and old.live and old.ver == env.ownerVer and not(env.ownerLocked and ownerCount(c))
    all {
      env.ownerPc == OTested,
      not(OWNER_TAKES_PROJECT_LOCK) or lock == "",
      env' = env.with("ownerPc", OIdle).with("conns",
        if (ok) env.conns.set(c, { live: true, ver: old.ver + 1, lockedVer: if (env.ownerLocked) old.lockedVer + 1 else old.lockedVer })
        else env.conns),
      allocs' = allocs, lock' = lock, faults' = faults,
    }
  }

  // UpdateFleetWithConnection: in one transaction, setFleetConnectionTx
  // (checkConnectionTarget: fleet_connections with no cache, the target
  // live with a share lock) and updateFleetTx. withConfig: the change
  // writes a new config, sealed for the target row that the share lock
  // holds; else the stored config stays as it was written. No project lock.
  action moveFleet(c: str, withConfig: bool): bool = all {
    OWNER_ACTIONS,
    env.fleetLive,
    c != env.fleetConn,
    env.grantFc,
    env.conns.get(c).live,
    env' = env.with("fleetConn", c)
      .with("fleetCfgConn", if (withConfig) c else env.fleetCfgConn)
      .with("fleetCfgVer", if (withConfig) env.conns.get(c).ver else env.fleetCfgVer),
    allocs' = allocs, lock' = lock, faults' = faults,
  }

  // UpdateFleet with a new config (updateFleetTx): the values are sealed for
  // the connection of the fleet, read with a share lock, so for the row that
  // is stored when the write commits.
  action enterConfig: bool = all {
    OWNER_ACTIONS,
    env.fleetLive,
    env.conns.get(env.fleetConn).live,
    env.fleetCfgConn != env.fleetConn or env.fleetCfgVer != env.conns.get(env.fleetConn).ver,
    env' = env.with("fleetCfgConn", env.fleetConn).with("fleetCfgVer", env.conns.get(env.fleetConn).ver),
    allocs' = allocs, lock' = lock, faults' = faults,
  }

  // DeleteFleet: a soft delete with no project lock. Live rows do not stop
  // it, and it stops no server. A start that read the fleet before goes on.
  action deleteFleet: bool = all {
    FLEET_DELETE,
    env.fleetLive,
    env' = env.with("fleetLive", false),
    allocs' = allocs, lock' = lock, faults' = faults,
  }

  // RestoreFleet: only while its connection is live (share lock).
  action restoreFleet: bool = all {
    FLEET_DELETE,
    not(env.fleetLive),
    env.conns.get(env.fleetConn).live,
    env' = env.with("fleetLive", true),
    allocs' = allocs, lock' = lock, faults' = faults,
  }

  // A platform admin removes a grant. No lock. The cache keeps the old
  // value.
  action revokeDs: bool = all {
    GRANT_ACTIONS,
    env.grantDs,
    env' = env.with("grantDs", false),
    allocs' = allocs, lock' = lock, faults' = faults,
  }

  action revokeFc: bool = all {
    GRANT_ACTIONS,
    env.grantFc,
    env' = env.with("grantFc", false),
    allocs' = allocs, lock' = lock, faults' = faults,
  }

  // The cache entries end (FEATURE_GRANT_CACHE_TTL) or are dropped.
  action refreshCache: bool = all {
    GRANT_ACTIONS,
    env.cacheDs != env.grantDs or env.cacheFc != env.grantFc,
    env' = env.with("cacheDs", env.grantDs).with("cacheFc", env.grantFc),
    allocs' = allocs, lock' = lock, faults' = faults,
  }

  // The rows that stopRevokedConnections lists (ListConnectionAllocationsOfProject):
  // not released, not marked not used, not pending (the start runs).
  def sweepRows: Set[str] = ACTORS.filter(b => {
    val r = allocs.get(b)
    r.live and not(r.notUsed) and r.status != PendingRow
  })

  // What the grant reads of revokedRows see: a grant that the stop needs is
  // off.
  def sweepSeesOff: bool = if (SWEEP_READS_BOTH_GRANTS) not(granted) else not(env.grantFc)

  // revokedRows: the grants read with no cache, then again under the
  // project lock with the list of the rows. A run that lists no row, and
  // finds no pending row either, has no more work (sweepDone).
  action sweepRead: bool = all {
    GRANT_ACTIONS,
    sweepSeesOff,
    not(SWEEP_TAKES_PROJECT_LOCK) or lock == "",
    env' = env.with("sweepReadOff", true).with("sweepDone", env.sweepDone or
      ACTORS.forall(b => not(allocs.get(b).live) or allocs.get(b).notUsed)),
    allocs' = allocs, lock' = lock, faults' = faults,
  }

  // The read with no lock of revokedRows finds the grants on and skips the
  // project, while a grant is off and a row that the stop lists can run.
  action sweepSkip: bool = all {
    GRANT_ACTIONS,
    not(sweepSeesOff),
    not(granted),
    sweepRows != Set(),
    env' = env.with("sweepSkippedOff", true),
    allocs' = allocs, lock' = lock, faults' = faults,
  }

  // stopRow of the stop part: Manager.Deallocate of a listed row.
  action sweepStop(a: str): bool = all {
    GRANT_ACTIONS,
    env.sweepReadOff,
    sweepRows.contains(a),
    canStop(a),
    allocs' = setAlloc(a, stopped(a)),
    env' = env, lock' = lock, faults' = faults,
  }

  action step = {
    nondet a = ACTORS.oneOf()
    nondet c = CONNS.oneOf()
    nondet outcome = Set(Started, Lost, NotUsed).oneOf()
    nondet ok = Set(true, false).oneOf()
    any {
      resolve(a), takeLock(a), readConn(a), readGrant(a), insert(a), call(a, outcome), markReady(a, ok),
      stop(a, ok), adminRelease(a),
      // Only c1 changes: the fleet starts on c1, and a move to c2 and back
      // covers the second connection.
      deleteConn(c), ownerPrepare("c1", ok), ownerTest, ownerSave, moveFleet(c, ok), enterConfig,
      deleteFleet, restoreFleet,
      revokeDs, revokeFc, refreshCache, sweepRead, sweepSkip, sweepStop(a),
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

  // A start whose first read (with the cache) ran after a grant removal
  // sends no start call.
  val noStartAfterRevoke = ACTORS.forall(a =>
    not(allocs.get(a).called and allocs.get(a).afterRevoke))

  // A start whose grant reads in the insert ran after a grant removal sends
  // no start call.
  val noStartAfterRevokeBeforeGrantRead = ACTORS.forall(a =>
    not(allocs.get(a).called and allocs.get(a).revokedAtGrantRead))

  // A start whose insert committed after a grant removal sends no start
  // call.
  val noStartAfterRevokeBeforeCommit = ACTORS.forall(a =>
    not(allocs.get(a).called and allocs.get(a).revokedAtCommit))

  // No insert commits after a run of the stop after the grant removal read
  // the grant off under the project lock.
  val noInsertAfterSweepRead = ACTORS.forall(a => not(allocs.get(a).insertAfterSweepRead))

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

  // A stop of a live row that is not marked not used reaches the server of
  // the row on its connection, also after the fleet moved.
  val stopReachesServerOfLiveRow = ACTORS.forall(a => {
    val me = allocs.get(a)
    val t = stopTarget(a)
    (isConn(me.srv) and me.live and not(me.notUsed)) implies
      (t == me.srv and env.conns.get(t).live and env.conns.get(t).lockedVer == me.lockedVer)
  })

  // Each server that can run on a connection has a live row.
  val serverOnConnectionHasLiveRow = ACTORS.forall(a => {
    val me = allocs.get(a)
    (isConn(me.srv) and not(held(a))) implies (me.live and me.conn == me.srv)
  })

  // Each server that can run has a way to end it: a live row whose stop
  // reaches it, or a live row marked not used, which only the operator
  // release ends (a stop is refused for it). So "a stop reaches each server
  // that can run" holds only for the rows that are not marked.
  val eachServerCanBeEnded = ACTORS.forall(a => {
    val me = allocs.get(a)
    val t = stopTarget(a)
    (me.srv != "" and not(held(a))) implies (
      if (me.srv == ELSEWHERE) me.live and me.notUsed
      else me.live and (me.notUsed or
        (t == me.srv and env.conns.get(t).live and env.conns.get(t).lockedVer == me.lockedVer)))
  })

  // A connection with a live row is not deleted.
  val liveRowHasConnection = ACTORS.forall(a =>
    allocs.get(a).live implies env.conns.get(allocs.get(a).conn).live)

  // A connection where a server can run is not deleted.
  val serverHasConnection = ACTORS.forall(a =>
    (isConn(allocs.get(a).srv) and not(held(a))) implies env.conns.get(allocs.get(a).srv).live)

  // The locked fields do not change while a row is live.
  val addressLockedWhileActive = ACTORS.forall(a =>
    allocs.get(a).live implies env.conns.get(allocs.get(a).conn).lockedVer == allocs.get(a).lockedVer)

  // A ready row names the place of its server.
  val readyRowNamesItsServer = ACTORS.forall(a =>
    allocs.get(a).status == ReadyRow implies allocs.get(a).srv == allocs.get(a).conn)

  // The start call sends the credentials that were stored when the insert
  // committed.
  val noStaleCredentialCall = ACTORS.forall(a =>
    not(allocs.get(a).called and allocs.get(a).staleCreds))

  // After a run of the stop after the grant removal found no more work, no
  // server can run on a connection and each live row is marked not used.
  val noServerAfterRevokeSweep = env.sweepDone implies ACTORS.forall(a => {
    val me = allocs.get(a)
    (not(isConn(me.srv)) or held(a) or me.notUsed) and (not(me.live) or me.notUsed)
  })

  // The cleanup job does not skip a project whose dedicated_servers or
  // fleet_connections grant is off while a server of it can run on a
  // connection.
  val noSkipWhileGrantOff = not(env.sweepSkippedOff)

  // A start sends the fleet config only to the connection, and the version
  // of its row, that the config was written for.
  val fleetConfigWrittenForConnection = ACTORS.forall(a =>
    not(allocs.get(a).called and allocs.get(a).cfgOther))

  // Known properties that do not hold (the README says why).

  // At once after the removal of dedicated_servers no server runs. The
  // cleanup job stops the server only in its next run.
  val noServerAfterDedicatedServersRemoval = env.grantDs or ACTORS.forall(a =>
    not(isConn(allocs.get(a).srv) and allocs.get(a).live))

  // The test call of a change of a locked field runs only while no row of
  // the connection is unreleased (the claim of checkLockedFree).
  val noLockedTestWhileRowLive = not(env.lockedTestWhileRowLive)

  // Witnesses. A violation shows that the model reaches the state.
  val neverRunning = ACTORS.forall(a => allocs.get(a).pc != Running)
  val neverNotUsedRow = not(ACTORS.exists(a =>
    allocs.get(a).live and allocs.get(a).notUsed and allocs.get(a).srv == ELSEWHERE))
  val neverNotUsedStop = not(ACTORS.exists(a =>
    allocs.get(a).live and allocs.get(a).notUsed and isConn(allocs.get(a).srv)))
  val neverLostRow = not(ACTORS.exists(a =>
    allocs.get(a).live and allocs.get(a).status == FailedRow and not(allocs.get(a).notUsed) and isConn(allocs.get(a).srv)))
  val neverDeleted = CONNS.forall(c => env.conns.get(c).live)
  val neverMovedWhileRunning = not(ACTORS.exists(a =>
    isConn(allocs.get(a).srv) and allocs.get(a).live and env.fleetConn != allocs.get(a).srv))
  val neverChangedWhileRunning = not(ACTORS.exists(a =>
    isConn(allocs.get(a).srv) and allocs.get(a).live and env.conns.get(allocs.get(a).srv).ver > 1))
  val neverStaleCachePass = not(ACTORS.exists(a => allocs.get(a).afterRevoke))
  val neverRecheckRefused = not(ACTORS.exists(a => allocs.get(a).refusedBy == "conn"))
  val neverSealRefused = not(ACTORS.exists(a => allocs.get(a).refusedBy == "seal"))
  val neverGrantRefused = not(ACTORS.exists(a => allocs.get(a).refusedBy == "grant"))
  val neverLimitRefused = not(ACTORS.exists(a => allocs.get(a).refusedBy == "limit"))
  val neverSwept = not(env.sweepDone)
  // A run with no more work after the removal of dedicated_servers alone.
  val neverSweptWithFcOn = not(env.sweepDone and env.grantFc)
  val neverTwoLiveRows = not(ACTORS.forall(a => allocs.get(a).live))
  val neverAdminReleased = not(ACTORS.exists(a => allocs.get(a).adminReleased))
  val neverCallAfterFleetMoved = not(ACTORS.exists(a =>
    allocs.get(a).called and allocs.get(a).fleetChanged == "moved"))
  val neverCallAfterFleetDeleted = not(ACTORS.exists(a =>
    allocs.get(a).called and allocs.get(a).fleetChanged == "deleted"))
  val neverLockedChangeSaved = CONNS.forall(c => env.conns.get(c).lockedVer == 1 or not(env.conns.get(c).live))
}

// The code at the commit of this model, with the owner steps.
module fleet_connection_current {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = true, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// The code at the commit of this model, with the grant removals and the
// stop after the removal.
module fleet_connection_current_grants {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = false, FLEET_DELETE = false, GRANT_ACTIONS = true).*
}

// The code at the commit of this model with no live limit and the delete
// and restore of the fleet. With the owner steps too, the check took about
// 7 minutes (1.7 million states) and found no violation.
module fleet_connection_current_no_limit {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 0, OWNER_ACTIONS = false, FLEET_DELETE = true, GRANT_ACTIONS = false).*
}

// Each module below turns off one rule of the code and keeps only the
// actions that its counterexample needs.

// The code before the stop refused a start in progress and before a failed
// row came back live: a stop of a pending row leaves a server with no live
// row.
module fleet_connection_before_start_guard {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = false, REVIVE_RELEASED_ROW = false,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = false, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// Only the revive of a released row: the stop of a start in progress is not
// refused. The call can still go to a connection that changed after the
// release, and the stop of the revived row goes to the new address.
module fleet_connection_revive_only {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = false, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = true, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// InsertPending does not read the connection again.
module fleet_connection_no_recheck {
  import fleet_connection(RECHECK_CONNECTION = false, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = true, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// The grant reads of the insert answer from the cache.
module fleet_connection_cached_grant_read {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = false, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = false, FLEET_DELETE = false, GRANT_ACTIONS = true).*
}

// InsertPending takes the project lock only with a live limit, and no limit
// is set.
module fleet_connection_lock_only_with_limit {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = false,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 0, OWNER_ACTIONS = true, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// The live limit counts only pending and ready rows.
module fleet_connection_limit_counts_ready_rows {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = false, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = false, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// The start call sends the connection row of the first read.
module fleet_connection_first_read_row {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = false, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = true, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// A stop goes to the connection of the fleet now.
module fleet_connection_stop_by_fleet {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = false,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = true, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// The host does not check the echo of the connection.
module fleet_connection_no_echo_check {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = false, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = false, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// endNotUsed releases the row.
module fleet_connection_not_used_released {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = false, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = false, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// The delete and the change of a connection take no project lock.
module fleet_connection_owner_no_lock {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = false, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = true, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// The delete and the change count only pending and ready rows.
module fleet_connection_owner_counts_ready_rows {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = false, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = true, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// The sealed config is not bound to its target: a move with no new config,
// or a change of the connection, sends the stored config to the new target.
module fleet_connection_no_seal_binding {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = false,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = true, FLEET_DELETE = false, GRANT_ACTIONS = false).*
}

// The stop after the grant removal reads the grant and the rows without
// the project lock.
module fleet_connection_sweep_no_lock {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = false, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = true, MAX_LIVE = 1, OWNER_ACTIONS = false, FLEET_DELETE = false, GRANT_ACTIONS = true).*
}

// The stop after a grant removal reads only fleet_connections, as before the
// servers on a connection needed both grants.
module fleet_connection_sweep_fc_only {
  import fleet_connection(RECHECK_CONNECTION = true, UNCACHED_SECOND_READ = true, ALWAYS_LOCK = true,
    LIMIT_COUNTS_UNRELEASED = true, START_USES_SECOND_READ = true, STOP_USES_ROW_CONNECTION = true,
    ECHO_CHECK = true, NOT_USED_KEEPS_ROW = true, START_IN_PROGRESS_REFUSED = true, REVIVE_RELEASED_ROW = true,
    OWNER_TAKES_PROJECT_LOCK = true, OWNER_COUNTS_UNRELEASED = true, SWEEP_TAKES_PROJECT_LOCK = true, SEAL_BINDS_TARGET = true,
    SWEEP_READS_BOTH_GRANTS = false, MAX_LIVE = 1, OWNER_ACTIONS = false, FLEET_DELETE = false, GRANT_ACTIONS = true).*
}
