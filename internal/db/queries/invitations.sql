-- Control panel team invitations (operator-side: platform / tenant admins).

-- name: CreateControlPanelInvitation :one
INSERT INTO control_panel_invitations (
    email, tenant_id, role, code_hash, expires_at, invited_by_user_id
)
VALUES (
    sqlc.arg(email),
    sqlc.narg(tenant_id)::bigint,
    sqlc.arg(role),
    sqlc.arg(code_hash),
    sqlc.arg(expires_at),
    sqlc.arg(invited_by_user_id)
)
RETURNING id, created_at, expires_at;

-- name: EndExpiredControlPanelInvitation :exec
-- An expired invite is still open for the unique index on open invites, so it
-- would block a new invite to the address.
UPDATE control_panel_invitations
SET revoked_at = sqlc.arg(now)
WHERE email = sqlc.arg(email)
  AND COALESCE(tenant_id, 0) = COALESCE(sqlc.narg(tenant_id)::bigint, 0)
  AND accepted_at IS NULL
  AND revoked_at IS NULL
  AND expires_at <= sqlc.arg(now);

-- name: GetControlPanelInvitationByCodeHash :one
SELECT
    i.id,
    i.email::text AS email,
    i.tenant_id,
    i.role,
    i.expires_at,
    i.accepted_at,
    i.revoked_at,
    i.invited_by_user_id,
    i.created_at,
    t.name AS tenant_name
FROM control_panel_invitations i
LEFT JOIN tenants t ON t.id = i.tenant_id
WHERE i.code_hash = sqlc.arg(code_hash)
  AND i.accepted_at IS NULL
  AND i.revoked_at IS NULL;

-- name: GetControlPanelInvitationByID :one
SELECT
    id,
    email::text AS email,
    tenant_id,
    role,
    expires_at,
    accepted_at,
    revoked_at,
    invited_by_user_id,
    created_at
FROM control_panel_invitations
WHERE id = sqlc.arg(id);

-- name: ListControlPanelInvitationsForTenant :many
SELECT
    id,
    email::text AS email,
    role,
    expires_at,
    invited_by_user_id,
    created_at
FROM control_panel_invitations
WHERE tenant_id = sqlc.arg(tenant_id)
  AND accepted_at IS NULL
  AND revoked_at IS NULL
ORDER BY created_at DESC;

-- name: ListPlatformAdminInvitations :many
SELECT
    id,
    email::text AS email,
    role,
    expires_at,
    invited_by_user_id,
    created_at
FROM control_panel_invitations
WHERE tenant_id IS NULL
  AND accepted_at IS NULL
  AND revoked_at IS NULL
ORDER BY created_at DESC;

-- name: MarkControlPanelInvitationAccepted :execrows
UPDATE control_panel_invitations
SET accepted_at = now()
WHERE id = sqlc.arg(id)
  AND accepted_at IS NULL
  AND revoked_at IS NULL;

-- name: RevokeControlPanelInvitation :execrows
-- Runs under the RLS-bypassing bootstrap role, so scope to the tenant in SQL
-- rather than relying solely on the caller's precheck.
UPDATE control_panel_invitations
SET revoked_at = now()
WHERE id = sqlc.arg(id)
  AND tenant_id = sqlc.arg(tenant_id)
  AND accepted_at IS NULL
  AND revoked_at IS NULL;

-- name: RevokePlatformAdminInvitation :execrows
UPDATE control_panel_invitations
SET revoked_at = now()
WHERE id = sqlc.arg(id)
  AND tenant_id IS NULL
  AND accepted_at IS NULL
  AND revoked_at IS NULL;

-- name: ListControlPanelMembersForTenant :many
SELECT
    m.id AS membership_id,
    u.id AS user_id,
    u.email::text AS email,
    m.role,
    u.is_platform_admin,
    u.last_login_at,
    m.created_at
FROM control_panel_memberships m
JOIN control_panel_users u ON u.id = m.control_panel_user_id
WHERE m.tenant_id = sqlc.arg(tenant_id)
ORDER BY m.created_at ASC;

-- name: ListPlatformAdmins :many
SELECT
    id AS user_id,
    email::text AS email,
    last_login_at,
    created_at
FROM control_panel_users
WHERE is_platform_admin = true
ORDER BY created_at ASC;

-- name: DeleteControlPanelMembershipUnlessSelf :execrows
-- Removes a membership row but refuses to delete the actor's own row. The
-- previous approach loaded every member to do this check client-side; this
-- predicate folds it into one statement.
DELETE FROM control_panel_memberships
WHERE id = sqlc.arg(id)
  AND tenant_id = sqlc.arg(tenant_id)
  AND control_panel_user_id <> sqlc.arg(actor_user_id);


