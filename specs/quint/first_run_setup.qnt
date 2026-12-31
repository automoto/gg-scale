// -*- mode: Bluespec; -*-

// First-run setup of the control panel: a person gives the bootstrap token
// and becomes the first platform admin. Sources:
// internal/controlpanel/bootstrap.go (Bootstrap, LoadBootstrap, complete),
// internal/controlpanel/login.go (setupOffered, setupTokenPage,
// verifySetupToken, completeSetup, createFirstAdmin),
// internal/db/queries/control_panel_users.sql (LockFirstControlPanelAdmin,
// CountControlPanelUsers, CreateFirstControlPanelAdmin).
//
// Each host makes a token of its own at its start (LoadBootstrap) and keeps
// only the hash in memory. With CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log the
// token is in the logs, so each person who can read the logs has a token.
//
// CreateFirstControlPanelAdmin is one statement: INSERT ... SELECT ... WHERE
// NOT EXISTS (SELECT 1 FROM control_panel_users). The model has two steps
// for it. Under READ COMMITTED the subquery does not see a row that another
// transaction has not committed yet, and it does not wait for that
// transaction. The email addresses are different, so the unique index does
// not stop the second insert. createFirstAdmin takes the advisory lock of
// LockFirstControlPanelAdmin in the same transaction, before the insert, and
// the commit releases it. LoadBootstrap takes the same lock around its count
// of the users and the token write.
//
// Not in the model: the grant of the platform admin role (the same
// transaction), a failed insert, a failed or blocked token write (the
// transaction then ends and the host does not start), a restart.
//
// servePage and checkToken read the users and serve in one step. The code
// reads in one transaction and sends the page after its commit, so a page can
// go out just after another host commits the first admin. The next request
// to that host then gets 410, and the insert refuses a second admin.
//
// noTokenAfterAdmin holds in first_run_setup_current by the step size:
// startLocked is one step. The lock justifies that: the code holds it from the
// count to the commit after the token write, and each first-admin insert
// takes the same lock. Not in the model: when the start timeout ends during
// a token write that blocks, LoadBootstrap fails and the lock goes free, but
// the write can go on and finish after another host made the admin. That
// token is dead: no host holds its hash, because the host that wrote it did
// not start.
module first_run_setup {
  // true: the setup transaction takes one advisory lock before the insert
  // (LockFirstControlPanelAdmin).
  const SETUP_TAKES_LOCK: bool
  // true: when the insert returns no row (errBootstrapUnavailable),
  // createFirstAdmin calls Bootstrap.complete() on its host.
  const COMPLETE_ON_NO_ROW: bool
  // true: LoadBootstrap counts the users and writes the token in one
  // transaction that holds the same lock.
  const START_TAKES_LOCK: bool
  // true: each setup route of a host that offers setup reads whether a user
  // exists (setupOffered), and calls Bootstrap.complete() when one does.
  const CHECK_USERS_ON_OFFER: bool

  pure val HOSTS = Set("a", "b")
  pure val REQUESTS = Set("r1", "r2")

  type Pc = Idle | TokenOk | SawNoUser | Done | Refused
  type Request = { pc: Pc, host: str }
  // The start of a host: not started, counted no user (only without the
  // lock), started.
  type Start = NotStarted | CountedNoUser | Started

  // Bootstrap.pending of each host.
  var pending: str -> bool
  var start: str -> Start
  // The committed rows of control_panel_users.
  var admins: int
  var requests: str -> Request
  // The holder of the advisory lock. "": free.
  var lock: str
  // A host wrote its token while a user existed.
  var tokenAfterAdmin: bool
  // A host served a setup page (the token page or the admin form).
  var served: bool
  // A host served a setup page while a user existed.
  var servedAfterAdmin: bool

  action init = all {
    pending' = HOSTS.mapBy(_ => false),
    start' = HOSTS.mapBy(_ => NotStarted),
    admins' = 0,
    requests' = REQUESTS.mapBy(_ => { pc: Idle, host: "" }),
    lock' = "",
    tokenAfterAdmin' = false,
    served' = false,
    servedAfterAdmin' = false,
  }

  // LoadBootstrap with the lock: one step. It waits while a setup
  // transaction holds the lock.
  action startLocked(h: str): bool = all {
    START_TAKES_LOCK,
    start.get(h) == NotStarted,
    lock == "",
    start' = start.set(h, Started),
    pending' = pending.set(h, admins == 0),
    tokenAfterAdmin' = tokenAfterAdmin,
    admins' = admins, requests' = requests, lock' = lock,
    served' = served, servedAfterAdmin' = servedAfterAdmin,
  }

  // LoadBootstrap without the lock: the count of the users.
  action countUsers(h: str): bool = all {
    not(START_TAKES_LOCK),
    start.get(h) == NotStarted,
    start' = start.set(h, if (admins == 0) CountedNoUser else Started),
    pending' = pending, tokenAfterAdmin' = tokenAfterAdmin,
    admins' = admins, requests' = requests, lock' = lock,
    served' = served, servedAfterAdmin' = servedAfterAdmin,
  }

