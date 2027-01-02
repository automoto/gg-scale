// -*- mode: Bluespec; -*-

// The end of one allocation row on a project fleet connection: stops from
// the management API or the control panel, stops of the cleanup job, and the
// release by a platform admin, all at the same time.
//
// Sources: internal/fleet/manager.go (Manager.Deallocate, stopServer,
// release), internal/fleet/store.go (Release, runCommitHook),
// internal/fleet/admin.go (DeallocateServer), internal/fleet/
// operator_release.go (OperatorRelease.Release, tryStop, stillUnstoppable,
// Manager.unstoppable, connectionFit), internal/fleet/job_calls.go (noted,
// notePluginEnd, JobPluginCallFailed), internal/jobs/fleet_connections.go
// (stopRow, recordStopFailure), internal/fleet/connection_admin.go
// (UpdateConnection: ResetConnectionStopFailures), internal/db/queries/
// fleet.sql (ReleaseAllocation, MarkAllocationNotUsed,
// GetAllocationForOperatorRelease, GetAllocationStopFailures,
// ReleaseAllocationByOperator), internal/db/queries/fleet_connections.sql
// (RecordAllocationStopFailure, ResetConnectionStopFailures).
//
// One ready row with a reference on a live connection, and its server. The
// actors: two owners (DeallocateServer, with an audit row in the commit
// hook), the cleanup job (stopRow, no hook, counts a failed stop) and a
// platform admin (OperatorRelease.Release). A stop is three steps: the read
// of the row, the plugin call, and the release transaction. The cluster can
// stop answering and answer again; a plugin update can make the stored
// values of the connection unfit for the field list (the plugin client then
// refuses each call on the host), and an owner who saves the connection
// again, with a test that passes, repairs it and sets the failed stops back
// to 0. The release transaction can fail after a plugin call that worked. At
// most MAX_FAULTS faults (a flip of the cluster, a plugin update, an answer
// with no echo, a late refusal, a failed release transaction). Left out: the start and the start in progress (fleet_connection.qnt),
// the label search, a deleted connection (a delete is refused while a row is
// live), the other reasons of a release (the backend not loaded, a plugin
// change of the connection), the call slots and the platform default.
module fleet_release {
  // true: ReleaseAllocation changes the row only while released_at IS NULL.
  const RELEASE_ONLY_LIVE: bool
  // true: the commit hook runs only when the release changed the row.
  const HOOK_ONLY_ON_CHANGE: bool
  // true: the cleanup job counts a failed stop only when a plugin call
  // started (noted runs notePluginEnd only when a call started;
  // JobPluginCallFailed needs a started call). false: also a refusal on
  // the host after the context of the call ended, for example a stop that
  // got its call slot after the part budget of the run ended.
  const COUNT_NEEDS_STARTED_CALL: bool
  // true: the release of a row that a backend can stop first runs one stop
  // of its own, and releases only when it reached the plugin and failed.
  const OPERATOR_TRIES_STOP: bool
  // FLEET_CONNECTION_RELEASE_AFTER_FAILED_STOPS.
  const FAILED_STOPS: int

  pure val OWNERS = Set("u1", "u2")
  pure val ACTORS = Set("u1", "u2", "j", "op")
  pure val MAX_FAULTS = 2

  type Status = ReadyRow | FailedRow | ShutdownRow
  type Pc = Idle | Read | Called | Done
  // The result of the plugin call of a stop.
  //   Stopped: the server ended (or was not found).
  //   PluginFailed: the call reached the plugin and failed or timed out.
  //   NotUsedAnswer: the plugin answered with no echo of the connection.
  //   HostRefused: the plugin client refused the call on the host.
  //   HostRefusedLate: the same, after the context of the call ended.
  type CallResult = NoCall | Stopped | PluginFailed | NotUsedAnswer | HostRefused | HostRefusedLate
  // The operator release: the reason that it found, and whether its own
  // stop failed at the plugin.
  type OpPhase = OpIdle | OpTryStop | OpCommit | OpDone

