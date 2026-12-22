package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/verifycode"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	xuidMaxChars        = 64
	displayNameMaxChars = 64
)

// validPrintableName accepts 1–max printable characters. Control characters
// are rejected so the value is safe to surface in rosters/logs.
func validPrintableName(s string, max int) bool {
	if n := utf8.RuneCountInString(s); n == 0 || n > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

type profileResponse struct {
	ID              int64  `json:"id" example:"42"`
	ProjectID       int64  `json:"project_id" example:"7"`
	ExternalID      string `json:"external_id" example:"user_1b4e28ba2fa14f0e8bf1a09b4d7e5f60"`
	Email           string `json:"email,omitempty" example:"player@example.com"`
	XUID            string `json:"xuid,omitempty" example:"2533274790395904"`
	DisplayName     string `json:"display_name,omitempty" example:"Nova Fox"`
	FriendCode      string `json:"friend_code,omitempty" example:"XKCD4242"`
	EmailVerifiedAt string `json:"email_verified_at,omitempty" example:"2026-01-02T15:04:05Z"`
	CreatedAt       string `json:"created_at" example:"2026-01-02T15:04:05Z"`
}

type profilePatchRequest struct {
	Email       *string `json:"email,omitempty" example:"player@example.com"`
	XUID        *string `json:"xuid,omitempty" example:"2533274790395904"`
	DisplayName *string `json:"display_name,omitempty" example:"Nova Fox"`
}

type profileGetOutput struct {
	Body profileResponse
}

type profilePatchInput struct {
	Body profilePatchRequest
}

// profilePatchOutput carries no body; huma reads the Status field to pick 202
// (email change → verification round-trip) vs 204 (xuid-only change).
type profilePatchOutput struct {
	Status int
}

func registerProfileRoutes(api huma.API, d Deps) {
	huma.Register(api, huma.Operation{
		OperationID: "getProfile",
		Method:      http.MethodGet,
		Path:        "/v1/profile",
		Summary:     "Get the caller's profile",
		Tags:        []string{"Player Profiles"},
		Security:    playerSecurity,
	}, profileGet(d))

	huma.Register(api, huma.Operation{
		OperationID: "patchProfile",
		Method:      http.MethodPatch,
		Path:        "/v1/profile",
		Summary:     "Update the caller's email, xuid, or display name",
		Description: "Setting display_name requires a linked GG Scale account; " +
			"an empty string clears it. A new email changes nothing at once: a " +
			"verification code goes to the new address (202), and the profile " +
			"keeps the current email until POST /v1/auth/verify gets that code " +
			"with X-Session-Token and the current password. The player must have " +
			"a password (409 if not), and an email another player has is a 409. " +
			"A request that has an email counts against the hourly limit of code " +
			"mails for the source address, together with signup, email link, " +
			"password reset and verify resend. Over that limit the answer is 429 " +
			"with Retry-After in seconds.",
		Tags:          []string{"Player Profiles"},
		Security:      playerSecurity,
		DefaultStatus: http.StatusAccepted,
		Middlewares:   huma.Middlewares{withClientIP(d)},
	}, profilePatch(d))
}

func profileGet(d Deps) func(context.Context, *struct{}) (*profileGetOutput, error) {
	return func(ctx context.Context, _ *struct{}) (*profileGetOutput, error) {
		me, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}

		var resp profileResponse
		err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
			row, qerr := sqlcgen.New(tx).GetProfile(ctx, me)
			if qerr != nil {
				return qerr
			}
			resp = profileResponse{
				ID: row.ID, ProjectID: row.ProjectID, ExternalID: row.ExternalID,
				CreatedAt: row.CreatedAt.Time.UTC().Format(time.RFC3339),
			}
			if row.Email != nil {
				resp.Email = *row.Email
			}
			if row.Xuid != nil {
				resp.XUID = *row.Xuid
			}
			if row.DisplayName != nil {
				resp.DisplayName = *row.DisplayName
			}
			if row.FriendCode != nil {
				resp.FriendCode = *row.FriendCode
			}
			if row.EmailVerifiedAt.Valid {
				resp.EmailVerifiedAt = row.EmailVerifiedAt.Time.UTC().Format(time.RFC3339)
			}
			return nil
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, huma.Error404NotFound("not found")
		}
		if err != nil {
			return nil, serverError(ctx, "profile get: tx", err)
		}
		if resp.FriendCode == "" {
			code, cerr := ensureFriendCode(ctx, d, me)
			if cerr != nil {
				return nil, serverError(ctx, "profile get: friend code", cerr)
			}
			resp.FriendCode = code
		}
		return &profileGetOutput{Body: resp}, nil
	}
}

