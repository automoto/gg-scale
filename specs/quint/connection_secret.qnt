// -*- mode: Bluespec; -*-

// The secret rule of a change of a fleet connection: which stored secret a
// change keeps, drops or must get again.
//
// Sources: internal/fleet/connection_admin.go (UpdateConnection,
// TestChangeValues, prepareChange, mergeConnectionValues, settingChanged,
// secretsForAddress, checkClearSecrets), internal/fleet/connection_backend.go
// (MarkAllowed, notAddress), internal/fleet/plugin/fields.go (validateField),
// internal/db/queries/fleet_connections.sql (LockFleetConnectionForChange,
// UpdateFleetConnection).
//
// One connection of a plugin whose field list has five fields:
//   addr  a URL setting (an address of the cluster),
//   note  a plain setting that the plugin marks not_address,
//   kp    a key pair: a key id in the settings and a secret key,
//   tok   a required secret,
//   opt   an optional secret.
// Two owners change the connection at the same time. A change reads the
// connection (the version), merges the typed values over the stored ones and
// applies the secret rule before its transaction; the transaction takes the
// project lock and the row lock, compares the version (ErrConnectionStale)
// and writes all values. The test call, the address check, the locked-field
// check and the grant read are left out: they refuse a change or not, and
// change no value.
//
// Each stored secret keeps the settings of the save that stored it (the
// values that the owner saw when they typed it). A setting value is two
// values, 1 and 2.
module connection_secret {
  // The field list marks addr not_address.
  const ADDR_MARKED: bool
  // The field list marks the key id of kp not_address.
  const KP_MARKED: bool
  // true: the mark has no effect on a URL, certificate, secret or key pair
  // field (MarkAllowed: only text and choice; validateField refuses such a
  // field list, and settingChanged ignores the mark there).
  const MARK_ONLY_ON_PLAIN: bool
  // true: settingChanged makes each secret needed again (secretsForAddress).
  // false: a change keeps every stored secret.
  const RETYPE_AFTER_CHANGE: bool
  // true: a new key id needs its secret key also when no other setting
  // changed.
  const NEW_KEY_ID_NEEDS_KEY: bool
  // true: the save compares the version that the change read.
  const VERSION_CHECK: bool
  // true: after a setting change, a required secret that is not typed is a
  // field error. false: it is dropped, as an optional secret is.
  const REQUIRED_REFUSED: bool

  pure val OWNERS = Set("o1", "o2")
  pure val VALUES = Set(1, 2)
  pure val MAX_SAVES = 3

  // A stored secret: present, and the addr and key id that were stored with
  // it.
  type Secret = { present: bool, addr: int, kp: int }
  type Stored = { ver: int, addr: int, note: int, kp: int, kpKey: Secret, tok: Secret, opt: Secret }
  // A change that was read and merged, and waits for its save.
  type Plan = { active: bool, readVer: int, next: Stored }

  pure val NONE: Secret = { present: false, addr: 0, kp: 0 }
  pure val IDLE: Plan = { active: false, readVer: 0, next: { ver: 0, addr: 0, note: 0, kp: 0, kpKey: NONE, tok: NONE, opt: NONE } }

  var stored: Stored
  var plans: str -> Plan
  var saves: int
  // History: a save wrote over a version that it did not read.
  var lostUpdate: bool

  action init = {
    val first = { present: true, addr: 1, kp: 1 }
    all {
      stored' = { ver: 1, addr: 1, note: 1, kp: 1, kpKey: first, tok: first, opt: first },
      plans' = OWNERS.mapBy(_ => IDLE),
      saves' = 0,
      lostUpdate' = false,
    }
  }

  // The effective not_address mark of a field of a type that is not plain.
  def addrMarked: bool = ADDR_MARKED and not(MARK_ONLY_ON_PLAIN)
  def kpMarked: bool = KP_MARKED and not(MARK_ONLY_ON_PLAIN)

  // settingChanged: a setting value changed in a field that is not marked.
  // note is always marked.
  pure def settingChanged(cur: Stored, addr: int, kp: int, am: bool, km: bool): bool =
    (not(am) and addr != cur.addr) or (not(km) and kp != cur.kp)