  type Actor = { pc: Pc, result: CallResult }

  var status: Status
  var live: bool
  var notUsed: bool
  var failures: int
  var server: bool
  var up: bool
  var unfit: bool
  var actors: str -> Actor
  var opPhase: OpPhase
  var opReason: str
  var opStopFailed: bool
  var faults: int
  // History.
  var rowEnds: int
  var audits: int
  var hookedEnds: int
  var failedPluginStops: int
  var opBad: bool
  var opEnded: bool

  pure val IDLE: Actor = { pc: Idle, result: NoCall }

  action init = all {
    status' = ReadyRow, live' = true, notUsed' = false, failures' = 0, server' = true,
    up' = true, unfit' = false,
    actors' = ACTORS.mapBy(_ => IDLE),
    opPhase' = OpIdle, opReason' = "", opStopFailed' = false, faults' = 0,
    rowEnds' = 0, audits' = 0, hookedEnds' = 0, failedPluginStops' = 0, opBad' = false, opEnded' = false,
  }

  // A stop of the operator release runs under a hook; the owners too.
  pure def hooked(k: str): bool = k != "j"

  // Manager.unstoppable: the reason why no backend can stop the row, or "".
  def reason: str = if (notUsed) "not_used" else if (unfit) "fields" else ""

  // Manager.Deallocate, the read: a released row is done (no call, no
  // hook). A row that did not use its connection is ErrRowNotStoppable.
  action stopRead(k: str): bool = all {
    actors.get(k).pc == Idle,
    k != "op" or opPhase == OpTryStop,
    actors' = actors.set(k,
      if (not(live) or notUsed) { pc: Done, result: NoCall } else { pc: Read, result: NoCall }),
    status' = status, live' = live, notUsed' = notUsed, failures' = failures, server' = server, up' = up, unfit' = unfit,
    opPhase' = opPhase, opReason' = opReason, opStopFailed' = opStopFailed, faults' = faults,
    rowEnds' = rowEnds, audits' = audits, hookedEnds' = hookedEnds, failedPluginStops' = failedPluginStops, opBad' = opBad, opEnded' = opEnded,
  }

  // stopServer: the plugin call by the reference. The plugin client refuses
  // a connection that does not fit the field list on the host. A stop
  // answered with no echo marks the row (MarkAllocationNotUsed).
  action stopCall(k: str, r: CallResult): bool = {
    val possible =
      if (unfit) Set(HostRefused, HostRefusedLate)
      else if (up) Set(Stopped, NotUsedAnswer)
      else Set(PluginFailed)
    val fault = r == NotUsedAnswer or r == HostRefusedLate
    // MarkAllocationNotUsed changes no shutdown row that has a reference.
    val mark = r == NotUsedAnswer and status != ShutdownRow
    all {
      actors.get(k).pc == Read,
      possible.contains(r),
      not(fault) or faults < MAX_FAULTS,
      faults' = if (fault) faults + 1 else faults,
      actors' = actors.set(k, { pc: if (r == Stopped) Called else Done, result: r }),
      server' = (server and r != Stopped),
      notUsed' = (notUsed or mark),
      status' = if (mark) FailedRow else status,
      live' = (live or mark),
      failures' = failures, up' = up, unfit' = unfit,
      opPhase' = opPhase, opReason' = opReason, opStopFailed' = opStopFailed,
      rowEnds' = rowEnds, audits' = audits, hookedEnds' = hookedEnds, failedPluginStops' = failedPluginStops, opBad' = opBad, opEnded' = opEnded,
    }
  }

  // release and Store.Release: the row is released only while released_at
  // IS NULL; the commit hook (the audit row of an owner or of the operator
  // release) and the Shutdown event run only when the row changed. The
  // model counts the audit rows; the event follows the same condition.
  action stopRelease(k: str): bool = {
    val change = not(RELEASE_ONLY_LIVE) or live
    val hook = hooked(k) and (change or not(HOOK_ONLY_ON_CHANGE))
    all {
      actors.get(k).pc == Called,
      actors' = actors.set(k, { pc: Done, result: Stopped }),
      status' = if (change) ShutdownRow else status,
      live' = if (change) false else live,
      rowEnds' = if (change) rowEnds + 1 else rowEnds,
      audits' = if (hook) audits + 1 else audits,
      hookedEnds' = if (change and hooked(k)) hookedEnds + 1 else hookedEnds,
      opEnded' = (opEnded or (k == "op" and hook)),
      notUsed' = notUsed, failures' = failures, server' = server, up' = up, unfit' = unfit,
      opPhase' = opPhase, opReason' = opReason, opStopFailed' = opStopFailed, faults' = faults,
      failedPluginStops' = failedPluginStops, opBad' = opBad,
    }
  }

  // The release transaction fails after a plugin call that worked (a
  // database timeout): the row stays live, and the stop returns an error.
  // The plugin call worked, so JobPluginCallFailed is false: no failed stop
  // counts, and the operator release ends with the error.
  action stopReleaseFails(k: str): bool = all {
    actors.get(k).pc == Called,
    faults < MAX_FAULTS,
    faults' = faults + 1,
    actors' = actors.set(k, { pc: Done, result: Stopped }),
    status' = status, live' = live, notUsed' = notUsed, failures' = failures, server' = server, up' = up, unfit' = unfit,
    opPhase' = opPhase, opReason' = opReason, opStopFailed' = opStopFailed,
    rowEnds' = rowEnds, audits' = audits, hookedEnds' = hookedEnds, failedPluginStops' = failedPluginStops, opBad' = opBad, opEnded' = opEnded,
  }

  // JobPluginCallFailed after a stop that returned an error.
  pure def failedAtPlugin(r: CallResult, needsStart: bool): bool =
    r == PluginFailed or (not(needsStart) and r == HostRefusedLate)

  // stopRow of the cleanup job after a failed stop: recordStopFailure when
  // JobPluginCallFailed (RecordAllocationStopFailure, only a live row). The
  // job can run again.
  action jobCount: bool = {
    val r = actors.get("j").result
    val counted = failedAtPlugin(r, COUNT_NEEDS_STARTED_CALL) and live
    all {
      actors.get("j").pc == Done,
      failures <= FAILED_STOPS,
      actors' = actors.set("j", IDLE),
      failures' = if (counted) failures + 1 else failures,
      failedPluginStops' = if (live and r == PluginFailed) failedPluginStops + 1 else failedPluginStops,
      status' = status, live' = live, notUsed' = notUsed, server' = server, up' = up, unfit' = unfit,
      opPhase' = opPhase, opReason' = opReason, opStopFailed' = opStopFailed, faults' = faults,
      rowEnds' = rowEnds, audits' = audits, hookedEnds' = hookedEnds, opBad' = opBad, opEnded' = opEnded,
    }
  }

  // OperatorRelease.Release, the read of the row and of its reason. A row
  // with no reason goes to tryStop: fewer than FAILED_STOPS failed stops is
  // ErrHostCanStop.
  action opStart: bool = all {
    opPhase == OpIdle,
    opReason' = reason,
    opPhase' =
      if (reason != "") OpCommit
      else if (not(OPERATOR_TRIES_STOP)) (if (failures >= FAILED_STOPS) OpCommit else OpDone)
      else if (failures >= FAILED_STOPS) OpTryStop
      else OpDone,
    status' = status, live' = live, notUsed' = notUsed, failures' = failures, server' = server, up' = up, unfit' = unfit,
    actors' = actors, opStopFailed' = opStopFailed, faults' = faults,
    rowEnds' = rowEnds, audits' = audits, hookedEnds' = hookedEnds, failedPluginStops' = failedPluginStops, opBad' = opBad, opEnded' = opEnded,
  }

  // tryStop, after its stop: a stop that ended the row is a normal stop
  // (ReasonStoppedNormally); a stop that found the row ended is
  // ErrNotFound; a stop that reached the plugin and failed gives
  // ReasonStopsFailing; any other error ends the release. tryStop checks
  // the request context first (ctx.Err() != nil is an error), and a late
  // refusal on the host comes only after that context ended (WithJobCall
  // with no time limit of its own), so it never counts here.
  action opAfterStop: bool = {
    val r = actors.get("op").result
    val failed = failedAtPlugin(r, true)
    all {
      opPhase == OpTryStop,
      actors.get("op").pc == Done,
      opPhase' = if (failed) OpCommit else OpDone,
      opReason' = if (failed) "stops" else opReason,
      // History: the stop of the release reached the plugin and failed.
      opStopFailed' = r == PluginFailed,
      status' = status, live' = live, notUsed' = notUsed, failures' = failures, server' = server, up' = up, unfit' = unfit,
      actors' = actors, faults' = faults,
      rowEnds' = rowEnds, audits' = audits, hookedEnds' = hookedEnds, failedPluginStops' = failedPluginStops, opBad' = opBad, opEnded' = opEnded,
    }
  }

  // The transaction of the operator release under the project lock: a
  // released row is ErrNotFound; the reason is read again
  // (stillUnstoppable): for failing stops the count must still be reached
  // (ErrHostCanStop), each other reason must be the same
  // (ErrAllocationChanged); then ReleaseAllocationByOperator (only while
  // released_at IS NULL) and the audit row.
  action opCommit: bool = {
    val still = if (opReason == "stops") failures >= FAILED_STOPS else reason == opReason
    val change = live and still
    // The release ends a row that a backend can stop while its own stop
    // did not reach the plugin and fail.
    val bad = change and reason == "" and not(opStopFailed)
    all {
      opPhase == OpCommit,
      opPhase' = OpDone,
      status' = if (change) ShutdownRow else status,
      live' = if (change) false else live,
      rowEnds' = if (change) rowEnds + 1 else rowEnds,
      audits' = if (change) audits + 1 else audits,
      hookedEnds' = if (change) hookedEnds + 1 else hookedEnds,
      opBad' = (opBad or bad),
      notUsed' = notUsed, failures' = failures, server' = server, up' = up, unfit' = unfit,
      actors' = actors, opReason' = opReason, opStopFailed' = opStopFailed, faults' = faults,
      failedPluginStops' = failedPluginStops, opEnded' = opEnded,
    }
  }

  // The cluster stops answering or answers again.
  action flip: bool = all {
    faults < MAX_FAULTS,
    up' = not(up),
    faults' = faults + 1,
    status' = status, live' = live, notUsed' = notUsed, failures' = failures, server' = server, unfit' = unfit,
    actors' = actors, opPhase' = opPhase, opReason' = opReason, opStopFailed' = opStopFailed,
    rowEnds' = rowEnds, audits' = audits, hookedEnds' = hookedEnds, failedPluginStops' = failedPluginStops, opBad' = opBad, opEnded' = opEnded,
  }

  // A plugin update: the stored values no longer fit the field list.
  action breakFields: bool = all {
    faults < MAX_FAULTS,
    not(unfit),
    unfit' = true,
    faults' = faults + 1,
    status' = status, live' = live, notUsed' = notUsed, failures' = failures, server' = server, up' = up,
    actors' = actors, opPhase' = opPhase, opReason' = opReason, opStopFailed' = opStopFailed,
    rowEnds' = rowEnds, audits' = audits, hookedEnds' = hookedEnds, failedPluginStops' = failedPluginStops, opBad' = opBad, opEnded' = opEnded,
  }

  // UpdateConnection with a test that passes (the cluster answers): the
  // values fit again, and ResetConnectionStopFailures under the project
  // lock.
  action ownerSave: bool = all {
    up,
    unfit or failures > 0,
    unfit' = false,
    failures' = 0,
    failedPluginStops' = 0,
    status' = status, live' = live, notUsed' = notUsed, server' = server, up' = up,
    actors' = actors, opPhase' = opPhase, opReason' = opReason, opStopFailed' = opStopFailed, faults' = faults,
    rowEnds' = rowEnds, audits' = audits, hookedEnds' = hookedEnds, opBad' = opBad, opEnded' = opEnded,
  }

  action step = {
    nondet k = ACTORS.oneOf()
    nondet r = Set(Stopped, PluginFailed, NotUsedAnswer, HostRefused, HostRefusedLate).oneOf()
    any {
      stopRead(k), stopCall(k, r), stopRelease(k), stopReleaseFails(k), jobCount,
      opStart, opAfterStop, opCommit,
      flip, breakFields, ownerSave,
    }
  }

  // Properties.

  // The row is released at most once.
  val oneRelease = rowEnds <= 1

  // Each release by an owner or by the operator release writes one audit
  // row, and a release that changed no row writes none.
  val oneAuditPerRelease = audits == hookedEnds and audits <= 1

  // The count of failed stops grows only for a stop whose plugin call
  // started and failed.
  val failuresOnlyFromPluginCalls = failures <= failedPluginStops

  // No row is released while a backend of this server can stop it, unless
  // the stop of that release reached the plugin and failed.
  val noReleaseWhileStoppable = not(opBad)

  // Witnesses. opCommit is the only step that leaves the row ended with the
  // server still there and the cluster not answering.
  val neverOperatorReleaseOfFailingStops = not(opReason == "stops" and opPhase == OpDone and not(live) and server)
  val neverOperatorReleaseOfNotUsed = not(opReason == "not_used" and opPhase == OpDone and not(live))
  val neverStoppedNormallyByOperator = not(opEnded)
  // Two owners both stop the server, and the row is released once.
  val neverTwoStopsOfOneRow = not(actors.get("u1").result == Stopped and actors.get("u2").result == Stopped
    and actors.get("u1").pc == Done and actors.get("u2").pc == Done)
  val neverCounted = failures == 0
}

