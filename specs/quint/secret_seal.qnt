// -*- mode: Bluespec; -*-

// The conversion of the secrets at startup. A host of the new release seals
// each server_secrets row under the root key (SERVER_ENC_KEY), clears the
// plain copy, opens the data key, and converts the row data to the data key.
// Source of each step:
// - checkRootKey: the migrations (0093 raises the release floor), then
//   Store.checkRootKey in internal/secretseal/store.go: InsertSealedServerSecret
//   of the key check row (server_enc_key_check), then ServerSecretRow and an
//   open of that row.
// - getLegacyRow, sealServerSecret, clearServerSecretValue: Store.sealRows,
//   which calls Store.Get and Store.settle for each row that has content.
//   SealServerSecret seals a plain value and clears it in one UPDATE that
//   compares the plain value. Store.settleSealed opens a sealed copy, and
//   ClearServerSecretValue clears a plain value beside it with an UPDATE that
//   compares value_enc. twofactor.LoadLegacy and secretseal.LoadLegacy then
//   read the row again with Store.Get.
// - loadDataKey: secretseal.LoadDataKey, which calls Store.Ensure
//   (InsertSealedServerSecret ... ON CONFLICT DO NOTHING, then Store.Get).
// - listToConvert, convertRow: secretconvert.Run, table.batch and table.again
//   in internal/secretconvert/tables.go (List...ToConvert, Get..., and the
//   Convert... UPDATE that compares the bytes that it read). A lost compare
//   reads the row again. secretconvert.Load runs before the host serves.
// - oldWrite, oldStart: the release before (twofactor.Load, secretseal.Load,
//   Cipher.Decrypt, DecryptOrPlain).
//
// The design modules keep the weakest reading of the design that came before
// the code: separate statements and no check. Each rule is a flag.
//
// The store has:
// - one server_secrets row with a plain value: the legacy key that seals the
//   row data of the release before (two_factor_enc_key or credential_enc_key).
//   A deployment that has these keys in the environment has no such row.
// - one new server_secrets row: the data key (data_enc_key), sealed under the
//   root key.
// - one data row (a TOTP secret, a Steam key or a fleet config value), with a
//   version that goes up at each write of a request. The control panel
//   computes its CSRF token from the session row, so csrf_secret is not in the
//   conversion.
//
// Not in the model:
// - key rotation (key_rotation.qnt), more than one data row, a lost response
//   after a commit (each write here is safe to run again), the bound of
//   maxRowReads (the model reads again with no bound).
// - the conversion marker (server_secrets_converted): no step of the model
//   writes a plain server_secrets row after the first conversion. Test:
//   TestOpenStore_should_stop_on_a_plain_only_row_after_the_conversion.
// - the row name as associated data: the model has one row of each kind. Test:
//   TestOpenStore_should_stop_when_the_sealed_copy_of_another_row_is_copied_in.
// - a data row that no key opens: here each data row opens with the legacy
//   key. Test: TestLoad_should_stop_after_converting_each_readable_row_when_rows_do_not_convert.
// - a value that the old host reads from a converted fleet config and seals
//   again: here the old host writes only values of its own. fleet.ConvertConfig
//   keeps the inner value when it opens under the row data of that value.
//   Tests: TestLoad_should_keep_a_fleet_value_that_a_host_of_the_previous_release_wrote_again,
//   TestConvertConfig_should_repair_only_a_value_of_its_own_row_that_an_old_host_sealed_again.
module secret_seal {
  // true: the legacy key is a plain row in server_secrets (zero-config).
  // false: the legacy key is in the environment of each host.
  const LEGACY_KEY_IN_DB: bool
  // false: the operator stops each host of the old release before the first
  // start of the new release (the deploy decision). true: an old host runs.
  const OLD_HOST_RUNS: bool
  // true: a host serves requests before it converts the row data. The code
  // converts before it serves.
  const CONVERT_IN_BACKGROUND: bool
  // true: the conversion writes a data row only if the row is still the row
  // that it read (the Convert... UPDATE).
  const ROW_COMPARE_AND_SET: bool
  // true: each start clears a plain value that has a sealed copy
  // (Store.settleSealed). false: a start clears only the plain value that it
  // sealed itself.
  const CLEAR_CHECKS_PLAIN: bool
  // true: a sealed value that the host cannot open stops the start
  // (ErrCannotOpen, ErrWrongRootKey). false: the host handles it as no value
  // and generates a new one.
  const UNREADABLE_IS_ERROR: bool
  // true: one host converts at a time (a database lock). The code has no lock.
  const CONVERSION_LOCK: bool
  // true: the first write of a start is a key check row. A host whose key
  // does not open that row stops before it writes anything else.
  const KEY_CHECK_ROW: bool
  // true: the seal of a plain row and the clear of its plain value are one
  // statement (SealServerSecret). false: two statements.
  const ONE_STATEMENT_SEAL: bool
  // true: the migration of the new release raises the release floor, so a
  // host of the old release does not start again.
  const RELEASE_FLOOR: bool
  // true: a new host that serves opens a data row in the old format with the
  // legacy key. false: the ciphers that secretconvert.Load returns open only
  // the data format, so a row that an old host writes after the conversion
  // fails on a new host until the next start converts it.
  const NEW_HOST_OPENS_LEGACY: bool
  // The root key of host "b". Host "a" has key 1. 2 is a wrong key.
  const KEY_OF_B: int

