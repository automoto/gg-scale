// -*- mode: Bluespec; -*-

// The order of the connection work of the fleet cleanup job: which
// connection gets a worker in a part of a run, when some clusters do not
// answer.
//
// Sources: internal/jobs/fleet_lanes.go (runLanes, pickTenant, othersWait,
// runLane, orderLanes, compareTurns, dbTurns), internal/jobs/
// fleet_connections.go (sweepConnections, partEnds, endsLane, the lanes of
// stopRevokedConnections and reconcileConnections), internal/jobs/tenants.go
// (shuffledTenantIDs), internal/db/queries/fleet_connections.sql
// (ListConnectionTurns, MarkConnectionJobAttempt, RecordConnectionJobResult).
//
// One part (stop, reconcile or probe) in RUNS runs: each part has its own
// third of the budget and its own turns, so the parts do not change the
// order of each other. A lane is the work of one connection. A run of the
// part is one step of the model: the tenant order of the run is chosen
// (shuffledTenantIDs), and the schedule in the run follows from it with no
// other choice. Time is in ticks: a part has PART_TICKS ticks, the work of a
// lane of a cluster that answers takes one tick, and a lane of a cluster that
// does not answer holds its worker HANG_TICKS ticks (its call timeout, or
// until the end of the part) and then fails. All runs are in the failure
// memory. Left out: the call budget of the part (StopsPerRun, each lane's
// share), which only lowers the number of lanes in a run; the rows in a lane
// and their order; the database writes of the turns, taken to work.
module fleet_lanes {
  // The lanes, the tenant of each lane, and the lanes whose cluster does not
  // answer.
  const LANES: Set[str]
  const TENANT_OF: str -> str
  const HANGING: Set[str]
  // FLEET_CONNECTION_JOB_CONCURRENCY.
  const WORKERS: int
  const PART_TICKS: int
  const HANG_TICKS: int
  const RUNS: int
  // true: the turns are kept (dbTurns). false: the order of the lanes only
  // (a mutant).
  const KEEP_TURNS: bool
  // true: a tenant runs at most WORKERS / 2 lanes while another tenant
  // waits.
  const TENANT_CAP: bool

  // The lane of a cluster that answers, whose tenant the property follows.
  pure val HEALTHY = "g"

  type Turn = { failed: bool, failedAt: int, attemptedAt: int }

  var turns: str -> Turn
  var runsDone: int
  var clock: int
  // The first run in which each lane got a worker. 0: none yet.
  var firstRun: str -> int
  // History: a run broke the cap of a tenant.
  var capBroken: bool

  def tenants: Set[str] = LANES.map(l => TENANT_OF.get(l))

  pure def toSet(l: List[str]): Set[str] = l.foldl(Set(), (s, x) => s.union(Set(x)))

  // Each order of the tenants (shuffledTenantIDs).
  def orders: Set[List[str]] = range(0, tenants.size()).foldl(Set(List()), (acc, _) =>
    acc.map(l => tenants.exclude(toSet(l)).map(t => l.append(t))).flatten())

  action init = all {
    turns' = LANES.mapBy(_ => { failed: false, failedAt: 0, attemptedAt: 0 }),
    runsDone' = 0,
    clock' = 1,
    firstRun' = LANES.mapBy(_ => 0),
    capBroken' = false,
  }

  // compareTurns: a lane with no failure before one with a failure; with no
  // failure, the one tried less recently (or never) first; with failures,
  // the older failure first. As a number: smaller comes first.
  def key(l: str): int = {
    val t = turns.get(l)
    if (not(KEEP_TURNS)) 0
    else if (t.failed) 1000 + t.failedAt
    else t.attemptedAt
  }

  // The lanes of the run in the order that the tenants give: the lanes of
  // each tenant together, in name order.
  def laneOrder(order: List[str]): List[str] = order.foldl(List(), (acc, t) =>
    LANES.filter(l => TENANT_OF.get(l) == t).fold(acc, (a, l) => a.append(l)))

  pure def indexOf(l: List[str], x: str): int =
    range(0, l.length()).foldl(-1, (found, i) => if (found < 0 and l[i] == x) i else found)

