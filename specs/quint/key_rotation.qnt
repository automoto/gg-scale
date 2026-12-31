// -*- mode: Bluespec; -*-

// The change of the root key that seals the server_secrets rows.
// SERVER_ENC_KEY seals and opens. SERVER_ENC_KEY_PREVIOUS only opens
// (RootKeyring in internal/secretseal/store.go). Source of each step:
// - open: Store.checkRootKey: ServerSecretRow of the key check row
//   (server_enc_key_check) and Cipher.decryptWithADFrom, which tells if the
//   primary key opened it. A host whose keys do not open the row stops with
//   ErrWrongRootKey.
// - reseal: Store.reseal, which calls Pool.ResealServerSecret: an UPDATE with
//   "WHERE name = $1 AND value_enc = <the bytes that it read>". After a lost
//   compare the code reads the row again in the same start. A host whose keys
//   open the new copy goes on, and a host whose keys do not open it stops. The
//   model sends the host back to open, which gives the same result.
// - the operator: the deploys and the environment of each host.
//
// The key check row is the first row of the start, so the model has one value
// for all server_secrets rows: a host that loses the compare on the key check
// row stops before it writes another row. A start that stops in the middle
// leaves rows under the old key, and the next start with the new key and the
// previous key seals them again
// (TestOpenStore_should_finish_a_rotation_that_stopped_in_the_middle). The
// row data is under the data key, which a rotation does not change
// (ENVELOPE).
//
// The modules other than key_rotation_current and
// key_rotation_current_wrong_key keep the design choices that the code did not
// take, and the code without the compare.
//
// Not in the model: the first conversion (secret_seal.qnt), a lost update of
// a row during the re-seal (the same shape as rowKeepsLastWrite there), and
// crossed keys: host "a" has new key X and previous key Y, host "b" has new
// key Y and previous key X. Each start opens both keys and seals each row
// again under its own new key, so the rows can end mixed. Both hosts still
// open every row and no data is lost while both keys stay. But the log line
// "SERVER_ENC_KEY_PREVIOUS opens no row now" can be wrong, and a host that
// then removes its previous key stops: with ErrWrongRootKey when the key
// check row is under the other key, or with ErrCannotOpen when only another
// row is
// (TestOpenStore_should_keep_rows_open_but_mixed_when_hosts_rotate_with_crossed_keys).
// The code does not stop this case: a host whose previous key is the new key
// of another host cannot know it. The guide says that every host must have
// the same pair of keys.
module key_rotation {
  // false: two deploys. (new key, opens old), then (new key).
  // true: three deploys. (old key, opens new), (new key, opens old), (new key).
  const THREE_STEPS: bool
  // true: the root key seals only server_secrets, which has a data key. The
  // data key seals the row data, and a host keeps it in memory.
  // false: the root key seals the row data.
  const ENVELOPE: bool
  // true: in the first deploy, the operator stops each host and gives each
  // host the new environment values before a host starts again. The second
  // deploy, which removes the old key, goes host by host.
  const FULL_STOP: bool
  // true: a start writes the new seal only if the row is still under the key
  // that the start read (ResealServerSecret). If not, the start reads again.
  // false: the start writes the new seal with no comparison.
  const RESEAL_COMPARES: bool
  // The new key that host "b" gets. Host "a" gets key 2. 3 is a mistake of
  // the operator, for example a key made for each region.
  const NEW_KEY_OF_B: int

  pure val HOSTS = Set("a", "b")
  pure val OLD = 1
  pure val NEW = 2
  pure val MAX_CRASHES = 2
  pure val LAST = if (THREE_STEPS) 3 else 2

  type Cfg = { primary: int, extra: Set[int] }
  type Pc = Down | Opened | Up

  pure def keysOf(c: Cfg): Set[int] = c.extra.union(Set(c.primary))
  pure def newKeyOf(h: str): int = if (h == "b") NEW_KEY_OF_B else NEW

  // The environment values that the operator sets on host h in each deploy.
  pure def cfgOf(p: int, h: str): Cfg =
    if (p == 0) { primary: OLD, extra: Set() }
    else if (THREE_STEPS and p == 1) { primary: OLD, extra: Set(newKeyOf(h)) }
    else if (p == LAST) { primary: newKeyOf(h), extra: Set() }
    else { primary: newKeyOf(h), extra: Set(OLD) }