  pure val HOSTS = Set("a", "b")
  pure val MAX_VER = 3
  pure val MAX_CRASHES = 2
  // The format of the data row: 0 is the old format (sealed under the legacy
  // key). n > 0 is the new format, sealed under the data key with identity n.
  pure val LEGACY = 0

  type Pc = Down | KeyChecked | LoadedLegacy | SealedLegacy | ClearedLegacy | HasDataKey | ReadRow | Up
  type Row = { fmt: int, ver: int }
  type Host = { pc: Pc, memLegacy: bool, memData: int, didSeal: bool, seen: Row }
  type Store = {
    legacyPlain: bool, // server_secrets.value of the legacy key holds the key
    legacyEnc: int,    // root key of value_enc of the legacy key. 0: none
    keyCheck: int,     // root key of the key check row. 0: no row
    dataEnc: int,      // root key that seals the data key. 0: no row
    dataSid: int,      // identity of the data key. 0: no row
    row: Row,
  }
  type Backup = { taken: bool, legacyPlain: bool, fmt: int, ver: int }

  pure val DOWN: Host = { pc: Down, memLegacy: false, memData: 0, didSeal: false, seen: { fmt: LEGACY, ver: 0 } }
  pure def keyOf(h: str): int = if (h == "b") KEY_OF_B else 1

  var store: Store
  var hosts: str -> Host
  // The holder of the conversion lock. "": free.
  var lock: str
  // One host of the old release. It ran before the deploy.
  var oldUp: bool
  var nextSid: int
  // History variables.
  var lastWrite: int
  var crashes: int
  var backup: Backup

  action init = all {
    store' = { legacyPlain: LEGACY_KEY_IN_DB, legacyEnc: 0, keyCheck: 0, dataEnc: 0, dataSid: 0, row: { fmt: LEGACY, ver: 1 } },
    hosts' = HOSTS.mapBy(_ => DOWN),
    lock' = "",
    oldUp' = true,
    nextSid' = 1,
    lastWrite' = 1,
    crashes' = 0,
    backup' = { taken: false, legacyPlain: false, fmt: LEGACY, ver: 0 },
  }

  def pcOf(h: str): Pc = hosts.get(h).pc
  def freed(h: str): str = if (lock == h) "" else lock
  // A host serves requests when its start is complete, or from the time it
  // has the data key if the conversion runs in the background.
  def serving(h: str): bool =
    pcOf(h) == Up or (CONVERT_IN_BACKGROUND and (pcOf(h) == HasDataKey or pcOf(h) == ReadRow))

  action keep = all {
    oldUp' = oldUp, nextSid' = nextSid, lastWrite' = lastWrite, crashes' = crashes, backup' = backup,
  }