  // orderLanes: the lanes of a tenant sorted by key, ties in list order.
  def sortLanes(ls: List[str], pos: List[str]): List[str] =
    range(0, ls.length()).foldl(List(), (acc, _) => {
      val left = toSet(ls).exclude(toSet(acc))
      val best = left.fold("", (b, l) =>
        if (b == "") l
        else if (key(l) < key(b) or (key(l) == key(b) and indexOf(pos, l) < indexOf(pos, b))) l
        else b)
      acc.append(best)
    })

  // orderLanes: the tenants by the key of their first lane, ties in the
  // order of the run.
  def sortTenants(order: List[str], queues: str -> List[str]): List[str] =
    range(0, order.length()).foldl(List(), (acc, _) => {
      val left = toSet(order).exclude(toSet(acc))
      val best = left.fold("", (b, t) =>
        if (b == "") t
        else {
          val kt = key(queues.get(t)[0])
          val kb = key(queues.get(b)[0])
          if (kt < kb or (kt == kb and indexOf(order, t) < indexOf(order, b))) t else b
        })
      acc.append(best)
    })

  type Sim = {
    queues: str -> List[str], next: int, running: str -> int,
    turns: str -> Turn, clock: int, started: Set[str],
    // A lane started while its tenant ran WORKERS / 2 lanes and another
    // tenant waited.
    capBroken: bool,
  }

  pure def perTenant(w: int): int = if (w / 2 < 1) 1 else w / 2

  def inFlight(s: Sim, t: str): int = s.running.keys().filter(l => TENANT_OF.get(l) == t).size()

  def othersWait(s: Sim, ts: List[str], t: str): bool =
    toSet(ts).exists(u => u != t and s.queues.get(u).length() > 0)

  // pickTenant and the start of its next lane, when a worker is free. The
  // first call of the lane records the attempt.
  def fillOne(s: Sim, ts: List[str]): Sim = {
    val n = ts.length()
    val pick = range(0, n).foldl(-1, (found, i) => {
      val idx = (s.next + i) % n
      val t = ts[idx]
      if (found >= 0) found
      else if (s.queues.get(t).length() == 0) found
      else if (TENANT_CAP and inFlight(s, t) >= perTenant(WORKERS) and othersWait(s, ts, t)) found
      else idx
    })
    if (pick < 0 or s.running.keys().size() >= WORKERS) s
    else {
      val t = ts[pick]
      val l = s.queues.get(t)[0]
      val hold = if (HANGING.contains(l)) HANG_TICKS else 1
      val over = inFlight(s, t) >= perTenant(WORKERS) and othersWait(s, ts, t)
      s.with("queues", s.queues.set(t, s.queues.get(t).slice(1, s.queues.get(t).length())))
       .with("capBroken", s.capBroken or over)
       .with("next", pick + 1)
       .with("running", s.running.put(l, hold))
       .with("turns", s.turns.set(l, s.turns.get(l).with("attemptedAt", s.clock)))
       .with("started", s.started.union(Set(l)))
    }
  }

  // One tick: the free workers start lanes, then each running lane works
  // one tick. A lane that ends records its result: a cluster that answers
  // clears the failure, one that does not answer sets it.
  def tick(s: Sim, ts: List[str]): Sim = {
    val filled = range(0, WORKERS).foldl(s, (acc, _) => fillOne(acc, ts))
    val ending = filled.running.keys().filter(l => filled.running.get(l) <= 1)
    val left = filled.running.keys().exclude(ending)
    filled.with("running", left.mapBy(l => filled.running.get(l) - 1))
      .with("turns", ending.fold(filled.turns, (tu, l) =>
        tu.set(l, tu.get(l).with("failed", HANGING.contains(l)).with("failedAt",
          if (HANGING.contains(l)) filled.clock else tu.get(l).failedAt))))
      .with("clock", filled.clock + 1)
  }

  // A run of the part: the lanes that still run when the part ends are cut,
  // and a cut call counts as a failure.
  def simulate(order: List[str]): Sim = {
    val pos = laneOrder(order)
    val queues = tenants.mapBy(t => sortLanes(pos.select(l => TENANT_OF.get(l) == t), pos))
    val ts = sortTenants(order, queues)
    val s0 = { queues: queues, next: 0, running: Map(), turns: turns, clock: clock, started: Set(), capBroken: false }
    val s = range(0, PART_TICKS).foldl(s0, (acc, _) => tick(acc, ts))
    s.with("turns", s.running.keys().fold(s.turns, (tu, l) =>
      tu.set(l, tu.get(l).with("failed", true).with("failedAt", s.clock))))
  }

