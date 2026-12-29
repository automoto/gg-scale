package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/auditlog"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/webutil"
)

// Identity prefixes a Steam link may replace: generated ids from anonymous
// (anon_) and email signup (user_) flows. Developer-keyed custom-token
// identities and existing platform identities are never overwritten.
const (
	anonExternalIDPrefix  = "anon_"
	emailExternalIDPrefix = "user_"
	steamExternalIDPrefix = "steam:"
)

// Who made the external_id of a player (project_players.identity_kind). The
// owner checks read it; the text of the id cannot say it, because a custom
// token chooses its id freely.
const (
	identityGenerated = "generated" // anonymous sign-in, email signup, invite accept
	identitySteam     = "steam"
	identityCustom    = "custom"
)

// generatedIDHexLen is the hex length of an id from webutil.RandomHex(prefix, 16).
const generatedIDHexLen = 32

// reservedIdentityID: the id is in the space of the identities that the
// server or Steam makes (steam:..., or the exact generated form). A custom
// token makes no new player with such an id. The kind of a player never
// comes from this text; the rule only keeps the id spaces apart.
func reservedIdentityID(externalID string) bool {
	if strings.HasPrefix(externalID, steamExternalIDPrefix) {
		return true
	}
	for _, prefix := range []string{anonExternalIDPrefix, emailExternalIDPrefix} {
		rest, ok := strings.CutPrefix(externalID, prefix)
		if ok && len(rest) == generatedIDHexLen && strings.Trim(rest, "0123456789abcdef") == "" {
			return true
		}
	}
	return false
}

var errIdentityChanged = errors.New("auth link: identity changed concurrently")

type linkEmailRequest struct {
	Email    string `json:"email,omitempty" example:"player@example.com"`
	Password string `json:"password,omitempty" example:"correct-horse-battery-staple"`
}

type linkEmailInput struct {
	Body linkEmailRequest
}

type linkSteamRequest struct {
	Ticket   string `json:"ticket" minLength:"20" maxLength:"8192" pattern:"^[0-9a-fA-F]+$" example:"14000000048bcd42aabbccdd"`
	Password string `json:"password,omitempty" maxLength:"72" doc:"The current password of the player. Necessary when the player has one."`
}

type linkSteamInput struct {
	Body linkSteamRequest
}

// registerAuthLinkRoutes registers the two link operations. The email link
// can mail a code, so it goes on codeMail, the API of the group that also has
// the code-mail limit.
func registerAuthLinkRoutes(api, codeMail huma.API, d Deps) {
	huma.Register(codeMail, huma.Operation{
		OperationID: "linkEmail",
		Method:      http.MethodPost,
		Path:        "/v1/auth/link",
		Summary:     "Attach email + password sign-in to the calling player",
		Description: "The in-client upgrade path for anonymous players: the player id " +
			"and every save, score, and friend stay untouched. A verification code " +
			"is emailed and nothing else changes. POST /v1/auth/verify with the " +
			"code, the password and this player's X-Session-Token then sets the " +
			"email and the password. When the address has no GG Scale player " +
			"account, the verify makes one and links the player to it, and " +
			"display names and friends then work. When a player account exists " +
			"for the address, the player is not linked: an invite from the " +
			"studio links it. A player that has an email, " +
			"a password or an account is a 409, and so is an email another " +
			"player in the project has.",
		Tags:          []string{"Authentication"},
		Security:      playerSecurity,
		DefaultStatus: http.StatusAccepted,
	}, authLinkEmail(d))

	huma.Register(api, huma.Operation{
		OperationID: "linkSteam",
		Method:      http.MethodPost,
		Path:        "/v1/auth/link/steam",
		Summary:     "Attach a Steam identity to the calling player",
		Description: "Verifies a Steamworks session ticket (see POST /v1/auth/steam) " +
			"and replaces the caller's generated identity with the Steam identity, " +
			"so later native Steam sign-ins resolve to this player with all data " +
			"intact. Only anonymous or email-signup identities can link; a Steam " +
			"identity another player holds, or a developer-keyed custom-token " +
			"identity, is a 409. A Steam identity is a way to sign in, so a " +
			"session alone does not add one to a player that has an owner: a " +
			"player that has a password sends it as password (400 when absent, " +
			"403 when wrong), and a player with an email or a linked account " +
			"and no password gets 409.",
		Tags:          []string{"Authentication"},
		Security:      playerSecurity,
		DefaultStatus: http.StatusNoContent,
	}, authLinkSteam(d))
}

