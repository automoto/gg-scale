// -*- mode: Bluespec; -*-

// A model of a design, not of code. The design: a Game Project has fleet
// backend connections of its own. An allocation starts a server through the
// connection of its fleet, and the owner can change, move and delete
// connections. Source of each new step: the section "Fleet backend
// configuration for each project" of current-milestones.md ("Decisions").
// Source of each step that exists today: internal/fleet/manager.go
// (Manager.Allocate, Manager.Deallocate), internal/fleet/store.go
// (InsertPending), internal/db/queries/fleet.sql
// (LockProjectForAllocationCap, MarkAllocationFailed).
//
// Where the design says nothing, the model uses the weakest implementation:
// the owner actions are one statement each with no lock, and Allocate reads
// the connection one time, before the insert. Each stronger choice is a flag.
//
// One project, one fleet, two connections of the project and two allocation
// requests. A row is active while released_at IS NULL, as in the limit and
// the cleanup job of today.
//
// Not in the model: the platform default connection, the replace of a
// credential (permitted at any time by the design), the retries of Allocate,
// a second project (a connection never changes its project, so the check of
// the project is one comparison and not a race).
module fleet_connection {
  // true: the transaction that inserts the pending row reads the connection
  // and the grant again, after it has the project lock.
  const PENDING_RECHECKS: bool
  // true: the delete and the change of address of a connection take the
  // project lock of LockProjectForAllocationCap.
  const OWNER_TAKES_PROJECT_LOCK: bool
  // true: a stop goes to the connection that the allocation row records.
  // false: a stop goes to the connection of the fleet at that time, as
  // Manager.Deallocate does today with the one backend of the process.
  const STOP_USES_ROW_CONNECTION: bool
  // true: Allocate refuses a connection of the project when the tenant does
  // not have the feature grant.
  const RESOLVE_CHECKS_GRANT: bool
  // true: the stop that follows the removal of the grant reads "no active
  // row" with the project lock.
  const SWEEP_TAKES_PROJECT_LOCK: bool

  pure val ACTORS = Set("x", "y")
  pure val CONNS = Set("c1", "c2")
  pure val MAX_ADDR = 2
  pure val MAX_FAULTS = 1

  type Pc = Idle | Resolved | LockHeld | Checked | Pending | Running | Done
  type Conn = { live: bool, addr: int }
  type Alloc = {
    pc: Pc,
    // What Allocate read at its start, and what the row records.
    conn: str,
    addr: int,
    // The row exists and released_at IS NULL.
    rowActive: bool,
    // A server runs, at the address that Allocate read.
    server: bool,
    // History: Allocate started after the grant was removed.
    afterRevoke: bool,
    // History: the start call went to a connection that was deleted, or that
    // had another address, at the time of the call.
    calledGone: bool,
  }

  pure val IDLE: Alloc = { pc: Idle, conn: "", addr: 0, rowActive: false, server: false, afterRevoke: false, calledGone: false }

  var conns: str -> Conn
  // The connection of the fleet.
  var fleetConn: str
  // The tenant has the feature grant.
  var grant: bool
  // The holder of the project lock. "": free.
  var lock: str
  var allocs: str -> Alloc
  var faults: int
  // The stop of the servers after the grant was removed has ended.
  var sweepDone: bool

  action init = all {
    conns' = CONNS.mapBy(_ => { live: true, addr: 1 }),
    fleetConn' = "c1",
    grant' = true,
    lock' = "",
    allocs' = ACTORS.mapBy(_ => IDLE),
    faults' = 0,
    sweepDone' = false,
  }

  def activeOn(c: str): bool = ACTORS.exists(a => allocs.get(a).rowActive and allocs.get(a).conn == c)

