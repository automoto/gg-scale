-- Stores the kind of every player from before 0067 (see the rule there).
-- Reads already use the same rule for a row with no stored kind, so this
-- changes no answer; it makes the stored value the lasting record. It takes
-- row locks only: sign-in and reads continue while it runs.
SET LOCAL row_security = off;

UPDATE project_players
SET identity_kind = player_identity_kind_from_history(tenant_id, id, external_id)
WHERE identity_kind IS NULL;

ALTER TABLE project_players
    VALIDATE CONSTRAINT project_players_identity_kind_check;
