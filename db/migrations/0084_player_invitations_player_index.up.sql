-- Deleting a player deletes the invites to that player. The other index on the
-- column has only open invites, so the delete cannot use it.
-- One statement: CONCURRENTLY cannot run inside a transaction (see 0021).
CREATE INDEX CONCURRENTLY IF NOT EXISTS player_invitations_player_ref_idx
    ON player_invitations (project_player_id) WHERE project_player_id IS NOT NULL;