  // mergeConnectionValues and secretsForAddress: the secrets of the change,
  // or an empty result (ok false) for a field error. typed is the secret
  // that the owner typed with the settings addr and kp.
  pure def applyRule(cur: Stored, addr: int, kp: int, typedKp: bool, typedTok: bool, typedOpt: bool, clearOpt: bool,
                     am: bool, km: bool, retype: bool, keyNeedsKey: bool): { ok: bool, kpKey: Secret, tok: Secret, opt: Secret } = {
    val typed = { present: true, addr: addr, kp: kp }
    // The merge: the stored secrets, a typed secret over each, then the
    // clear of an optional secret.
    val mKp = if (typedKp) typed else cur.kpKey
    val mTok = if (typedTok) typed else cur.tok
    val mOpt = if (clearOpt) NONE else if (typedOpt) typed else cur.opt
    if (not(retype) or not(settingChanged(cur, addr, kp, am, km)))
      // No setting changed: the merged secrets stay. A new key id needs its
      // secret key.
      if (keyNeedsKey and kp != cur.kp and not(typedKp)) { ok: false, kpKey: NONE, tok: NONE, opt: NONE }
      else { ok: true, kpKey: mKp, tok: mTok, opt: mOpt }
    else
      // A setting changed: only the typed secrets stay. A required secret
      // and a key pair with a key id that are not typed are a field error;
      // an optional secret that is not typed is dropped.
      if (REQUIRED_REFUSED and (not(typedTok) or not(typedKp))) { ok: false, kpKey: NONE, tok: NONE, opt: NONE }
      else { ok: true, kpKey: if (typedKp) typed else NONE, tok: if (typedTok) typed else NONE,
             opt: if (typedOpt) typed else NONE }
  }

  // UpdateConnection up to the transaction: read the connection, merge the
  // change and apply the secret rule (prepareChange). checkClearSecrets
  // refuses a clear of a secret that the change also sets.
  action read(o: str): bool = {
    nondet addr = VALUES.oneOf()
    nondet note = VALUES.oneOf()
    nondet kp = VALUES.oneOf()
    nondet typedKp = Set(true, false).oneOf()
    nondet typedTok = Set(true, false).oneOf()
    nondet typedOpt = Set(true, false).oneOf()
    nondet clearOpt = Set(true, false).oneOf()
    val r = applyRule(stored, addr, kp, typedKp, typedTok, typedOpt, clearOpt, addrMarked, kpMarked,
      RETYPE_AFTER_CHANGE, NEW_KEY_ID_NEEDS_KEY)
    all {
      not(plans.get(o).active),
      saves < MAX_SAVES,
      not(clearOpt and typedOpt),
      r.ok,
      plans' = plans.set(o, { active: true, readVer: stored.ver,
        next: { ver: 0, addr: addr, note: note, kp: kp, kpKey: r.kpKey, tok: r.tok, opt: r.opt } }),
      stored' = stored, saves' = saves, lostUpdate' = lostUpdate,
    }
  }

  // The transaction of UpdateConnection: the version check, then the write
  // of all values (version + 1).
  action save(o: str): bool = {
    val p = plans.get(o)
    val ok = not(VERSION_CHECK) or stored.ver == p.readVer
    all {
      p.active,
      plans' = plans.set(o, IDLE),
      stored' = if (ok) { ...p.next, ver: stored.ver + 1 } else stored,
      saves' = if (ok) saves + 1 else saves,
      lostUpdate' = (lostUpdate or (ok and stored.ver != p.readVer)),
    }
  }

  action step = {
    nondet o = OWNERS.oneOf()
    any { read(o), save(o) }
  }

  // Properties.

  // A stored secret goes to the plugin only with the settings that were
  // stored with it, except a setting of a field that is marked not_address.
  pure def fits(s: Secret, st: Stored, am: bool, km: bool): bool =
    not(s.present) or ((am or s.addr == st.addr) and (km or s.kp == st.kp))
  val secretSentWithItsSettings = all {
    fits(stored.kpKey, stored, addrMarked, kpMarked),
    fits(stored.tok, stored, addrMarked, kpMarked),
    fits(stored.opt, stored, addrMarked, kpMarked),
  }

  // The same with no exception for a mark on a URL or key pair field: a
  // stored secret never goes to an address that a changed setting chose.
  val secretSentWithItsAddress = all {
    fits(stored.kpKey, stored, false, false),
    fits(stored.tok, stored, false, false),
    fits(stored.opt, stored, false, false),
  }

  // A secret key always goes with the key id that was stored with it.
  val keyPairKeepsItsKeyId = not(stored.kpKey.present) or stored.kpKey.kp == stored.kp

  // A required secret is always stored.
  val requiredSecretStored = stored.tok.present and stored.kpKey.present

  // No save writes over a change that it did not read.
  val noLostUpdate = not(lostUpdate)

  // Witnesses.
  val neverAddrChanged = stored.addr == 1
  val neverOptionalDropped = stored.opt.present
  // A change of note alone keeps the first secret.
  val neverMarkedChangeKeepsSecret = not(stored.note == 2 and stored.tok == { present: true, addr: 1, kp: 1 })
  val neverTwoSaves = saves < 2
}