  // The start of a host of the new release: the lock and the key check row
  // (Store.checkRootKey). A host with a key that does not open the key check
  // row does not start.
  action checkRootKey(h: str): bool = all {
    pcOf(h) == Down,
    OLD_HOST_RUNS or not(oldUp),
    not(CONVERSION_LOCK) or lock == "",
    not(KEY_CHECK_ROW) or store.keyCheck == 0 or store.keyCheck == keyOf(h),
    store' = if (KEY_CHECK_ROW and store.keyCheck == 0) store.with("keyCheck", keyOf(h)) else store,
    hosts' = hosts.set(h, DOWN.with("pc", KeyChecked)),
    lock' = if (CONVERSION_LOCK) h else lock,
    keep,
  }

  // The start stops: the host cannot open a sealed value.
  action stopStart(h: str): bool = all {
    hosts' = hosts.set(h, DOWN),
    lock' = freed(h),
    store' = store,
    keep,
  }

  // Store.Get of the legacy key row: the sealed copy first, then the plain
  // value.
  action getLegacyRow(h: str): bool = {
    val readable = not(LEGACY_KEY_IN_DB) or
      (if (store.legacyEnc != 0) store.legacyEnc == keyOf(h) else store.legacyPlain)
    all {
      pcOf(h) == KeyChecked,
      if (readable) all {
        hosts' = hosts.set(h, hosts.get(h).with("pc", LoadedLegacy).with("memLegacy", true)),
        lock' = lock, store' = store, keep,
      } else stopStart(h),
    }
  }

  // SealServerSecret: UPDATE server_secrets SET value_enc = seal(value) WHERE
  // value_enc IS NULL. With ONE_STATEMENT_SEAL the same UPDATE sets value to
  // NULL.
  action sealServerSecret(h: str): bool = {
    val doSeal = LEGACY_KEY_IN_DB and store.legacyEnc == 0
    all {
      pcOf(h) == LoadedLegacy,
      store' = if (doSeal)
          store.with("legacyEnc", keyOf(h)).with("legacyPlain", store.legacyPlain and not(ONE_STATEMENT_SEAL))
        else store,
      hosts' = hosts.set(h, hosts.get(h).with("pc", SealedLegacy).with("didSeal", doSeal)),
      lock' = lock, keep,
    }
  }

  // ClearServerSecretValue: the clear of a plain value that has a sealed copy,
  // in a statement of its own.
  action clearServerSecretValue(h: str): bool = {
    val doClear = store.legacyPlain and (CLEAR_CHECKS_PLAIN or hosts.get(h).didSeal)
    all {
      pcOf(h) == SealedLegacy,
      store' = if (doClear) store.with("legacyPlain", false) else store,
      hosts' = hosts.set(h, hosts.get(h).with("pc", ClearedLegacy)),
      lock' = lock, keep,
    }
  }

  // LoadDataKey: INSERT ... ON CONFLICT DO NOTHING of a new sealed key, then a
  // read of the row that won (Store.Ensure).
  action loadDataKey(h: str): bool = {
    val absent = store.dataEnc == 0
    val mine = store.dataEnc == keyOf(h)
    val me = hosts.get(h)
    all {
      pcOf(h) == ClearedLegacy,
      if (absent or (not(mine) and not(UNREADABLE_IS_ERROR))) all {
        store' = store.with("dataEnc", keyOf(h)).with("dataSid", nextSid),
        hosts' = hosts.set(h, me.with("pc", HasDataKey).with("memData", nextSid)),
        nextSid' = nextSid + 1,
        lock' = lock, oldUp' = oldUp, lastWrite' = lastWrite, crashes' = crashes, backup' = backup,
      } else if (mine) all {
        hosts' = hosts.set(h, me.with("pc", HasDataKey).with("memData", store.dataSid)),
        store' = store, lock' = lock, keep,
      } else stopStart(h),
    }
  }

  // The conversion reads a data row (List...ToConvert, or Get... after a lost
  // compare).
  action listToConvert(h: str): bool = all {
    pcOf(h) == HasDataKey,
    hosts' = hosts.set(h, hosts.get(h).with("pc", ReadRow).with("seen", store.row)),
    store' = store, lock' = lock, keep,
  }

