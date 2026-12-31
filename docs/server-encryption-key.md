# Server encryption key

This guide is for operators. It covers the self-hoster with one host and the
operator with several hosts. It is written for the wiki
([docs.ggscale.com](https://docs.ggscale.com/wiki/Home/)).

## What the server encrypts

The server has one root key: `SERVER_ENC_KEY`, or a file in
`SERVER_ENC_KEY_FILE`. It is 32 bytes, written as 64 hex characters.

- The root key encrypts each row of the `server_secrets` table: the JWT
  signing key, the email verification key, the CSRF key of the control panel,
  the billing and entitlement keys, and the data key. Each value is bound to
  its row name. The plain `value` column is set to `NULL`.
- The data key is 32 random bytes that the server makes one time and keeps in
  `server_secrets`. It encrypts the row data: the TOTP secrets of control
  panel users and player accounts, the Steam Web API keys of projects, and the
  values of plugin fleet configs. The config of an Agones fleet (backend
  `plugin:agones`) has cluster settings and no secrets, so it stays plain.
  The data key never changes. A rotation of the root key does not change the
  data key or the row data (see "What a rotation does not change" below).
- The CSRF token of a control panel session is computed from the session row
  with a server key. No CSRF secret is used from the database.

With `ENV=production`, the server does not start without `SERVER_ENC_KEY`.
Outside production, a server with no key works as before: it keeps its keys in
plain text in `server_secrets`. A key that you set outside production encrypts
in the same way as in production.

## Make a key and keep it safe

Make the key on a trusted machine:

```sh
(umask 077; openssl rand -hex 32 > server_enc_key)
```

Give it to the server as `SERVER_ENC_KEY_FILE=/run/secrets/server_enc_key`,
or as the value of `SERVER_ENC_KEY`.

- Keep the key in a secret store or a password manager, apart from the
  database backups. A backup and the key together give all secrets.
- If you lose the key, you lose the data. The server cannot open
  `server_secrets` or the row data. Users with two-factor sign-in cannot sign
  in, Steam sign-in fails, and plugin fleets cannot allocate servers.
- The root key must differ from `TWO_FACTOR_ENC_KEY`, `CREDENTIAL_ENC_KEY`,
  and `SERVER_ENC_KEY_PREVIOUS`. The server refuses equal keys.

## Upgrade to this release

This release needs a full stop. A rolling upgrade is not supported. Rollback is
not supported: the only way back is a restore of the database backup, with the
old release.

1. Back up the database.
2. Set `SERVER_ENC_KEY` (or `SERVER_ENC_KEY_FILE`) on every host. Use the same
   key on every host.
3. Keep `TWO_FACTOR_ENC_KEY` and `CREDENTIAL_ENC_KEY` set, if you set them
   before.
4. Stop all hosts of the old release.
5. Check the role of `DB_MIGRATE_URL` (see "The migration role" below). In
   this query, one of the two values must be `t`:

   ```sql
   SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = '<migration role>';
   ```

6. As the migration role, list the rows of `server_secrets`:

   ```sql
   SELECT name, value IS NOT NULL AS plain FROM server_secrets ORDER BY name;
   ```

   The previous release (v0.12.0) writes only these rows:
   `billing_handoff_key`, `credential_enc_key`,
   `email_verify_signing_key_v1`, `entitlement_api_token`,
   `jwt_signing_key`, and `two_factor_enc_key`. If this release already ran
   with no key, `control_panel_csrf_key` can be there too. The server did not
   write any other row with a plain value. Find out who wrote it, then delete
   it as the migration role before the start (see "Rows that the server did
   not write" below).
7. Turn off the Postgres logs that hold statement arguments for the first
   start (see "Postgres logs during the first start" below).
8. Start the new release. The first host applies the migrations and converts
   the secrets before it serves requests. Then start the other hosts.

A self-hoster with one host sets the key and restarts the server.

The first start writes a key check row, makes the data key, encrypts each
`server_secrets` row and clears its plain value, then encrypts the row data
again under the data key. Each write compares a SHA-256 of the bytes that it
read, so a value that a request wrote during the conversion is kept. The time
of this step grows with the number of TOTP secrets, Steam keys, and fleet
config values. It converts
`SECRET_CONVERSION_BATCH_SIZE` rows (default 500) in each transaction and logs
its progress.

At the end of the conversion, the start logs `secret conversion: table done`
one time for each table: `control_panel_user_totp`, `player_account_totp`,
`projects`, and `fleets`. The field `table` names the table, and the field
`converted` gives the number of rows that this start converted. If some rows
do not convert, the report comes after these lines (see "Rows that do not
convert" below).

### An old host that still runs

An old host that you did not stop cannot start again: the migration refuses a
release that does not know the new schema. While it runs, it cannot open the
converted rows:

- Two-factor sign-in fails on the old host.
- Steam sign-in on the old host sends a value that Valve refuses.
- A plugin fleet on the old host gives the encrypted text to the plugin in
  place of the config value.
- A control panel form that one release made fails with a CSRF error on the
  other release. The old host still checks its own tokens. It never accepts a
  form with no token.

The old host also writes values in the old format: a new two-factor setup, a
new Steam key, a new fleet config. The new hosts cannot use these values until
the next start of a new host converts them.

When a user renames or edits a plugin fleet on the old host, the old host
encrypts the encrypted text again as if it were the value. The next start of a
new host finds the value inside and keeps it, so the config is repaired. Until
that start, an allocation on that fleet fails on a new host, and on the old
host the plugin gets the encrypted text in place of the value.

So the full stop is still necessary. Stop the old host as soon as you can.

### The legacy keys

`TWO_FACTOR_ENC_KEY` and `CREDENTIAL_ENC_KEY` only decrypt now. The conversion
needs them to open the rows that the old release wrote. They must stay set
while a start reports rows that do not convert.

Remove the two settings when both of these are true:

- The log of the last start has a `table done` line for each of the four
  tables, and no report of rows that do not convert. A start with
  `SECRET_CONVERSION_SKIP_UNREADABLE=true` that logs skipped rows does not
  count.
- No host of the previous release runs. Such a host still writes values in
  the old format.

Then remove `TWO_FACTOR_ENC_KEY` and `CREDENTIAL_ENC_KEY` from each host and
restart. Do this soon. A value in the old format is not bound to its row.
While the legacy keys are set, a person who can write to the database can
copy such a value from an old backup into another row, for
example the TOTP secret of one user into the row of another user. The next
start then encrypts it under the data key for that row. Without the legacy
keys, the next start cannot open that value. It stops and lists the row in the
report of rows that do not convert. It never reads the value as plain text.

If an old release kept the legacy keys as rows of `server_secrets`
(`two_factor_enc_key`, `credential_enc_key`), these rows stay and are
encrypted under the root key. The start still uses them to open values in the
old format. For such a deployment, a value in the old format can still be
moved to another row after you remove the two settings. This release has no
step that removes these rows.

### Rows that the server did not write

The first start with a key encrypts each plain row of `server_secrets` and
uses it. A row that the previous release did not write came from someone who
could write to the database. If it stays, the start does this with it:

- `data_enc_key` with a plain value: the start stops (see "A plain data key
  row" below). This release never writes this row as plain text.
- `server_enc_key_check` or `server_secrets_converted` with a plain value:
  the start stops with `the row exists but has no value`.
- `control_panel_csrf_key` with a plain value: the start takes it as the CSRF
  key. This is correct when this release ran before with no key. If it did
  not, delete the row. The server then makes a new key.
- Any other name: the start encrypts the value and keeps it. No part of the
  server reads it.

Delete such a row as the owner of the table, normally the migration role
(see "The rights of the server role on server_secrets"). The server role
cannot delete rows of this table.

```sql
DELETE FROM server_secrets WHERE name = '<row>';
```

### Postgres logs during the first start

Turn off the Postgres logs that write statement arguments for the first start
with a key: set `log_parameter_max_length = 0` and
`log_parameter_max_length_on_error = 0`, or set `log_statement` to `none` or
`ddl`, and turn off `log_min_duration_statement` and `auto_explain`. Turn them
on again after the start.

The statements of the conversion send no plain value as an argument: they
compare a SHA-256 of the value that they read. But they send the new values,
and a log line of a failed statement can hold any argument. Postgres keeps its
logs outside the database, and they are not encrypted.

## The migration role

Set `DB_MIGRATE_URL` to a role that is a superuser or has `BYPASSRLS`. The
conversion lists the projects and fleets of all tenants with a database
function that runs as that role. Without one of these attributes, row level
security hides those rows.

If the role has neither attribute, the migration stops with this error, and
nothing is changed:

```text
the role <role> that runs the migrations is not a superuser and has no BYPASSRLS; nothing was changed. A superuser must run: ALTER ROLE <role> BYPASSRLS; then run "ggscale-server migrate force 92" and start again
```

To recover, run this as a superuser:

```sql
ALTER ROLE <role> BYPASSRLS;
```

Then mark the failed migration as not applied, and start the server again:

```sh
ggscale-server migrate force 92
```

The start does the same check on the owner of the conversion function, for
example after a change of the role. Then the start stops with this error,
after it encrypted the `server_secrets` rows and before it changes any row
data:

```text
secret conversion: the role <role> that owns secret_conversion_tenants (the role of the migrations) is not a superuser and has no BYPASSRLS, so row level security hides the projects and fleets that must be converted; no row data was written. A superuser must run: ALTER ROLE <role> BYPASSRLS; then start again
```

Here you do not need `migrate force`. Run the `ALTER ROLE` command and start
again.

### The rights of the server role on server_secrets

The server role (`ggscale_app`) can read each row of `server_secrets` and
insert a new row. It cannot delete a row. A row level security policy lets it
change a row only to an encrypted copy with no plain value. So a writer with
the rights of `ggscale_app` cannot write a plain value of its choice (for
example a new JWT signing key on a database with no root key), and it cannot
clear both copies of a row.

The policy binds the role `ggscale_app`. It does not bind a login that can
leave that role with `RESET ROLE`, for example the superuser login of a
development setup. In production the start refuses a server login that can
take the role of the table owner.

Run the repair statements of this guide (`DELETE`, `INSERT`, `UPDATE` on
`server_secrets`) as the owner of the table, which is the role that ran the
migrations (`DB_MIGRATE_URL`) in a normal setup, or as a superuser. The
policy does not bind these roles. A role that has `BYPASSRLS` and no rights
on the table gets `permission denied`.

A role that is not the owner, is not `ggscale_app` or a member of it, and has
no `BYPASSRLS` reads no row of `server_secrets`. A backup or read-only role of
that kind needs `BYPASSRLS`, or run the backup as the owner. Without it,
`pg_dump` stops with an error on this table.

## Rows that do not convert

A row that no key opens cannot be converted. The old release could not use it
either: for example a value under a legacy key that is lost. The start converts
every other row. Then it stops and logs one error for each table, with:

- the table and the count of rows,
- the first 20 row IDs,
- the causes, for example `message authentication failed` or `the value is not
  a sealed frame`,
- the setting to check: `TWO_FACTOR_ENC_KEY` for `control_panel_user_totp` and
  `player_account_totp`, `CREDENTIAL_ENC_KEY` for `projects` and `fleets`.

The report never holds a value or text that a tenant typed.

First check the legacy key settings. They must be the same keys that the old
release used. To see a row, run these queries as the migration role
(`DB_MIGRATE_URL`). Row level security hides projects and fleets from the
server role.

```sql
SELECT control_panel_user_id, created_at FROM control_panel_user_totp WHERE control_panel_user_id IN (<ids>);
SELECT player_account_id, created_at FROM player_account_totp WHERE player_account_id IN (<ids>);
SELECT id, tenant_id, name FROM projects WHERE id IN (<ids>);
SELECT id, tenant_id, name, backend FROM fleets WHERE id IN (<ids>);
```

A plugin fleet config value from an old release that starts with the text
`ggseal1:` is one known case. A tenant could type such a value before the
values were encrypted.

A plugin fleet config value that starts with `ggseal2:` is the other known
case. Releases before v0.9.91 kept plugin fleet config values as plain text,
so a tenant could type such a value. If the same fleet also has a value to
convert, the report of rows that do not convert lists the fleet. Set
`SECRET_CONVERSION_SKIP_UNREADABLE=true`, or correct the row. If this is the
only value of the fleet, the start does not list it. Then an allocation on
that fleet, or a save that keeps the stored value, fails with "A saved plugin
config value cannot be opened" until the tenant enters the config again.

These two cases do not apply to an Agones fleet (backend `plugin:agones`). Its
config stays plain, so the start never lists it. If one of its values starts
with `ggseal1:` or `ggseal2:`, an allocation on that fleet, or a save that
keeps the stored value, fails with the same message until the tenant enters
the config again.

If the rows cannot be opened, set `SECRET_CONVERSION_SKIP_UNREADABLE=true`. The
start then leaves these rows as they are, logs a warning with the count and the
IDs at each start, and serves requests. The feature of a skipped row fails
until someone enters the value again: the user sets up two-factor sign-in
again, the tenant enters the Steam key or the plugin config again. A skipped
row never gives a plain value, and the server never sends its bytes to a third
party.

The setting never skips a `server_secrets` row. A `server_secrets` row that the
root key does not open always stops the start.

## Backups

A backup that you make after the conversion gives no usable secret without the
root key.

A backup from before the conversion still holds the plain keys. If the old
release kept `two_factor_enc_key` or `credential_enc_key` in the database,
that backup also opens the TOTP secrets and Steam keys, and the TOTP secrets
are still in use. The same is true for each WAL archive from before the
conversion. Delete these backups and archives, or protect them as you protect
the root key. Only a new two-factor setup changes a TOTP secret. The server
does not force users to do this.

The database can keep the cleared plain values in its files for some time:

- The old row versions stay in the table file of `server_secrets` until a
  vacuum removes them. The table is small, so autovacuum can take a long time
  to run on it.
- The conversion also leaves the old values in old row versions of
  `projects` (plain or legacy Steam keys), `fleets` (plain or legacy fleet
  config values), `control_panel_user_totp`, and `player_account_totp`
  (legacy TOTP secrets).
- The WAL files keep the old values until Postgres recycles them.

After the first start of this release, run this as the owner of the tables,
or as a superuser:

```sql
VACUUM server_secrets, projects, fleets, control_panel_user_totp, player_account_totp;
```

A test on Postgres 17 showed that the plain value was in the table file after
the `UPDATE`, and that `VACUUM` removed it from the page. `VACUUM FULL
server_secrets` also removes it: it writes the table to a new file and deletes
the old file. `VACUUM FULL` locks the table, but `server_secrets` is small. On
the other tables, plain `VACUUM` is enough and does not block requests. Then
make a new base backup, so that your point-in-time recovery does not need the
old WAL.

## Rotate the root key

A rotation takes two deploys. Every host must have the same pair of keys: the
same new key and the same previous key. If two hosts have crossed keys (host A
has new key X and previous key Y, host B has new key Y and previous key X),
each start encrypts the rows again under its own new key. Each host still
opens every row while it has both keys. But the rows can end under both keys,
and the log line about the previous key (below) can tell a host to remove a
key that a row still needs. That host then cannot start.

### Deploy 1: a full stop

1. Make a new key.
2. Stop all hosts.
3. On every host, set the new key as `SERVER_ENC_KEY` and the old key as
   `SERVER_ENC_KEY_PREVIOUS`. Use the same new key on every host.
4. Start the hosts.

The first start encrypts each `server_secrets` row again under the new key and
logs the count. The row data does not change. Each write compares the bytes
that it read. If two hosts have different new keys, the first host that writes
wins, and the second host stops with an error before it changes any other row.
The store then opens with the key of the first host.

A host that has only the old key cannot start after deploy 1.

When each row opens with the new key, the start logs
`server secrets: SERVER_ENC_KEY_PREVIOUS opens no row now; remove it at the next deploy`.
The server logs this line only while `SERVER_ENC_KEY_PREVIOUS` is set, so only
in deploy 1. Start deploy 2 only after each host logged this line.

### Deploy 2: host by host

Remove `SERVER_ENC_KEY_PREVIOUS` from each host. You do not need to stop all
hosts.

If a start stops with this error after you removed the previous key, put the
previous key back and start again:

```text
server secrets: row <row>: SERVER_ENC_KEY and SERVER_ENC_KEY_PREVIOUS do not open the row
```

That start encrypts the rest of the rows under the new key. Then remove the
previous key again.

### Old backups

Keep the old root key as long as you keep a backup or a WAL archive from
before the rotation. In such a backup, the `server_secrets` rows, the data key
included, are encrypted under the old key. To restore it, set the old key as
`SERVER_ENC_KEY`. Or set the new key as `SERVER_ENC_KEY` and the old key as
`SERVER_ENC_KEY_PREVIOUS`: the first start then rotates again. If you destroy
the old key, you cannot open these backups.

### What a rotation does not change

A rotation of the root key does not change the data key. It encrypts the same
data key again under the new root key, and the row data stays as it is. The
other `server_secrets` values, for example the JWT signing key, do not change
either.

If the root key leaked together with a copy of the database, rotate the root
key. Also have each user set up two-factor sign-in again, and have tenants
enter their Steam keys and plugin config values again. The old root key opens
the data key in that copy, and the data key opens the row data in it.

## Start errors

### No key, and the database has encrypted rows

The start stops with `the row is sealed under a root key and SERVER_ENC_KEY is
not set`. Set the key. Do not delete the rows: the server would make new keys,
and the row data under the data key would be lost.

### The key does not open the database

The start stops with `SERVER_ENC_KEY does not open this database: it was
sealed under another root key`. Use the key of the last start, or give that key
as `SERVER_ENC_KEY_PREVIOUS` for a rotation.

### A plain row after the conversion

After the first conversion, a `server_secrets` row with a plain value and no
encrypted copy stops the start. (A plain `data_enc_key` row stops each start
with a root key, also the first one: see "A plain data key row" below.) Only
a writer outside this release makes such a row: for example a manual insert,
or a host of the previous release whose start ran at the same time as the
migration. The error names the row and says that an operator must remove or
correct it by hand. Find where it came from. If you do not trust the value,
delete the row as the owner of the table (the server role cannot delete rows
of this table). The next start makes a new value:

```sql
DELETE FROM server_secrets WHERE name = '<row>' AND value_enc IS NULL;
```

Never delete the `data_enc_key` row when it has an encrypted copy, because the
row data would be lost. A new JWT signing key ends the sessions of all
players. A new CSRF key makes open control panel forms fail one time.

### A plain data key row

The server makes the data key and encrypts it in the same statement, so a
plain `data_enc_key` row always comes from outside the server. If the server
used it, each TOTP secret, Steam key, and fleet config value would be
encrypted under a key that the writer knows. The start stops before it
encrypts any other row. In both cases below, find out who could write to the
database, and change that password.

Before the first conversion (no `server_secrets_converted` row), the error is:

```text
server secrets: row data_enc_key: the server never writes this row plain, so a writer outside the server chose this key: find out who wrote it, then delete the row as the migration role before the next start
```

No value is encrypted under a data key yet. Delete the row as the owner of
the table (see "The rights of the server role on server_secrets"). The next
start makes a new data key:

```sql
DELETE FROM server_secrets WHERE name = 'data_enc_key' AND value_enc IS NULL;
```

After the conversion, the error is:

```text
server secrets: row data_enc_key: the server never writes this row plain, so a writer outside the server chose this key: find out who wrote it, then restore the row from a backup as the migration role: the conversion marker exists, and a new data key would leave each sealed value unreadable
```

Someone replaced the encrypted data key. Do not delete the row: the next start
would then stop with the error of a missing data key row. Put the encrypted
copy from a backup back into the row, as in "Restore the data key row from a
backup" below. In step 3, write the row with this statement:

```sql
UPDATE server_secrets AS s SET value = NULL, value_enc = r.value_enc
FROM restored AS r WHERE s.name = r.name AND s.name = 'data_enc_key';
```

A row with a plain value and an encrypted copy does not stop the start: the
encrypted copy wins, and the start clears the plain value.

### The data key row is missing

The start stops with this error:

```text
server secrets: row data_enc_key: restore the row from a backup: the conversion marker exists and the data key row does not, and a new data key would leave each sealed value unreadable
```

The first start makes the data key before it writes the conversion marker
(`server_secrets_converted`). So a marker with no data key row means that the
row was lost after the conversion, for example by a manual delete or a restore
of part of the table. The server does not make a new data key here, because
no TOTP secret, Steam key, or fleet config value would open with it.

Do not delete the conversion marker row (`server_secrets_converted`) to get
past this error. Without the marker, the next start makes a new data key. The
start does not convert values that are already in the data format, so each
TOTP secret, Steam key, and fleet config value that was encrypted under the
lost key stays unreadable. Delete a marker row only before the first start
with a key, when "Rows that the server did not write" tells you to.

Restore the row as in "Restore the data key row from a backup" below. In
step 3, write the row with this statement:

```sql
INSERT INTO server_secrets (name, value_enc)
SELECT name, value_enc FROM restored WHERE name = 'data_enc_key';
```

### Restore the data key row from a backup

Use the most recent backup from after the first start with a key. Its root
key must be one that `SERVER_ENC_KEY` or `SERVER_ENC_KEY_PREVIOUS` opens. Run
steps 1 and 2 as a superuser, and step 3 as the owner of `server_secrets` or
as a superuser. The encrypted copy goes through a file, so it is not on a
command line or in the shell history.

1. Restore the backup (a custom format dump of `pg_dump -Fc`) into a scratch
   database:

   ```sh
   createdb ggscale_restore
   pg_restore -d ggscale_restore <backup file>
   ```

2. Copy the row out of the scratch database into a file:

   ```sh
   psql -d ggscale_restore -v ON_ERROR_STOP=1 -c "\copy (SELECT name, value_enc FROM server_secrets WHERE name = 'data_enc_key') TO 'data_enc_key.csv' WITH (FORMAT csv)"
   ```

3. Connect to the live database, load the file into a temporary table, and
   write the row with the statement of your case (above):

   ```sql
   CREATE TEMP TABLE restored (name text, value_enc bytea);
   \copy restored FROM 'data_enc_key.csv' WITH (FORMAT csv)
   ```

4. Start the server. Then delete `data_enc_key.csv` and drop the scratch
   database (`dropdb ggscale_restore`). The file holds only the encrypted
   copy, which opens only with the root key, but do not keep it.

The test `TestGuide_should_restore_the_data_key_row_from_a_backup` runs these
steps. It runs step 3 as a table owner that is not a superuser.
