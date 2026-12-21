-- A verify of an address in a game, in a release before this one, gave the
-- player account of the address a copy of the password hash of the game
-- player. The game client knows that password, so it could sign in to the
-- player website as the person. A game verify now makes a player account with
-- no password.
--
-- This clears the password of each player account that still has such a
-- copy. No other write puts the hash of a game player on a player account,
-- and a password set on the player website has its own salt, so it never
-- equals the hash of a game player. The person sets a new password with the
-- forgot-password mail. The epoch bump ends the sessions of the account on
-- the player website.
--
-- An account whose game player changed its password after the copy keeps the
-- copy: no row records it.
UPDATE player_accounts a
SET password_hash = NULL,
    session_epoch = a.session_epoch + 1,
    updated_at = now()
WHERE a.password_hash IS NOT NULL
  AND EXISTS (
      SELECT 1
      FROM project_players p
      WHERE p.email = a.email
        AND p.password_hash = a.password_hash
  );