  // Manager.Allocate, first part: read the fleet and its connection.
  action resolve(a: str): bool = all {
    allocs.get(a).pc == Idle,
    not(RESOLVE_CHECKS_GRANT) or grant,
    conns.get(fleetConn).live,
    allocs' = allocs.set(a, IDLE.with("pc", Resolved).with("conn", fleetConn)
      .with("addr", conns.get(fleetConn).addr).with("afterRevoke", not(grant))),
    conns' = conns, fleetConn' = fleetConn, grant' = grant, lock' = lock, faults' = faults, sweepDone' = sweepDone,
  }

  // InsertPending, statement 1: LockProjectForAllocationCap.
  action takeLock(a: str): bool = all {
    allocs.get(a).pc == Resolved,
    lock == "",
    lock' = a,
    allocs' = allocs.set(a, allocs.get(a).with("pc", LockHeld)),
    conns' = conns, fleetConn' = fleetConn, grant' = grant, faults' = faults, sweepDone' = sweepDone,
  }

  // InsertPending, statement 2: the count for the limit and, with
  // PENDING_RECHECKS, a second read of the connection and the grant.
  action check(a: str): bool = {
    val me = allocs.get(a)
    val c = conns.get(me.conn)
    val ok = not(PENDING_RECHECKS) or (c.live and c.addr == me.addr and grant)
    all {
      me.pc == LockHeld,
      allocs' = allocs.set(a, me.with("pc", if (ok) Checked else Done)),
      lock' = if (ok) lock else "",
      conns' = conns, fleetConn' = fleetConn, grant' = grant, faults' = faults, sweepDone' = sweepDone,
    }
  }

  // InsertPending, statement 3 and the commit: the row with its connection.
  action insert(a: str): bool = all {
    allocs.get(a).pc == Checked,
    allocs' = allocs.set(a, allocs.get(a).with("pc", Pending).with("rowActive", true)),
    lock' = "",
    conns' = conns, fleetConn' = fleetConn, grant' = grant, faults' = faults, sweepDone' = sweepDone,
  }

  // The start call to the plugin, with the settings that Allocate read at its
  // start. started is false when the call fails and leaves no server:
  // markFailed then ends the row.
  action call(a: str, started: bool): bool = {
    val me = allocs.get(a)
    val c = conns.get(me.conn)
    all {
      me.pc == Pending,
      started or faults < MAX_FAULTS,
      faults' = if (started) faults else faults + 1,
      allocs' = allocs.set(a, me.with("pc", if (started) Running else Done).with("server", started)
        .with("rowActive", started).with("calledGone", not(c.live and c.addr == me.addr))),
      conns' = conns, fleetConn' = fleetConn, grant' = grant, lock' = lock, sweepDone' = sweepDone,
    }
  }

  // The connection that a stop call uses for the server of a.
  def stopTarget(a: str): str = if (STOP_USES_ROW_CONNECTION) allocs.get(a).conn else fleetConn

  // A stop call reaches the server: the connection exists, it is the
  // connection that started the server, and it has the same address.
  def reachable(a: str): bool = {
    val me = allocs.get(a)
    val t = stopTarget(a)
    conns.get(t).live and t == me.conn and conns.get(t).addr == me.addr
  }

  // Manager.Deallocate or the cleanup job: stop the server, then end the row.
  action stop(a: str): bool = all {
    allocs.get(a).pc == Running,
    reachable(a),
    allocs' = allocs.set(a, allocs.get(a).with("pc", Done).with("server", false).with("rowActive", false)),
    conns' = conns, fleetConn' = fleetConn, grant' = grant, lock' = lock, faults' = faults, sweepDone' = sweepDone,
  }

  // The owner deletes a connection: one statement that refuses a connection
  // with an active row.
  action deleteConn(c: str): bool = all {
    conns.get(c).live,
    not(activeOn(c)),
    not(OWNER_TAKES_PROJECT_LOCK) or lock == "",
    conns' = conns.set(c, conns.get(c).with("live", false)),
    fleetConn' = fleetConn, grant' = grant, lock' = lock, allocs' = allocs, faults' = faults, sweepDone' = sweepDone,
  }

  // The owner changes the address of a connection: one statement that
  // refuses a connection with an active row.
  action changeAddr(c: str): bool = all {
    conns.get(c).live,
    conns.get(c).addr < MAX_ADDR,
    not(activeOn(c)),
    not(OWNER_TAKES_PROJECT_LOCK) or lock == "",
    conns' = conns.set(c, conns.get(c).with("addr", conns.get(c).addr + 1)),
    fleetConn' = fleetConn, grant' = grant, lock' = lock, allocs' = allocs, faults' = faults, sweepDone' = sweepDone,
  }

  // The owner moves the fleet to another connection.
  action moveFleet(c: str): bool = all {
    c != fleetConn,
    conns.get(c).live,
    fleetConn' = c,
    conns' = conns, grant' = grant, lock' = lock, allocs' = allocs, faults' = faults, sweepDone' = sweepDone,
  }

  // The platform admin removes the feature grant of the tenant.
  action revokeGrant = all {
    grant,
    grant' = false,
    conns' = conns, fleetConn' = fleetConn, lock' = lock, allocs' = allocs, faults' = faults, sweepDone' = sweepDone,
  }

  // After the grant is removed, the server stops each game server on a
  // connection of the project (owner decision of 2026-12-30).
  action sweepStop(a: str): bool = all {
    not(grant),
    not(sweepDone),
    allocs.get(a).pc == Running,
    reachable(a),
    allocs' = allocs.set(a, allocs.get(a).with("pc", Done).with("server", false).with("rowActive", false)),
    conns' = conns, fleetConn' = fleetConn, grant' = grant, lock' = lock, faults' = faults, sweepDone' = sweepDone,
  }

  // The stop ends when it reads no active row.
  action sweepEnd = all {
    not(grant),
    not(sweepDone),
    ACTORS.forall(a => not(allocs.get(a).rowActive)),
    not(SWEEP_TAKES_PROJECT_LOCK) or lock == "",
    sweepDone' = true,
    conns' = conns, fleetConn' = fleetConn, grant' = grant, lock' = lock, allocs' = allocs, faults' = faults,
  }

  action step = {
    nondet a = ACTORS.oneOf()
    nondet c = CONNS.oneOf()
    nondet started = Set(true, false).oneOf()
    any {
      resolve(a), takeLock(a), check(a), insert(a), call(a, started), stop(a),
      deleteConn(c), changeAddr(c), moveFleet(c), revokeGrant,
      sweepStop(a), sweepEnd,
    }
  }

  // Properties.

  // A stop call can reach each server that runs.
  val serverIsReachable = ACTORS.forall(a => allocs.get(a).server implies reachable(a))

  // "A connection with active allocations cannot be deleted."
  val activeRowHasConnection = ACTORS.forall(a =>
    allocs.get(a).rowActive implies conns.get(allocs.get(a).conn).live)

  // "Address and namespace fields are locked" while a row is active.
  val addressLockedWhileActive = ACTORS.forall(a =>
    allocs.get(a).rowActive implies conns.get(allocs.get(a).conn).addr == allocs.get(a).addr)

  // No start call goes to a connection that the owner deleted or changed.
  val noCallOnGoneConnection = ACTORS.forall(a => not(allocs.get(a).calledGone))

  // An allocation that starts after the grant is removed gets no row and no
  // server on a connection of the project.
  val noAllocationAfterRevoke = ACTORS.forall(a =>
    allocs.get(a).afterRevoke implies not(allocs.get(a).rowActive or allocs.get(a).server))

  // After the stop that follows the removal of the grant has ended, no
  // server runs and no row is active on a connection of the project.
  val noServerAfterRevokeSweep = sweepDone implies
    ACTORS.forall(a => not(allocs.get(a).server or allocs.get(a).rowActive))

  // Not properties. A violation shows that the model can reach the state.
  val neverSwept = not(sweepDone)
  val neverTwoServers = not(ACTORS.forall(a => allocs.get(a).server))
  val neverDeleted = CONNS.forall(c => conns.get(c).live)
  val neverStopped = ACTORS.forall(a => allocs.get(a).pc != Done or allocs.get(a).conn == "")
}