-- name: CreateControlPanelMembership :one
INSERT INTO control_panel_memberships (control_panel_user_id, tenant_id, role)
VALUES (sqlc.arg(control_panel_user_id), sqlc.arg(tenant_id), sqlc.arg(role))
ON CONFLICT (control_panel_user_id, tenant_id) DO UPDATE
    SET role = EXCLUDED.role
RETURNING id;

-- name: PromoteControlPanelUserToPlatformAdmin :execrows
-- 0 rows: a disable committed after the caller read the user.
UPDATE control_panel_users
SET is_platform_admin = true
WHERE id = sqlc.arg(id)
  AND disabled_at IS NULL;

-- Player invitations.

-- name: CreatePlayerInvitation :one
-- project_player_id is set only for admin "link player" invites, which bind the
-- proven email onto that existing row on accept; NULL keeps find-or-create-by-email.
INSERT INTO player_invitations (
    tenant_id, project_id, email, code_hash, expires_at, invited_by_user_id, project_player_id
)
VALUES (
    current_setting('app.tenant_id', true)::bigint,
    sqlc.arg(project_id),
    sqlc.arg(email),
    sqlc.arg(code_hash),
    sqlc.arg(expires_at),
    sqlc.arg(invited_by_user_id),
    sqlc.narg(project_player_id)
)
RETURNING id, email::text AS email, created_at, expires_at;

-- name: MarkPlayerInvitationAccepted :execrows
UPDATE player_invitations
SET accepted_at = now()
WHERE id = sqlc.arg(id)
  AND accepted_at IS NULL
  AND revoked_at IS NULL;

-- name: EndExpiredPlayerInvitation :exec
-- An expired invite is still open for the unique index on open invites, so it
-- would block a new invite to the address.
UPDATE player_invitations
SET revoked_at = sqlc.arg(now)
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND email = sqlc.arg(email)
  AND accepted_at IS NULL
  AND revoked_at IS NULL
  AND expires_at <= sqlc.arg(now);

-- name: RevokeSupersededPlayerInvitations :exec
-- Link-player resend path: clear any open invite that would collide with the
-- fresh one before it is inserted — either a prior invite for the same target
-- row, or any open invite (targeted or plain) to the same (project_id, email).
-- The open-invite unique index is keyed on (project_id, email) alone, so a
-- pre-existing plain invite to the same address must be superseded too or the
-- insert 409s.
UPDATE player_invitations
SET revoked_at = now()
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND accepted_at IS NULL
  AND revoked_at IS NULL
  AND (project_player_id = sqlc.arg(project_player_id) OR email = sqlc.arg(email));

-- name: ListOpenInvitationTargetsForProject :many
-- Target player IDs of open, unexpired invitations, for the "invite pending"
-- list badge. Expired-but-unswept invites are excluded so the badge matches
-- what the accept flow would actually honor.
SELECT project_player_id
FROM player_invitations
WHERE tenant_id = current_setting('app.tenant_id', true)::bigint
  AND project_id = sqlc.arg(project_id)
  AND project_player_id IS NOT NULL
  AND accepted_at IS NULL
  AND revoked_at IS NULL
  AND expires_at > now();

-- Project → tenant lookup (privileged; used by the player UI which knows
-- the project from the URL but has no tenant context yet).

-- name: GetProjectTenant :one
SELECT id, tenant_id, name
FROM projects
WHERE id = sqlc.arg(id)
  AND deleted_at IS NULL;

-- name: SetPlayerDisabled :exec
UPDATE project_players
SET disabled_at = $2
WHERE id = $1;

-- name: PlayerInviteLookup :one
-- Privileged (SECURITY DEFINER) lookup used by the player invite-accept
-- page. Returns the tenant_id so the caller can SET app.tenant_id and
-- continue under normal RLS enforcement.
--
-- The per-column casts give sqlc concrete types: it cannot introspect
-- SECURITY DEFINER table functions, so it would otherwise fall back to
-- interface{} for every column.
SELECT
    (lookup.id)::bigint           AS id,
    (lookup.tenant_id)::bigint    AS tenant_id,
    (lookup.project_id)::bigint   AS project_id,
    (lookup.email)::text          AS email,
    (lookup.expires_at)::timestamptz AS expires_at,
    (lookup.project_name)::text   AS project_name,
    -- COALESCE to a 0 sentinel: the ::bigint cast makes sqlc treat the column
    -- as NOT NULL, but it is NULL for non-targeted invites. Player IDs are
    -- always >= 1, so 0 unambiguously means "no target row".
    COALESCE(lookup.project_player_id, 0)::bigint AS project_player_id
FROM player_invite_lookup(sqlc.arg(code_hash))
    AS lookup(id, tenant_id, project_id, email, expires_at, project_name, project_player_id);
