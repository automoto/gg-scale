-- name: GetServerSecretRow :one
SELECT value, value_enc
FROM server_secrets
WHERE name = sqlc.arg(name);

-- name: ListServerSecretNamesWithContent :many
-- Each row that holds a plain value or a sealed copy. A row with an empty or
-- NULL value and no sealed copy holds nothing to seal.
SELECT name
FROM server_secrets
WHERE length(value) > 0 OR value_enc IS NOT NULL
ORDER BY name;

-- name: InsertServerSecret :execrows
-- ON CONFLICT DO NOTHING makes first-boot generation race-safe: concurrent
-- instances all insert, one wins, and everyone reads the winner back.
INSERT INTO server_secrets (name, value)
VALUES (sqlc.arg(name), sqlc.arg(value))
ON CONFLICT (name) DO NOTHING;

-- name: InsertSealedServerSecret :execrows
-- The same race-safe insert for a value sealed under the root key. The plain
-- column stays NULL.
INSERT INTO server_secrets (name, value_enc)
VALUES (sqlc.arg(name), sqlc.arg(value_enc))
ON CONFLICT (name) DO NOTHING;

-- name: SealServerSecret :execrows
-- Seals a plain value and clears it in one statement. It changes the row only
-- if the row is still the row that the caller read. The compare uses a
-- SHA-256 of the plain value, so the plain value is never a parameter that a
-- Postgres log can write.
UPDATE server_secrets
SET value_enc = sqlc.arg(value_enc), value = NULL
WHERE name = sqlc.arg(name)
  AND sha256(value) = sqlc.arg(value_sha256)::bytea
  AND value_enc IS NULL;

-- name: ClearServerSecretValue :execrows
-- Clears a plain value that has a sealed copy. It changes the row only if the
-- sealed copy is still the copy that the caller read and opened.
UPDATE server_secrets
SET value = NULL
WHERE name = sqlc.arg(name)
  AND value_enc = sqlc.arg(value_enc)
  AND value IS NOT NULL;

-- name: ResealServerSecret :execrows
-- Writes a value sealed again under the new root key, and clears a plain
-- value. It changes the row only if the sealed copy is still the copy that
-- the caller read and opened with the previous key.
UPDATE server_secrets
SET value_enc = sqlc.arg(new_value_enc), value = NULL
WHERE name = sqlc.arg(name)
  AND value_enc = sqlc.arg(old_value_enc);