  // LoadBootstrap without the lock: the token write after a count of zero.
  action writeToken(h: str): bool = all {
    start.get(h) == CountedNoUser,
    start' = start.set(h, Started),
    pending' = pending.set(h, true),
    tokenAfterAdmin' = (tokenAfterAdmin or admins > 0),
    admins' = admins, requests' = requests, lock' = lock,
    served' = served, servedAfterAdmin' = servedAfterAdmin,
  }

  // setupTokenPage: Pending(), then setupOffered when the host checks.
  action servePage(h: str): bool = all {
    pending.get(h),
    if (CHECK_USERS_ON_OFFER and admins > 0) all {
      pending' = pending.set(h, false),
      served' = served, servedAfterAdmin' = servedAfterAdmin,
    } else all {
      pending' = pending,
      served' = true, servedAfterAdmin' = (servedAfterAdmin or admins > 0),
    },
    start' = start, admins' = admins, requests' = requests, lock' = lock,
    tokenAfterAdmin' = tokenAfterAdmin,
  }

  // verifySetupToken and completeSetup: Pending(), setupOffered when the host
  // checks, and tokenMatches(), with the token of the host that gets the
  // request. A good token gets the admin form.
  action checkToken(r: str, h: str): bool = all {
    requests.get(r).pc == Idle,
    pending.get(h),
    if (CHECK_USERS_ON_OFFER and admins > 0) all {
      requests' = requests.set(r, { pc: Refused, host: h }),
      pending' = pending.set(h, false),
      served' = served, servedAfterAdmin' = servedAfterAdmin,
    } else all {
      requests' = requests.set(r, { pc: TokenOk, host: h }),
      pending' = pending,
      served' = true, servedAfterAdmin' = (servedAfterAdmin or admins > 0),
    },
    start' = start, admins' = admins, lock' = lock,
    tokenAfterAdmin' = tokenAfterAdmin,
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
    start' = start, admins' = admins, tokenAfterAdmin' = tokenAfterAdmin,
    served' = served, servedAfterAdmin' = servedAfterAdmin,
  }

  // The insert and the commit, then Bootstrap.complete() on that host.
  action insertAdmin(r: str): bool = all {
    requests.get(r).pc == SawNoUser,
    admins' = admins + 1,
    requests' = requests.set(r, requests.get(r).with("pc", Done)),
    pending' = pending.set(requests.get(r).host, false),
    lock' = if (lock == r) "" else lock,
    start' = start, tokenAfterAdmin' = tokenAfterAdmin,
    served' = served, servedAfterAdmin' = servedAfterAdmin,
  }

  action step = {
    nondet r = REQUESTS.oneOf()
    nondet h = HOSTS.oneOf()
    any {
      startLocked(h), countUsers(h), writeToken(h),
      servePage(h), checkToken(r, h), readUsers(r), insertAdmin(r),
    }
  }

  // Properties.

  // Setup makes one platform admin.
  val atMostOneFirstAdmin = admins <= 1

  // After setup, no host has the flag of the setup offer in memory. A
  // violation is not a way in: the flag stays set until the next setup
  // request on that host, and that request reads the users first and stops
  // the offer (noSetupServedAfterAdmin).
  val noHostOffersSetupAfterSetup = admins > 0 implies HOSTS.forall(h => not(pending.get(h)))

  // A host that refused a setup because an admin exists offers setup no
  // more.
  val refusedHostStopsOffer = REQUESTS.forall(r =>
    requests.get(r).pc == Refused implies not(pending.get(requests.get(r).host)))

  // No host serves a setup page (the token page or the admin form) when its
  // check sees an admin. In the model the check and the page are one step;
  // see the header for the code.
  val noSetupServedAfterAdmin = not(servedAfterAdmin)

  // No host writes its token after an admin exists. It holds by the step size
  // of startLocked; see the header.
  val noTokenAfterAdmin = not(tokenAfterAdmin)

  // Not properties. A violation shows that setup can complete, that a
  // request can find the admin of another request, and that a host can
  // serve the setup page.
  val neverSetUp = admins == 0
  val neverRefused = REQUESTS.forall(r => requests.get(r).pc != Refused)
  val neverServed = not(served)
}

// The code as it is.
module first_run_setup_current {
  import first_run_setup(
    SETUP_TAKES_LOCK = true, COMPLETE_ON_NO_ROW = true,
    START_TAKES_LOCK = true, CHECK_USERS_ON_OFFER = true
  ).*
}

// The code before the locks, the call of complete() on no row and the check
// of the users on each setup route.
module first_run_setup_before {
  import first_run_setup(
    SETUP_TAKES_LOCK = false, COMPLETE_ON_NO_ROW = false,
    START_TAKES_LOCK = false, CHECK_USERS_ON_OFFER = false
  ).*
}
