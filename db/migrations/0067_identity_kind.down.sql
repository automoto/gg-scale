DROP FUNCTION player_identity_kind_from_history(BIGINT, BIGINT, TEXT);

ALTER TABLE project_players
    DROP COLUMN identity_kind;