  // The conversion writes the row that it read, in the new format (the
  // Convert... UPDATE). With ROW_COMPARE_AND_SET, a row that changed is read
  // again.
  action convertRow(h: str): bool = {
    val me = hosts.get(h)
    val changed = store.row != me.seen
    all {
      pcOf(h) == ReadRow,
      if (me.seen.fmt != LEGACY) all {
        hosts' = hosts.set(h, me.with("pc", Up)),
        lock' = freed(h), store' = store, keep,
      } else if (ROW_COMPARE_AND_SET and changed) all {
        hosts' = hosts.set(h, me.with("pc", HasDataKey)),
        lock' = lock, store' = store, keep,
      } else all {
        store' = store.with("row", { fmt: me.memData, ver: me.seen.ver }),
        hosts' = hosts.set(h, me.with("pc", Up)),
        lock' = freed(h), keep,
      },
    }
  }

  // A crash or a restart of a host of the new release.
  action crash(h: str): bool = all {
    pcOf(h) != Down,
    crashes < MAX_CRASHES,
    crashes' = crashes + 1,
    hosts' = hosts.set(h, DOWN),
    lock' = freed(h),
    store' = store, oldUp' = oldUp, nextSid' = nextSid, lastWrite' = lastWrite, backup' = backup,
  }

  // A request on a new host writes the data row (a new TOTP setup, a new
  // Steam key, a new fleet config).
  action newWrite(h: str): bool = all {
    serving(h),
    store.row.ver < MAX_VER,
    store' = store.with("row", { fmt: hosts.get(h).memData, ver: store.row.ver + 1 }),
    lastWrite' = store.row.ver + 1,
    hosts' = hosts, lock' = lock, oldUp' = oldUp, nextSid' = nextSid, crashes' = crashes, backup' = backup,
  }

  // The same request on the old host: it writes the old format.
  action oldWrite = all {
    oldUp,
    store.row.ver < MAX_VER,
    store' = store.with("row", { fmt: LEGACY, ver: store.row.ver + 1 }),
    lastWrite' = store.row.ver + 1,
    hosts' = hosts, lock' = lock, oldUp' = oldUp, nextSid' = nextSid, crashes' = crashes, backup' = backup,
  }

  action oldStop = all {
    oldUp,
    oldUp' = false,
    store' = store, hosts' = hosts, lock' = lock, nextSid' = nextSid, lastWrite' = lastWrite, crashes' = crashes, backup' = backup,
  }

  // The Load of the old release (twofactor.Load, secretseal.Load): the
  // environment key, or the plain value of the row. With a cleared value, the
  // old host does not start. With RELEASE_FLOOR it does not start after the
  // migration. The model takes the key check row as the time of the
  // migration. The migration runs before it, so the model lets an old host
  // start in more states than the code does.
  action oldStart = all {
    OLD_HOST_RUNS,
    not(oldUp),
    not(LEGACY_KEY_IN_DB) or store.legacyPlain,
    not(RELEASE_FLOOR) or store.keyCheck == 0,
    oldUp' = true,
    store' = store, hosts' = hosts, lock' = lock, nextSid' = nextSid, lastWrite' = lastWrite, crashes' = crashes, backup' = backup,
  }

  // A copy of the database leaves the operator, one time.
  action takeBackup = all {
    not(backup.taken),
    backup' = { taken: true, legacyPlain: store.legacyPlain, fmt: store.row.fmt, ver: store.row.ver },
    store' = store, hosts' = hosts, lock' = lock, oldUp' = oldUp, nextSid' = nextSid, lastWrite' = lastWrite, crashes' = crashes,
  }

  action step = {
    nondet h = HOSTS.oneOf()
    any {
      checkRootKey(h), getLegacyRow(h), sealServerSecret(h), clearServerSecretValue(h), loadDataKey(h),
      listToConvert(h), convertRow(h), crash(h), newWrite(h),
      oldWrite, oldStop, oldStart, takeBackup,
    }
  }

  // Properties.

  def canOpen(h: str): bool =
    if (store.row.fmt == LEGACY) NEW_HOST_OPENS_LEGACY and hosts.get(h).memLegacy
    else hosts.get(h).memData == store.row.fmt

  // Each host of the new release that serves requests can open the data row.
  val newHostsCanOpen = HOSTS.forall(h => serving(h) implies canOpen(h))

  // The data row is the last row that a request wrote.
  val rowKeepsLastWrite = store.row.ver == lastWrite

  // The data key that seals the data row is the data key of the store.
  val dataKeyNeverReplaced = store.row.fmt != LEGACY implies store.row.fmt == store.dataSid