// The design as written.
module fleet_connection_design {
  import fleet_connection(PENDING_RECHECKS = false, OWNER_TAKES_PROJECT_LOCK = false,
    STOP_USES_ROW_CONNECTION = true, RESOLVE_CHECKS_GRANT = false, SWEEP_TAKES_PROJECT_LOCK = false).*
}

// The design, with a stop that goes to the connection of the fleet, as
// Manager.Deallocate does today.
module fleet_connection_stop_by_fleet {
  import fleet_connection(PENDING_RECHECKS = true, OWNER_TAKES_PROJECT_LOCK = true,
    STOP_USES_ROW_CONNECTION = false, RESOLVE_CHECKS_GRANT = true, SWEEP_TAKES_PROJECT_LOCK = true).*
}

// Only the second read in the insert transaction.
module fleet_connection_recheck_only {
  import fleet_connection(PENDING_RECHECKS = true, OWNER_TAKES_PROJECT_LOCK = false,
    STOP_USES_ROW_CONNECTION = true, RESOLVE_CHECKS_GRANT = true, SWEEP_TAKES_PROJECT_LOCK = true).*
}

// Only the project lock in the owner actions.
module fleet_connection_lock_only {
  import fleet_connection(PENDING_RECHECKS = false, OWNER_TAKES_PROJECT_LOCK = true,
    STOP_USES_ROW_CONNECTION = true, RESOLVE_CHECKS_GRANT = true, SWEEP_TAKES_PROJECT_LOCK = true).*
}

// The proposed rules, but the stop that follows the removal of the grant
// reads "no active row" without the project lock.
module fleet_connection_sweep_no_lock {
  import fleet_connection(PENDING_RECHECKS = true, OWNER_TAKES_PROJECT_LOCK = true,
    STOP_USES_ROW_CONNECTION = true, RESOLVE_CHECKS_GRANT = true, SWEEP_TAKES_PROJECT_LOCK = false).*
}

// The proposed rules.
module fleet_connection_fixed {
  import fleet_connection(PENDING_RECHECKS = true, OWNER_TAKES_PROJECT_LOCK = true,
    STOP_USES_ROW_CONNECTION = true, RESOLVE_CHECKS_GRANT = true, SWEEP_TAKES_PROJECT_LOCK = true).*
}
