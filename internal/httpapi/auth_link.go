package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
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

type identityKind int

const (
	identityGenerated identityKind = iota // anonymous or email signup: the server made the id
	identitySteam
	identityCustom
)

// generatedIDHexLen is the hex length of an id from webutil.RandomHex(prefix, 16).
const generatedIDHexLen = 32

// identityKindOf says how a player signs in, from its external id. Only the
// exact generated form is a generated identity: an id that merely starts
// with anon_ or user_ is a custom-token id from before those prefixes were
// reserved, and that player is an owner like any custom-token player.
func identityKindOf(externalID string) identityKind {
	if strings.HasPrefix(externalID, steamExternalIDPrefix) {
		return identitySteam
	}
	for _, prefix := range []string{anonExternalIDPrefix, emailExternalIDPrefix} {
		rest, ok := strings.CutPrefix(externalID, prefix)
		if ok && len(rest) == generatedIDHexLen && strings.Trim(rest, "0123456789abcdef") == "" {
			return identityGenerated
		}
	}
	return identityCustom
}

// reservedIdentityPrefix: the id starts like an identity that the server makes.
func reservedIdentityPrefix(externalID string) bool {
	return strings.HasPrefix(externalID, anonExternalIDPrefix) ||
		strings.HasPrefix(externalID, emailExternalIDPrefix) ||
		strings.HasPrefix(externalID, steamExternalIDPrefix)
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

func registerAuthLinkRoutes(api huma.API, d Deps) {
	huma.Register(api, huma.Operation{
		OperationID: "linkEmail",
		Method:      http.MethodPost,
		Path:        "/v1/auth/link",
		Summary:     "Attach email + password sign-in to the calling player",
		Description: "The in-client upgrade path for anonymous players: the player id " +
			"and every save, score, and friend stay untouched. A verification code " +
			"is emailed and nothing else changes. POST /v1/auth/verify with the " +
			"code, the password and this player's X-Session-Token then sets the " +
			"email and the password, and links the global GG Scale account " +
			"(unlocking display names and friends). A player that has an email, " +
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
			return nil, huma.Error400BadRequest("password must be 8–72 characters")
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
		var current string
		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			row, qerr := sqlcgen.New(tx).GetProfile(ctx, me)
			if qerr != nil {
				return qerr
			}
			current = row.ExternalID
			return nil
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, huma.Error404NotFound("player not found")
		}
		if err != nil {
			return nil, serverError(ctx, "steam link: profile", err)
		}
		kind := identityKindOf(current)
		upgradable := kind == identityGenerated
		// A developer-keyed identity is rejected before the Valve round-trip;
		// an existing steam: identity still needs the ticket to distinguish
		// an idempotent re-link from a different account.
		if kind == identityCustom {
			return nil, huma.Error409Conflict("player identity cannot be replaced")
		}

		// Re-auth, as disable has: a stolen session alone must not add a way
		// to sign in to a player that has an owner.
		creds, err := playerCredentials(ctx, d, me)
		if err != nil {
			return nil, serverError(ctx, "steam link: read", err)
		}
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
			return auditlog.Write(ctx, tx, me, "auth.link_steam", target, nil)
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

// attachVerifiedAccount links a just-verified player to the global account
// layer: create or claim the player_accounts row for the proven email, then
// bind it. An unverified row is claimed with the player's password, so a
// portal signup that never proved the email cannot keep the account. Runs
// inside the verify transaction. When the bind's own guards refuse (the row
// is already linked to a different account), verification still succeeds —
// the guards exist to protect that older link.
func attachVerifiedAccount(ctx context.Context, q *sqlcgen.Queries, projectID, playerID int64, email string) error {
	acc, err := q.GetPlayerLinkedAccountID(ctx, playerID)
	if err != nil {
		return err
	}
	if acc.Valid {
		return nil
	}
	row, err := q.GetPlayerByEmail(ctx, sqlcgen.GetPlayerByEmailParams{ProjectID: projectID, Email: &email})
	if err != nil {
		return err
	}
	if err := q.ClaimVerifiedPlayerAccount(ctx, sqlcgen.ClaimVerifiedPlayerAccountParams{
		Email: email, PasswordHash: row.PasswordHash,
	}); err != nil {
		return err
	}
	accID, err := q.FindAccountIDByEmail(ctx, email)
	if err != nil {
		return err
	}
	_, err = q.BindPlayerLinkedEmail(ctx, sqlcgen.BindPlayerLinkedEmailParams{
		Email: &email, PlayerAccountID: accID, ID: playerID,
	})
	return err
}