  // The sealed rows of the store open with one root key.
  val storeOpensWithOneKey =
    (store.legacyEnc != 0 and store.dataEnc != 0) implies store.legacyEnc == store.dataEnc

  // After a complete start, with no host of the old release, the store has no
  // plain key and no row in the old format.
  val noPlainAfterStart =
    (HOSTS.exists(h => pcOf(h) == Up) and not(oldUp)) implies
      (not(store.legacyPlain) and store.row.fmt != LEGACY)

  // The old host can open the data row. A violation is the reason for the
  // full stop: Cipher.Decrypt returns an error, DecryptOrPlain returns the
  // sealed bytes.
  val oldHostCanOpen = oldUp implies store.row.fmt == LEGACY

  // "An old backup cannot open them": a backup does not open the secret that
  // the data row holds now. The backup opens it when it has the plain legacy
  // key and the row in the old format, and no request wrote the row since.
  // The owner accepted this: the operator guide says that a backup from before
  // the conversion stays sensitive.
  val oldBackupOpensNoCurrentSecret =
    not(backup.taken and backup.legacyPlain and backup.fmt == LEGACY and backup.ver == store.row.ver)

  // Not properties. A violation shows that the model can reach the state.
  val neverConverted = store.row.fmt == LEGACY
  val neverBothUp = not(HOSTS.forall(h => pcOf(h) == Up))
}

// The code: the legacy key in the database, a full stop, the key check row,
// no lock, a conversion with compares before the host serves.
module secret_seal_current {
  import secret_seal(LEGACY_KEY_IN_DB = true, OLD_HOST_RUNS = false, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = true, CLEAR_CHECKS_PLAIN = true, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = false, KEY_CHECK_ROW = true, ONE_STATEMENT_SEAL = true, RELEASE_FLOOR = true,
    NEW_HOST_OPENS_LEGACY = false,
    KEY_OF_B = 1).*
}

// The code, with the legacy keys in the environment.
module secret_seal_current_env {
  import secret_seal(LEGACY_KEY_IN_DB = false, OLD_HOST_RUNS = false, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = true, CLEAR_CHECKS_PLAIN = true, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = false, KEY_CHECK_ROW = true, ONE_STATEMENT_SEAL = true, RELEASE_FLOOR = true,
    NEW_HOST_OPENS_LEGACY = false,
    KEY_OF_B = 1).*
}

// The code, with a wrong root key on host "b".
module secret_seal_current_wrong_key {
  import secret_seal(LEGACY_KEY_IN_DB = true, OLD_HOST_RUNS = false, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = true, CLEAR_CHECKS_PLAIN = true, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = false, KEY_CHECK_ROW = true, ONE_STATEMENT_SEAL = true, RELEASE_FLOOR = true,
    NEW_HOST_OPENS_LEGACY = false,
    KEY_OF_B = 2).*
}

// The code, when the operator does not stop the old host. The old host cannot
// open the converted row, and a new host cannot open a row that the old host
// writes after the conversion. No write is lost.
module secret_seal_current_old_host {
  import secret_seal(LEGACY_KEY_IN_DB = true, OLD_HOST_RUNS = true, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = true, CLEAR_CHECKS_PLAIN = true, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = false, KEY_CHECK_ROW = true, ONE_STATEMENT_SEAL = true, RELEASE_FLOOR = true,
    NEW_HOST_OPENS_LEGACY = false,
    KEY_OF_B = 1).*
}

// The code without the compare of the conversion.
module secret_seal_no_compare {
  import secret_seal(LEGACY_KEY_IN_DB = true, OLD_HOST_RUNS = false, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = false, CLEAR_CHECKS_PLAIN = true, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = false, KEY_CHECK_ROW = true, ONE_STATEMENT_SEAL = true, RELEASE_FLOOR = true,
    NEW_HOST_OPENS_LEGACY = false,
    KEY_OF_B = 1).*
}

// The code with the seal and the clear in two statements, and a clear only of
// the value that the start sealed itself.
module secret_seal_two_statements {
  import secret_seal(LEGACY_KEY_IN_DB = true, OLD_HOST_RUNS = false, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = true, CLEAR_CHECKS_PLAIN = false, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = false, KEY_CHECK_ROW = true, ONE_STATEMENT_SEAL = false, RELEASE_FLOOR = true,
    NEW_HOST_OPENS_LEGACY = false,
    KEY_OF_B = 1).*
}