  // The environment of each host. A host reads it at its start.
  var cfg: str -> Cfg
  // The keys of the process that runs.
  var loaded: str -> Cfg
  var pc: str -> Pc
  // The root key that seals the server_secrets rows.
  var sealedBy: int
  // The root key that the start of each host read on the rows.
  var seen: str -> int
  // The root key that seals the data row. Not used with ENVELOPE.
  var rowKey: int
  // The deploy of the rotation that the operator does now. 0: before.
  var phase: int
  var crashes: int

  action init = all {
    cfg' = HOSTS.mapBy(h => cfgOf(0, h)),
    loaded' = HOSTS.mapBy(h => cfgOf(0, h)),
    pc' = HOSTS.mapBy(_ => Up),
    sealedBy' = OLD,
    seen' = HOSTS.mapBy(_ => OLD),
    rowKey' = OLD,
    phase' = 0,
    crashes' = 0,
  }

  // The operator starts the next deploy when each host runs the present one.
  action nextPhase = all {
    phase < LAST,
    HOSTS.forall(h => pc.get(h) == Up and loaded.get(h) == cfgOf(phase, h)),
    phase' = phase + 1,
    cfg' = cfg, loaded' = loaded, pc' = pc, sealedBy' = sealedBy, seen' = seen, rowKey' = rowKey, crashes' = crashes,
  }

  // The deploy reaches one host: new environment values and a restart.
  action deploy(h: str): bool = all {
    cfg.get(h) != cfgOf(phase, h),
    cfg' = cfg.set(h, cfgOf(phase, h)),
    pc' = pc.set(h, Down),
    loaded' = loaded, sealedBy' = sealedBy, seen' = seen, rowKey' = rowKey, phase' = phase, crashes' = crashes,
  }

  // A crash. The host starts again with the environment values that it has.
  action crash(h: str): bool = all {
    pc.get(h) != Down,
    crashes < MAX_CRASHES,
    crashes' = crashes + 1,
    pc' = pc.set(h, Down),
    cfg' = cfg, loaded' = loaded, sealedBy' = sealedBy, seen' = seen, rowKey' = rowKey, phase' = phase,
  }

  // Store.checkRootKey opens the key check row. With no key that opens it,
  // the host does not start (ErrWrongRootKey).
  action open(h: str): bool = all {
    pc.get(h) == Down,
    keysOf(cfg.get(h)).contains(sealedBy),
    not(FULL_STOP) or phase != 1 or HOSTS.forall(o =>
      cfg.get(o) == cfgOf(phase, o) and (pc.get(o) == Down or loaded.get(o) == cfg.get(o))),
    pc' = pc.set(h, Opened),
    loaded' = loaded.set(h, cfg.get(h)),
    seen' = seen.set(h, sealedBy),
    cfg' = cfg, sealedBy' = sealedBy, rowKey' = rowKey, phase' = phase, crashes' = crashes,
  }

  // Store.reseal seals again, under its own key, what is under another key.
  // With RESEAL_COMPARES, a row that another host sealed in the time between
  // sends the start back to its first step.
  action reseal(h: str): bool = {
    val mine = loaded.get(h)
    val lost = RESEAL_COMPARES and sealedBy != seen.get(h)
    all {
      pc.get(h) == Opened,
      sealedBy' = if (lost) sealedBy else mine.primary,
      rowKey' = if (not(lost) and not(ENVELOPE) and keysOf(mine).contains(rowKey)) mine.primary else rowKey,
      pc' = pc.set(h, if (lost) Down else Up),
      cfg' = cfg, loaded' = loaded, seen' = seen, phase' = phase, crashes' = crashes,
    }
  }

  // A request writes the data row. Without ENVELOPE the row is under the root
  // key of the host that writes it.
  action write(h: str): bool = all {
    not(ENVELOPE),
    pc.get(h) == Up,
    rowKey' = loaded.get(h).primary,
    cfg' = cfg, loaded' = loaded, pc' = pc, sealedBy' = sealedBy, seen' = seen, phase' = phase, crashes' = crashes,
  }