// authLinkEmail only mints a challenge for the address. The player gets the
// email and a password in verify, with its session.
func authLinkEmail(d Deps) func(context.Context, *linkEmailInput) (*struct{}, error) {
	return func(ctx context.Context, in *linkEmailInput) (*struct{}, error) {
		me, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		if !normalizeEmail(&in.Body.Email) {
			return nil, huma.Error400BadRequest("email invalid")
		}
		if !validPassword(in.Body.Password) {
			return nil, huma.Error400BadRequest("password must be 8–72 characters (accented letters and emoji count as more than one)")
		}
		projectID, _, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}

		// A player that has an owner gets no code: verify would refuse it
		// (LinkPlayerProvenEmail has the same guard).
		creds, err := playerCredentials(ctx, d, me)
		if err != nil {
			return nil, serverError(ctx, "auth link: read", err)
		}
		if creds.HasEmail || len(creds.PasswordHash) > 0 || creds.HasAccount {
			return nil, huma.Error409Conflict("player already has sign-in credentials")
		}

		holder, err := mintUnlessProven(ctx, d, projectID, me, in.Body.Email)
		if err != nil {
			return nil, serverError(ctx, "auth link: tx", err)
		}
		if holder != 0 {
			// A clear error here (unlike signup's opaque 202): the caller is
			// an authenticated, rate-limited player, not an anonymous prober.
			return nil, huma.Error409Conflict("email already in use by another player")
		}
		return nil, nil
	}
}

func authLinkSteam(d Deps) func(context.Context, *linkSteamInput) (*struct{}, error) {
	return func(ctx context.Context, in *linkSteamInput) (*struct{}, error) {
		me, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		projectID, _, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}

		// Primary read: the documented flow creates an anonymous player and
		// links Steam right after — a lagging replica would not see the row.
		creds, err := playerCredentials(ctx, d, me)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, huma.Error404NotFound("player not found")
		}
		if err != nil {
			return nil, serverError(ctx, "steam link: read", err)
		}
		current := creds.ExternalID
		upgradable := creds.IdentityKind == identityGenerated
		// A developer-keyed identity is rejected before the Valve round-trip;
		// an existing Steam identity still needs the ticket to distinguish
		// an idempotent re-link from a different account.
		if creds.IdentityKind == identityCustom {
			return nil, huma.Error409Conflict("player identity cannot be replaced")
		}

		// Re-auth, as disable has: a stolen session alone must not add a way
		// to sign in to a player that has an owner.
		switch {
		case len(creds.PasswordHash) > 0 && in.Body.Password == "":
			return nil, huma.Error400BadRequest("password required to link steam to this player")
		case len(creds.PasswordHash) > 0:
			if bcrypt.CompareHashAndPassword(creds.PasswordHash, []byte(in.Body.Password)) != nil {
				return nil, huma.Error403Forbidden("password incorrect")
			}
		case creds.HasEmail || creds.HasAccount:
			return nil, huma.Error409Conflict("player has no password, so it cannot confirm a steam link")
		}

		res, err := verifySteamTicketForProject(ctx, d, projectID, in.Body.Ticket)
		if err != nil {
			return nil, err
		}
		target := steamExternalIDPrefix + res.SteamID
		if current == target {
			return nil, nil
		}
		if !upgradable {
			return nil, huma.Error409Conflict("player is linked to a different steam account")
		}

		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			rows, qerr := sqlcgen.New(tx).ReplacePlayerExternalID(ctx, sqlcgen.ReplacePlayerExternalIDParams{
				NewExternalID: target,
				ID:            me,
				OldExternalID: current,
				PasswordHash:  creds.PasswordHash,
			})
			if qerr != nil {
				return qerr
			}
			if rows == 0 {
				return errIdentityChanged
			}
			// Not the Steam ID: this row stays after a deletion of the player.
			return auditlog.Write(ctx, tx, me, "auth.link_steam", strconv.FormatInt(me, 10), nil)
		})
		switch {
		case errors.Is(err, errIdentityChanged):
			return nil, huma.Error409Conflict("player identity changed, retry")
		case webutil.IsUniqueViolation(err):
			return nil, huma.Error409Conflict("steam account already linked to another player")
		case err != nil:
			return nil, serverError(ctx, "steam link: tx", err)
		}
		return nil, nil
	}
}