// The code without the key check row, with a wrong root key on host "b". This
// shows what the key check row is for.
module secret_seal_no_key_check {
  import secret_seal(LEGACY_KEY_IN_DB = true, OLD_HOST_RUNS = false, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = true, CLEAR_CHECKS_PLAIN = true, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = false, KEY_CHECK_ROW = false, ONE_STATEMENT_SEAL = true, RELEASE_FLOOR = true,
    NEW_HOST_OPENS_LEGACY = false,
    KEY_OF_B = 2).*
}

// The code with a wrong root key on host "b", and a host that handles a value
// that it cannot open as no value. This shows why the start must stop. The
// key check row is off, because it also stops host "b". The legacy keys are
// in the environment here: with a legacy key in the database, the Store.Get
// of that key stops host "b" before it reaches the data key.
module secret_seal_unreadable_is_absent {
  import secret_seal(LEGACY_KEY_IN_DB = false, OLD_HOST_RUNS = false, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = true, CLEAR_CHECKS_PLAIN = true, UNREADABLE_IS_ERROR = false,
    CONVERSION_LOCK = false, KEY_CHECK_ROW = false, ONE_STATEMENT_SEAL = true, RELEASE_FLOOR = true,
    NEW_HOST_OPENS_LEGACY = false,
    KEY_OF_B = 2).*
}

// The design before the code, for a zero-config deployment with a full stop.
module secret_seal_design {
  import secret_seal(LEGACY_KEY_IN_DB = true, OLD_HOST_RUNS = false, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = false, CLEAR_CHECKS_PLAIN = false, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = true, KEY_CHECK_ROW = false, ONE_STATEMENT_SEAL = false, RELEASE_FLOOR = false,
    NEW_HOST_OPENS_LEGACY = true,
    KEY_OF_B = 1).*
}

// The design before the code, for a deployment with the legacy keys in the
// environment.
module secret_seal_design_env {
  import secret_seal(LEGACY_KEY_IN_DB = false, OLD_HOST_RUNS = false, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = false, CLEAR_CHECKS_PLAIN = false, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = true, KEY_CHECK_ROW = false, ONE_STATEMENT_SEAL = false, RELEASE_FLOOR = false,
    NEW_HOST_OPENS_LEGACY = true,
    KEY_OF_B = 1).*
}

// The design before the code, when the operator does not stop the old host.
module secret_seal_design_old_host {
  import secret_seal(LEGACY_KEY_IN_DB = true, OLD_HOST_RUNS = true, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = false, CLEAR_CHECKS_PLAIN = false, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = true, KEY_CHECK_ROW = false, ONE_STATEMENT_SEAL = false, RELEASE_FLOOR = false,
    NEW_HOST_OPENS_LEGACY = true,
    KEY_OF_B = 1).*
}

// The design before the code, with the conversion of the row data in the
// background, so that the start does not wait for a large table.
module secret_seal_design_background {
  import secret_seal(LEGACY_KEY_IN_DB = true, OLD_HOST_RUNS = false, CONVERT_IN_BACKGROUND = true,
    ROW_COMPARE_AND_SET = false, CLEAR_CHECKS_PLAIN = false, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = true, KEY_CHECK_ROW = false, ONE_STATEMENT_SEAL = false, RELEASE_FLOOR = false,
    NEW_HOST_OPENS_LEGACY = true,
    KEY_OF_B = 1).*
}

// The design before the code, with a wrong root key on host "b".
module secret_seal_design_wrong_key {
  import secret_seal(LEGACY_KEY_IN_DB = true, OLD_HOST_RUNS = false, CONVERT_IN_BACKGROUND = false,
    ROW_COMPARE_AND_SET = false, CLEAR_CHECKS_PLAIN = false, UNREADABLE_IS_ERROR = true,
    CONVERSION_LOCK = true, KEY_CHECK_ROW = false, ONE_STATEMENT_SEAL = false, RELEASE_FLOOR = false,
    NEW_HOST_OPENS_LEGACY = true,
    KEY_OF_B = 2).*
}