// errNoLinkedAccount rejects a display-name change for an anonymous /
// unlinked player: there is no global account to carry the name.
var errNoLinkedAccount = errors.New("profile: no linked account")

// errEmailNeedsPassword rejects an email change for a player with no
// password. Verify needs that password, so the new email could never be
// verified.
var errEmailNeedsPassword = errors.New("profile: email change needs a password")

var errEmailTaken = errors.New("profile: another player has the email")

// mintProfileEmail starts an email change: it mints a challenge for the new
// address. The row keeps its email until verify proves the new one. false:
// nothing to mail (the address is the player's own proven email, a code is
// live for it, or the player is inside its one-minute mail cooldown).
func mintProfileEmail(ctx context.Context, tx pgx.Tx, projectID, me int64, email string, codeHash, salt []byte, now time.Time) (bool, error) {
	q := sqlcgen.New(tx)
	holder, err := provenEmailPlayer(ctx, q, projectID, email)
	if err != nil || holder == me {
		return false, err
	}
	creds, err := q.GetPlayerAuthCredentials(ctx, me)
	if err != nil {
		return false, err
	}
	if len(creds.PasswordHash) == 0 {
		return false, errEmailNeedsPassword
	}
	if holder != 0 {
		return false, errEmailTaken
	}
	// A savepoint: the challenge is taken before the player row, the order
	// that verify uses, and a mint inside the player's cooldown is undone.
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = sp.Rollback(ctx) }()
	spq := sqlcgen.New(sp)
	minted, err := mintEmailChallenge(ctx, spq, projectID, email, codeHash, salt, now)
	if err != nil || !minted {
		return false, err
	}
	if ok, err := stampPlayerEmailMint(ctx, spq, me, now); err != nil || !ok {
		return false, err
	}
	return true, sp.Commit(ctx)
}

// allowCodeMail takes one token from the code-mail budget of the source
// address of the request. Over the budget it returns a 429 with Retry-After.
// The operation must have the withClientIP middleware.
func allowCodeMail(ctx context.Context, d Deps) error {
	decision, err := ratelimit.AllowCodeMail(ctx, d.Limiter, d.CodeMailIPMaxPerHour, clientIPFromContext(ctx))
	if err != nil {
		return serverError(ctx, "code mail limit", err)
	}
	if !decision.Allowed {
		return tooManyRequests("rate_limit_exceeded", decision.RetryAfter)
	}
	return nil
}

// normalizedDisplayName trims and validates a display_name patch value. Both
// an absent field and an empty (post-trim) string return nil — the caller
// distinguishes "skip" from "clear" by whether the field was present.
func normalizedDisplayName(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	name := strings.TrimSpace(*raw)
	if name == "" {
		return nil, nil
	}
	if !validPrintableName(name, displayNameMaxChars) {
		return nil, huma.Error400BadRequest("display_name invalid (1–64 printable chars)")
	}
	return &name, nil
}

// normalizedXUID validates a xuid patch value; an empty string means clear
// and returns nil.
func normalizedXUID(raw *string) (*string, error) {
	if raw == nil || *raw == "" {
		return nil, nil
	}
	if !validPrintableName(*raw, xuidMaxChars) {
		return nil, huma.Error400BadRequest("xuid invalid (1–64 printable chars)")
	}
	return raw, nil
}

