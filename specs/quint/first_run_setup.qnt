// -*- mode: Bluespec; -*-

// First-run setup of the control panel: a person gives the bootstrap token
// and becomes the first platform admin. Sources:
// internal/controlpanel/bootstrap.go (Bootstrap, LoadBootstrap, complete),
// internal/controlpanel/login.go (createFirstAdmin),
// internal/db/queries/control_panel_users.sql (LockFirstControlPanelAdmin,
// CreateFirstControlPanelAdmin).
//
// Each host makes a token of its own at its start and keeps only the hash in
// memory. With CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log the token is in the
// logs, so each person who can read the logs has a token.
//
// CreateFirstControlPanelAdmin is one statement: INSERT ... SELECT ... WHERE
// NOT EXISTS (SELECT 1 FROM control_panel_users). The model has two steps
// for it. Under READ COMMITTED the subquery does not see a row that another
// transaction has not committed yet, and it does not wait for that
// transaction. The email addresses are different, so the unique index does
// not stop the second insert. createFirstAdmin takes the advisory lock of
// LockFirstControlPanelAdmin in the same transaction, before the insert, and
// the commit releases it.
//
// Not in the model: the grant of the platform admin role (the same
// transaction), a failed insert, a restart of a host.
module first_run_setup {
  // true: the transaction takes one advisory lock before the insert
  // (LockFirstControlPanelAdmin).
  const SETUP_TAKES_LOCK: bool
  // true: when the insert returns no row (errBootstrapUnavailable),
  // createFirstAdmin calls Bootstrap.complete() on its host.
  const COMPLETE_ON_NO_ROW: bool

  pure val HOSTS = Set("a", "b")
  pure val REQUESTS = Set("r1", "r2")

  type Pc = Idle | TokenOk | SawNoUser | Done | Refused
  type Request = { pc: Pc, host: str }

  // Bootstrap.pending of each host.
  var pending: str -> bool
  // The rows of control_panel_users.
  var admins: int
  var requests: str -> Request
  // The holder of the advisory lock. "": free.
  var lock: str

  action init = all {
    pending' = HOSTS.mapBy(_ => true),
    admins' = 0,
    requests' = REQUESTS.mapBy(_ => { pc: Idle, host: "" }),
    lock' = "",
  }

  // createFirstAdmin: Pending() and tokenMatches(), with the token of the
  // host that gets the request.
  action checkToken(r: str, h: str): bool = all {
    requests.get(r).pc == Idle,
    pending.get(h),
    requests' = requests.set(r, { pc: TokenOk, host: h }),
    pending' = pending, admins' = admins, lock' = lock,
  }

  // LockFirstControlPanelAdmin, then the subquery of
  // CreateFirstControlPanelAdmin reads the table. With rows, the statement
  // returns no row, the transaction ends (errBootstrapUnavailable) and
  // createFirstAdmin calls Bootstrap.complete() on its host.
  action readUsers(r: str): bool = all {
    requests.get(r).pc == TokenOk,
    not(SETUP_TAKES_LOCK) or lock == "",
    requests' = requests.set(r, requests.get(r).with("pc", if (admins == 0) SawNoUser else Refused)),
    lock' = if (SETUP_TAKES_LOCK and admins == 0) r else lock,
    pending' = if (COMPLETE_ON_NO_ROW and admins > 0) pending.set(requests.get(r).host, false) else pending,
    admins' = admins,
  }

  // The insert and the commit, then Bootstrap.complete() on that host.
  action insertAdmin(r: str): bool = all {
    requests.get(r).pc == SawNoUser,
    admins' = admins + 1,
    requests' = requests.set(r, requests.get(r).with("pc", Done)),
    pending' = pending.set(requests.get(r).host, false),
    lock' = if (lock == r) "" else lock,
  }

  action step = {
    nondet r = REQUESTS.oneOf()
    nondet h = HOSTS.oneOf()
    any { checkToken(r, h), readUsers(r), insertAdmin(r) }
  }

  // Properties.

  // Setup makes one platform admin.
  val atMostOneFirstAdmin = admins <= 1

  // After setup, no host offers setup. A violation is not a way in: the
  // statement refuses a second admin when the first is committed. A host
  // stops the offer at its first refused request (refusedHostStopsOffer).
  val noHostOffersSetupAfterSetup = admins > 0 implies HOSTS.forall(h => not(pending.get(h)))

  // A host that refused a setup because an admin exists offers setup no
  // more.
  val refusedHostStopsOffer = REQUESTS.forall(r =>
    requests.get(r).pc == Refused implies not(pending.get(requests.get(r).host)))

  // Not properties. A violation shows that setup can complete, and that a
  // request can find the admin of another request.
  val neverSetUp = admins == 0
  val neverRefused = REQUESTS.forall(r => requests.get(r).pc != Refused)
}

// The code as it is.
module first_run_setup_current {
  import first_run_setup(SETUP_TAKES_LOCK = true, COMPLETE_ON_NO_ROW = true).*
}

// The code before the lock and before the call of complete() on no row.
module first_run_setup_before {
  import first_run_setup(SETUP_TAKES_LOCK = false, COMPLETE_ON_NO_ROW = false).*
}
