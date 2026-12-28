-- The epoch of the sign-in rights of a control panel user, as
-- player_accounts.session_epoch is for the player website. A sign-in reads it
-- with the password hash. A password reset, a password change, a disable and
-- the start of two-factor sign-in raise it, so a sign-in that began before
-- one of them gets no session and no trusted device.
ALTER TABLE control_panel_users
    ADD COLUMN session_epoch INTEGER NOT NULL DEFAULT 0;
