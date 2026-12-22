-- A verify of an address in a game, in a release before this one, gave the
-- player account of the address a copy of the password hash of the game
-- player. The game client knows that password, so it could sign in to the
-- player website as the person. A game verify now makes a player account with
-- no password.
--
-- This clears the password of each player account whose hash is still the
-- hash of a game player. A bcrypt hash has a random salt, so two equal hashes
-- are a copy. No write copies the hash of a player account to a game player,
-- and a password set on the player website has its own salt, so it stays. The
-- match does not use the address: a player keeps its hash when it changes its
-- email. The person sets a new password with the forgot-password mail. The
-- epoch bump ends the sessions of the account on the player website.
--
-- An account keeps the copy when its game player changed its password or was
-- purged after the copy: no row records it.
--
-- row_security = off: the UPDATE must see the players of every tenant. The
-- migration role either may bypass RLS, or the migration fails loudly; it
-- never clears nothing in silence.
SET LOCAL row_security = off;

UPDATE player_accounts a
SET password_hash = NULL,
    session_epoch = a.session_epoch + 1,
    updated_at = now()
WHERE a.password_hash IS NOT NULL
  AND EXISTS (
      SELECT 1
      FROM project_players p
      WHERE p.password_hash = a.password_hash
  );