  action step = {
    nondet h = HOSTS.oneOf()
    any { nextPhase, deploy(h), crash(h), open(h), reseal(h), write(h) }
  }

  // Properties.

  // Each host that runs can open the data row. With ENVELOPE it has the data
  // key in memory.
  val runningHostsCanRead = HOSTS.forall(h =>
    pc.get(h) == Up implies (ENVELOPE or keysOf(loaded.get(h)).contains(rowKey)))

  // Each host can start again with the environment values that it has.
  val everyHostCanStart = HOSTS.forall(h => keysOf(cfg.get(h)).contains(sealedBy))

  // A host that completed its start can start again with the same
  // environment values. For the modules where the hosts have different new
  // keys: the host with the other key must stop, and must not take the store
  // away from a host that runs.
  val upHostsCanStartAgain = HOSTS.forall(h =>
    (pc.get(h) == Up and loaded.get(h) == cfg.get(h)) implies keysOf(cfg.get(h)).contains(sealedBy))

  // When each host runs the last deploy, nothing is under the old key, so the
  // operator can destroy it.
  val oldKeyIsFree =
    (phase == LAST and HOSTS.forall(h => pc.get(h) == Up and loaded.get(h) == cfgOf(LAST, h))) implies
      (sealedBy == NEW and (ENVELOPE or rowKey == NEW))

  // Not properties. A violation shows that the model can reach the state.
  val neverDone = not(phase == LAST and HOSTS.forall(h => pc.get(h) == Up and loaded.get(h) == cfgOf(LAST, h)))
  val neverSealedUnderNew = sealedBy == OLD
}

// The code and the operator guide: two deploys with a full stop in the first,
// a data key, and a seal that compares.
module key_rotation_current {
  import key_rotation(THREE_STEPS = false, ENVELOPE = true, FULL_STOP = true, RESEAL_COMPARES = true, NEW_KEY_OF_B = 2).*
}

// The code, with another new key on host "b". Host "b" must not start.
module key_rotation_current_wrong_key {
  import key_rotation(THREE_STEPS = false, ENVELOPE = true, FULL_STOP = true, RESEAL_COMPARES = true, NEW_KEY_OF_B = 3).*
}

// The code without the compare, with another new key on host "b".
module key_rotation_wrong_key {
  import key_rotation(THREE_STEPS = false, ENVELOPE = true, FULL_STOP = true, RESEAL_COMPARES = false, NEW_KEY_OF_B = 3).*
}

// The code without the compare, with the same new key on both hosts.
module key_rotation_full_stop {
  import key_rotation(THREE_STEPS = false, ENVELOPE = true, FULL_STOP = true, RESEAL_COMPARES = false, NEW_KEY_OF_B = 2).*
}

// Two deploys host by host, with a data key: the first deploy without the
// full stop.
module key_rotation_two_steps_envelope {
  import key_rotation(THREE_STEPS = false, ENVELOPE = true, FULL_STOP = false, RESEAL_COMPARES = false, NEW_KEY_OF_B = 2).*
}

// Two deploys host by host, and the root key seals the row data.
module key_rotation_two_steps_direct {
  import key_rotation(THREE_STEPS = false, ENVELOPE = false, FULL_STOP = false, RESEAL_COMPARES = false, NEW_KEY_OF_B = 2).*
}

// Three deploys, the root key seals the row data. Not taken.
module key_rotation_three_steps_direct {
  import key_rotation(THREE_STEPS = true, ENVELOPE = false, FULL_STOP = false, RESEAL_COMPARES = false, NEW_KEY_OF_B = 2).*
}

// Three deploys, with a data key. Safe with no full stop. Not taken.
module key_rotation_three_steps_envelope {
  import key_rotation(THREE_STEPS = true, ENVELOPE = true, FULL_STOP = false, RESEAL_COMPARES = false, NEW_KEY_OF_B = 2).*
}

// Two deploys with a full stop, and the root key seals the row data.
module key_rotation_full_stop_direct {
  import key_rotation(THREE_STEPS = false, ENVELOPE = false, FULL_STOP = true, RESEAL_COMPARES = false, NEW_KEY_OF_B = 2).*
}