// The code at the commit of this model: the mark counts only on a text or
// choice field (MarkAllowed, notAddress); a field list with the mark on a
// URL or key pair field is refused (validateField), and settingChanged
// ignores the mark there. The model keeps the marks on addr and kp, so it
// checks that they have no effect.
module connection_secret_current {
  import connection_secret(ADDR_MARKED = true, KP_MARKED = true, MARK_ONLY_ON_PLAIN = true,
    RETYPE_AFTER_CHANGE = true, NEW_KEY_ID_NEEDS_KEY = true, VERSION_CHECK = true, REQUIRED_REFUSED = true).*
}

// Mutant: the mark counts on any field, and the plugin marks its URL. A
// change of the address then keeps the secrets.
module connection_secret_mark_on_any_field {
  import connection_secret(ADDR_MARKED = true, KP_MARKED = false, MARK_ONLY_ON_PLAIN = false,
    RETYPE_AFTER_CHANGE = true, NEW_KEY_ID_NEEDS_KEY = true, VERSION_CHECK = true, REQUIRED_REFUSED = true).*
}

// Mutant: a change keeps each stored secret.
module connection_secret_keeps_secret {
  import connection_secret(ADDR_MARKED = false, KP_MARKED = false, MARK_ONLY_ON_PLAIN = false,
    RETYPE_AFTER_CHANGE = false, NEW_KEY_ID_NEEDS_KEY = true, VERSION_CHECK = true, REQUIRED_REFUSED = true).*
}

// Mutant: a new key id with no other change keeps the old secret key. The
// mark counts on the key id too, so no setting counts as changed.
module connection_secret_key_id_keeps_key {
  import connection_secret(ADDR_MARKED = false, KP_MARKED = true, MARK_ONLY_ON_PLAIN = false,
    RETYPE_AFTER_CHANGE = true, NEW_KEY_ID_NEEDS_KEY = false, VERSION_CHECK = true, REQUIRED_REFUSED = true).*
}

// Mutant: the save does not compare the version.
module connection_secret_no_version_check {
  import connection_secret(ADDR_MARKED = false, KP_MARKED = false, MARK_ONLY_ON_PLAIN = false,
    RETYPE_AFTER_CHANGE = true, NEW_KEY_ID_NEEDS_KEY = true, VERSION_CHECK = false, REQUIRED_REFUSED = true).*
}

// Mutant: after a setting change, a required secret that is not typed is
// dropped.
module connection_secret_required_dropped {
  import connection_secret(ADDR_MARKED = false, KP_MARKED = false, MARK_ONLY_ON_PLAIN = false,
    RETYPE_AFTER_CHANGE = true, NEW_KEY_ID_NEEDS_KEY = true, VERSION_CHECK = true, REQUIRED_REFUSED = false).*
}