  action step = {
    nondet order = orders.oneOf()
    val s = simulate(order)
    all {
      runsDone < RUNS,
      turns' = s.turns,
      runsDone' = runsDone + 1,
      clock' = s.clock + 1,
      firstRun' = LANES.mapBy(l => if (firstRun.get(l) == 0 and s.started.contains(l)) runsDone + 1 else firstRun.get(l)),
      capBroken' = (capBroken or s.capBroken),
    }
  }

  // Properties.

  // A tenant whose cluster answers gets a worker in the first run or in the
  // next one, also behind tenants whose clusters do not answer. It holds
  // only while the lanes of those tenants that were not tried in the first
  // run are fewer than the lanes that the second run can start.
  val healthyServedByNextRun = runsDone < 2 or firstRun.get(HEALTHY) != 0

  // While another tenant has a lane that waits, no tenant starts a lane
  // beyond WORKERS / 2 that run.
  val tenantCapHolds = not(capBroken)

  // Each lane gets a worker within the first RUNS runs.
  val everyLaneServed = runsDone < RUNS or LANES.forall(l => firstRun.get(l) != 0)

  // Witnesses.
  val neverHealthyWaits = not(runsDone >= 1 and firstRun.get(HEALTHY) == 0)
  val neverTwoRuns = runsDone < 2
}

// Two workers and a part in which a lane of a cluster that does not answer
// holds its worker to the end: a run starts two such lanes. Three lanes of
// clusters that do not answer (tenant A has two of them) before a tenant
// whose cluster answers: within the bound of healthyServedByNextRun.
module fleet_lanes_current {
  import fleet_lanes(LANES = Set("g", "a1", "a2", "b"),
    TENANT_OF = Map("g" -> "G", "a1" -> "A", "a2" -> "A", "b" -> "B"),
    HANGING = Set("a1", "a2", "b"), WORKERS = 2, PART_TICKS = 2, HANG_TICKS = 2, RUNS = 3,
    KEEP_TURNS = true, TENANT_CAP = true).*
}

// Four such lanes: two are not tried in the first run, and in the second run
// they tie with the healthy lane, so the order of the tenants decides.
module fleet_lanes_current_many {
  import fleet_lanes(LANES = Set("g", "a1", "a2", "b", "c"),
    TENANT_OF = Map("g" -> "G", "a1" -> "A", "a2" -> "A", "b" -> "B", "c" -> "C"),
    HANGING = Set("a1", "a2", "b", "c"), WORKERS = 2, PART_TICKS = 2, HANG_TICKS = 2, RUNS = 3,
    KEEP_TURNS = true, TENANT_CAP = true).*
}

// Mutant: no turns are kept.
module fleet_lanes_no_turns {
  import fleet_lanes(LANES = Set("g", "a1", "a2", "b"),
    TENANT_OF = Map("g" -> "G", "a1" -> "A", "a2" -> "A", "b" -> "B"),
    HANGING = Set("a1", "a2", "b"), WORKERS = 2, PART_TICKS = 2, HANG_TICKS = 2, RUNS = 3,
    KEEP_TURNS = false, TENANT_CAP = true).*
}

// Two lanes of a tenant whose cluster answers and two of a tenant whose
// cluster does not: the round-robin alone would give the second worker to
// the tenant that does not answer when the first healthy lane ends.
module fleet_lanes_current_cap {
  import fleet_lanes(LANES = Set("g", "h", "a1", "a2"),
    TENANT_OF = Map("g" -> "G", "h" -> "G", "a1" -> "A", "a2" -> "A"),
    HANGING = Set("a1", "a2"), WORKERS = 2, PART_TICKS = 3, HANG_TICKS = 3, RUNS = 2,
    KEEP_TURNS = true, TENANT_CAP = true).*
}

// Mutant: no cap for each tenant.
module fleet_lanes_no_tenant_cap {
  import fleet_lanes(LANES = Set("g", "h", "a1", "a2"),
    TENANT_OF = Map("g" -> "G", "h" -> "G", "a1" -> "A", "a2" -> "A"),
    HANGING = Set("a1", "a2"), WORKERS = 2, PART_TICKS = 3, HANG_TICKS = 3, RUNS = 2,
    KEEP_TURNS = true, TENANT_CAP = false).*
}