// profilePatch edits email, xuid, and/or display_name. Every field is
// validated before anything is written, and all writes share one transaction,
// so a rejected field never leaves another field committed. A new email
// only mints a verification code and mails it (202): the row keeps its email
// until POST /v1/auth/verify proves the new one. Changes that mail nothing
// return 204.
func profilePatch(d Deps) func(context.Context, *profilePatchInput) (*profilePatchOutput, error) {
	return func(ctx context.Context, in *profilePatchInput) (*profilePatchOutput, error) {
		req := in.Body
		if req.Email == nil && req.XUID == nil && req.DisplayName == nil {
			return nil, huma.Error400BadRequest("no editable fields supplied")
		}

		me, ok := playerauth.IDFromContext(ctx)
		if !ok {
			return nil, huma.Error401Unauthorized("no player")
		}
		// An email change can mail a code to a typed address. It takes its
		// token before the fields are checked, as the code-mail middleware
		// does for signup.
		if req.Email != nil {
			if err := allowCodeMail(ctx, d); err != nil {
				return nil, err
			}
		}

		namePtr, err := normalizedDisplayName(req.DisplayName)
		if err != nil {
			return nil, err
		}
		xuidPtr, err := normalizedXUID(req.XUID)
		if err != nil {
			return nil, err
		}
		if req.Email != nil && !normalizeEmail(req.Email) {
			return nil, huma.Error400BadRequest("email invalid")
		}
		now := apiNow(d)
		var code string
		var codeHash, salt []byte
		var projectID int64
		if req.Email != nil {
			if projectID, _, err = pinnedProject(ctx); err != nil {
				return nil, err
			}
			if code, err = verifycode.GenerateCode(); err != nil {
				return nil, serverError(ctx, "profile patch: code", err)
			}
			if salt, err = verifycode.NewSalt(); err != nil {
				return nil, serverError(ctx, "profile patch: salt", err)
			}
			codeHash = verifycode.HashCode(d.EmailVerifySigningKey, salt, code)
		}

		// emailSent records whether the email branch actually re-issued a code,
		// so the post-commit mail send happens only when it did. place is
		// where the mail says to type the code (codeMailPlace).
		emailSent := false
		place := ""
		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			// The mint is the first write: verify takes the challenge and then
			// the player row, and the two must take them in the same order.
			if req.Email != nil {
				var qerr error
				if emailSent, qerr = mintProfileEmail(ctx, tx, projectID, me, *req.Email, codeHash, salt, now); qerr != nil {
					return qerr
				}
			}
			if emailSent {
				name, qerr := q.GetProjectName(ctx, projectID)
				if qerr != nil {
					return qerr
				}
				place = codeMailPlace(name)
			}
			if req.DisplayName != nil {
				acc, qerr := q.GetPlayerLinkedAccountID(ctx, me)
				if qerr != nil && !errors.Is(qerr, pgx.ErrNoRows) {
					return qerr
				}
				switch {
				case !acc.Valid && namePtr == nil:
					// An unlinked player clearing a name it cannot have is a
					// quiet no-op, not a 403.
				case !acc.Valid:
					return errNoLinkedAccount
				default:
					// player_accounts is global (plain grants, no RLS), so
					// the write joins this tenant-scoped transaction directly.
					if qerr := q.SetPlayerAccountDisplayName(ctx, sqlcgen.SetPlayerAccountDisplayNameParams{
						ID: acc, DisplayName: namePtr,
					}); qerr != nil {
						return qerr
					}
				}
			}
			if req.XUID != nil {
				if qerr := q.UpdateProfileXuid(ctx, sqlcgen.UpdateProfileXuidParams{ID: me, Xuid: xuidPtr}); qerr != nil {
					return qerr
				}
			}
			return nil
		})
		switch {
		case errors.Is(err, errEmailNeedsPassword):
			return nil, huma.Error409Conflict("this player has no password, so it cannot verify a new email; a player with no email adds one with POST /v1/auth/link")
		case errors.Is(err, errNoLinkedAccount):
			return nil, huma.Error403Forbidden(linkAccountMsg)
		case errors.Is(err, errEmailTaken):
			return nil, huma.Error409Conflict("email already in use")
		case webutil.IsUniqueViolation(err):
			return nil, huma.Error409Conflict("xuid already in use")
		case err != nil:
			return nil, serverError(ctx, "profile patch: tx", err)
		}

		if !emailSent {
			return &profilePatchOutput{Status: http.StatusNoContent}, nil
		}
		if d.Mailer != nil {
			_ = d.Mailer.Send(ctx, mailer.Message{
				From: d.MailFrom, To: []string{*req.Email},
				Subject: mailerVerifySubject,
				Body:    fmt.Sprintf(mailerVerifyBodyTmpl, code, place),
			})
		}
		return &profilePatchOutput{Status: http.StatusAccepted}, nil
	}
}