// attachVerifiedAccount gives a player with a just-proven email its player
// account. It runs inside the verify transaction.
//
// The address has no player account: it makes one and links the player to
// it. The address has a row that was never verified: it claims the row with
// no password and links the player, so a website signup that never proved
// the email cannot keep the account.
//
// A verified player account exists for the address: the player gets no link.
// A code that a person types in a game never links a player to a player
// account that exists; an invite from the studio does that. A ban of that
// account in the tenant still counts, also for a player that has a link:
// errPlayerBanned stops the verify, so the banned person gets no player with
// this address.
//
// When the guards of the bind refuse (the player got a link to a different
// account in the meantime), the verify still succeeds: the guards protect
// that older link.
func attachVerifiedAccount(ctx context.Context, q *sqlcgen.Queries, tenantID, projectID, playerID int64, email string) error {
	acc, err := q.GetPlayerLinkedAccountID(ctx, playerID)
	if err != nil {
		return err
	}
	if acc.Valid {
		return refuseBannedAddress(ctx, q, tenantID, email)
	}
	// The read fails for a player that is disabled or that left the project,
	// so such a player gets no player account.
	if _, err := q.GetPlayerByEmail(ctx, sqlcgen.GetPlayerByEmailParams{ProjectID: projectID, Email: &email}); err != nil {
		return err
	}
	// No password: the game client knows the password of the player, and it
	// must not open the player website. The person sets a password with the
	// forgot-password mail of the player website.
	made, err := q.ClaimVerifiedPlayerAccount(ctx, sqlcgen.ClaimVerifiedPlayerAccountParams{Email: email})
	if err != nil {
		return err
	}
	accID, err := q.FindAccountIDByEmail(ctx, email)
	if err != nil {
		return err
	}
	if made == 0 {
		return refuseBannedAccount(ctx, q, tenantID, accID)
	}
	_, err = q.BindPlayerLinkedEmail(ctx, sqlcgen.BindPlayerLinkedEmailParams{
		Email: &email, PlayerAccountID: accID, ID: playerID,
	})
	return err
}

// refuseBannedAddress is the ban check for a player that has a link and
// proves an address. The lock of the account row of the address makes a ban
// of that account wait until this verify ends, so the bump of the ban then
// sees the proven address of the player.
func refuseBannedAddress(ctx context.Context, q *sqlcgen.Queries, tenantID int64, email string) error {
	accID, err := q.FindVerifiedAccountIDByEmail(ctx, email)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := q.LockPlayerAccount(ctx, accID); err != nil {
		return err
	}
	return refuseBannedAccount(ctx, q, tenantID, accID)
}

// refuseBannedAccount returns errPlayerBanned when the account is banned in
// the tenant. A row from the query means a ban; no row means no ban.
func refuseBannedAccount(ctx context.Context, q *sqlcgen.Queries, tenantID int64, accID pgtype.UUID) error {
	_, err := q.IsAccountBannedInTenant(ctx, sqlcgen.IsAccountBannedInTenantParams{
		TenantID: tenantID, PlayerAccountID: accID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return errPlayerBanned
}