// The code at the commit of this model.
module fleet_release_current {
  import fleet_release(RELEASE_ONLY_LIVE = true, HOOK_ONLY_ON_CHANGE = true, COUNT_NEEDS_STARTED_CALL = true,
    OPERATOR_TRIES_STOP = true, FAILED_STOPS = 2).*
}

// Mutant: the cleanup job counts a failed stop also when no plugin call
// started (a refusal on the host after the context of the call ended).
module fleet_release_count_without_started_call {
  import fleet_release(RELEASE_ONLY_LIVE = true, HOOK_ONLY_ON_CHANGE = true, COUNT_NEEDS_STARTED_CALL = false,
    OPERATOR_TRIES_STOP = true, FAILED_STOPS = 2).*
}

// Mutant: the commit hook runs also when the release changed no row.
module fleet_release_hook_on_zero_rows {
  import fleet_release(RELEASE_ONLY_LIVE = true, HOOK_ONLY_ON_CHANGE = false, COUNT_NEEDS_STARTED_CALL = true,
    OPERATOR_TRIES_STOP = true, FAILED_STOPS = 2).*
}

// Mutant: ReleaseAllocation changes a released row again.
module fleet_release_release_any_row {
  import fleet_release(RELEASE_ONLY_LIVE = false, HOOK_ONLY_ON_CHANGE = true, COUNT_NEEDS_STARTED_CALL = true,
    OPERATOR_TRIES_STOP = true, FAILED_STOPS = 2).*
}

// Mutant: the operator release of failing stops runs no stop of its own.
module fleet_release_no_try_stop {
  import fleet_release(RELEASE_ONLY_LIVE = true, HOOK_ONLY_ON_CHANGE = true, COUNT_NEEDS_STARTED_CALL = true,
    OPERATOR_TRIES_STOP = false, FAILED_STOPS = 2).*
}
