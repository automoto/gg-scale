package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/auditlog"
	"github.com/automoto/gg-scale/internal/cacheinvalidation"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/verifycode"
)

const (
	mailerResetSubject  = "Reset your GG Scale password"
	mailerResetBodyTmpl = "Your GG Scale password reset code is %s (valid 15 minutes). Type it only in the game where you asked for it. Do not type it anywhere else, and do not give it to anyone."
)

type resetRequestInput struct {
	Body struct {
		Email string `json:"email,omitempty" example:"player@example.com"`
	}
}

type resetConfirmInput struct {
	Body struct {
		Email string `json:"email,omitempty" example:"player@example.com"`
		// Not omitempty: the schema must refuse a body that has no code, or
		// the empty code gets to the compare and spends an attempt.
		Code        string `json:"code" minLength:"8" maxLength:"8" pattern:"^[0-9]{8}$" example:"48392051"`
		NewPassword string `json:"new_password,omitempty" example:"correct-horse-battery-staple"`
	}
}

type resendVerifyInput struct {
	Body struct {
		Email string `json:"email,omitempty" example:"player@example.com"`
	}
}

// registerAuthResetRoutes registers the email-taking, code-sending endpoints.
// Called from registerAuthPasswordRoutes so they share the fixed per-IP
// limiter with signup/login. Every response is opaque: the same status
// whether or not the email exists. The two operations that can mail a code
// go on codeMail.
func registerAuthResetRoutes(api, codeMail huma.API, d Deps) {
	huma.Register(codeMail, huma.Operation{
		OperationID: "requestPasswordReset",
		Method:      http.MethodPost,
		Path:        "/v1/auth/password-reset",
		Summary:     "Request an in-client password reset code",
		Description: "Emails a reset code when the address is the verified email of a " +
			"player of the project. Always answers 202 — the response never reveals whether an " +
			"account exists. Repeat requests inside a one-minute cooldown send " +
			"nothing. A player with no password gets a code only when an invite " +
			"made it, so the reset gives that player its first password; a " +
			"player that signs in with Steam or a custom token gets none. " +
			"Finish with POST /v1/auth/password-reset/confirm.",
		Tags:          []string{"Authentication"},
		Security:      apiKeySecurity,
		DefaultStatus: http.StatusAccepted,
	}, resetRequest(d))

	huma.Register(api, huma.Operation{
		OperationID: "confirmPasswordReset",
		Method:      http.MethodPost,
		Path:        "/v1/auth/password-reset/confirm",
		Summary:     "Confirm a password reset with the emailed code",
		Description: "Sets the new password and revokes every existing session and " +
			"refresh token for the player. Wrong codes are capped per code and " +
			"per lifetime; a rejected new password does not consume the code. " +
			"A verification code is not a reset code.",
		Tags:          []string{"Authentication"},
		Security:      apiKeySecurity,
		DefaultStatus: http.StatusNoContent,
	}, resetConfirm(d))

	huma.Register(codeMail, huma.Operation{
		OperationID: "resendVerification",
		Method:      http.MethodPost,
		Path:        "/v1/auth/verify/resend",
		Summary:     "Resend the email verification code",
		Description: "Mints a fresh code (replacing the old one) when a verification " +
			"code is pending for the address (signup, link or profile email " +
			"change), subject to a one-minute cooldown. Always answers 202.",
		Tags:          []string{"Authentication"},
		Security:      apiKeySecurity,
		DefaultStatus: http.StatusAccepted,
	}, resendVerify(d))
}

// mintAndSendCode generates a challenge code + salt, runs prepare inside one
// transaction, and mails the code when prepare reports the caller eligible.
// The opaque contract lives in prepare: every silent case (unknown email,
// locked, inside the cooldown, ineligible) returns (false, nil), and the
// endpoint's response is identical either way. A send that fails changes
// nothing: the caller asks again (resend) after the cooldown. A studio writes
// the name of its game and a code mail can go to any address, so the mail
// shows no text of the studio: bodyTmpl takes only the code.
func mintAndSendCode(ctx context.Context, d Deps, email, subject, bodyTmpl string,
	prepare func(q *sqlcgen.Queries, codeHash, salt []byte) (bool, error)) error {
	code, err := verifycode.GenerateCode()
	if err != nil {
		return fmt.Errorf("mint code: %w", err)
	}
	salt, err := verifycode.NewSalt()
	if err != nil {
		return fmt.Errorf("mint salt: %w", err)
	}
	send := false
	err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
		var perr error
		send, perr = prepare(sqlcgen.New(tx), verifycode.HashCode(d.EmailVerifySigningKey, salt, code), salt)
		return perr
	})
	if err != nil {
		return err
	}
	if send && d.Mailer != nil {
		_ = d.Mailer.Send(ctx, mailer.Message{
			From: d.MailFrom, To: []string{email},
			Subject: subject,
			Body:    fmt.Sprintf(bodyTmpl, code),
		})
	}
	return nil
}

// resetAllowed reports whether a reset code may set the password of the
// player. A player with no password gets one only when an invite made it
// (kind generated and a user_ id): the address is then its only identity. An
// anonymous player (anon_ id) that a link invite gave an address keeps the
// profile of its device, and a Steam or custom-token player keeps its own
// credential. The request and the confirm both check it, so a stored code
// never sets a password that the request refuses.
func resetAllowed(row sqlcgen.GetPlayerPasswordResetStateRow) bool {
	if len(row.PasswordHash) > 0 {
		return true
	}
	return row.IdentityKind == identityGenerated && strings.HasPrefix(row.ExternalID, emailExternalIDPrefix)
}

func resetRequest(d Deps) func(context.Context, *resetRequestInput) (*struct{}, error) {
	return func(ctx context.Context, in *resetRequestInput) (*struct{}, error) {
		projectID, _, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}
		// Invalid addresses get the same opaque 202 as unknown ones.
		if !normalizeEmail(&in.Body.Email) {
			return nil, nil
		}
		now := apiNow(d)
		email := in.Body.Email

		err = mintAndSendCode(ctx, d, email, mailerResetSubject, mailerResetBodyTmpl,
			func(q *sqlcgen.Queries, codeHash, salt []byte) (bool, error) {
				row, qerr := q.GetPlayerPasswordResetState(ctx, sqlcgen.GetPlayerPasswordResetStateParams{
					ProjectID: projectID, Email: &email,
				})
				if errors.Is(qerr, pgx.ErrNoRows) {
					return false, nil
				}
				if qerr != nil {
					return false, qerr
				}
				// No credentials, locked, and inside-cooldown all stay silent.
				if !resetAllowed(row) {
					return false, nil
				}
				if row.PasswordResetLockedUntil.Valid && verifycode.AccountLocked(row.PasswordResetLockedUntil.Time, now) {
					return false, nil
				}
				if row.PasswordResetLastSentAt.Valid && !verifycode.CanResend(row.PasswordResetLastSentAt.Time, now) {
					return false, nil
				}
				if qerr := q.SetPlayerPasswordResetChallenge(ctx, sqlcgen.SetPlayerPasswordResetChallengeParams{
					CodeHash:  codeHash,
					Salt:      salt,
					ExpiresAt: pgtype.Timestamptz{Time: now.Add(verifycode.CodeTTL), Valid: true},
					ID:        row.ID,
				}); qerr != nil {
					return false, qerr
				}
				return true, nil
			})
		if err != nil {
			return nil, serverError(ctx, "password reset: request", err)
		}
		return nil, nil
	}
}

func resetConfirm(d Deps) func(context.Context, *resetConfirmInput) (*struct{}, error) {
	return func(ctx context.Context, in *resetConfirmInput) (*struct{}, error) {
		projectID, _, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}
		// Validate the replacement before touching the challenge, so a typo'd
		// password never consumes the code.
		if !validPassword(in.Body.NewPassword) {
			return nil, huma.Error400BadRequest("new_password must be 8–72 characters (accented letters and emoji count as more than one)")
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(in.Body.NewPassword), bcryptCost)
		if err != nil {
			return nil, serverError(ctx, "password reset: hash", err)
		}
		now := apiNow(d)
		normalizeEmail(&in.Body.Email)
		email := in.Body.Email

		var badCode, lockedAfterAttempt bool
		var resetPlayerID int64
		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			row, qerr := q.GetPlayerPasswordResetState(ctx, sqlcgen.GetPlayerPasswordResetStateParams{
				ProjectID: projectID, Email: &email,
			})
			if qerr != nil {
				return qerr
			}
			// A player that the request refuses answers as an unknown address
			// does, whatever code is stored on it. The read locks the row, so
			// the rule still holds at the write below.
			if !resetAllowed(row) {
				return pgx.ErrNoRows
			}
			var cerr error
			lockedAfterAttempt, badCode, cerr = checkCodeChallenge(ctx, d.EmailVerifySigningKey, challengeState{
				ID:          row.ID,
				CodeHash:    row.PasswordResetCodeHash,
				Salt:        row.PasswordResetSalt,
				ExpiresAt:   row.PasswordResetExpiresAt,
				LockedUntil: row.PasswordResetLockedUntil,
			}, in.Body.Code, now,
				func(ctx context.Context, id int64, max int32) (int32, error) {
					r, rerr := q.ReservePlayerPasswordResetAttempt(ctx, sqlcgen.ReservePlayerPasswordResetAttemptParams{
						ID: id, MaxAttempts: max,
					})
					if rerr != nil {
						return 0, rerr
					}
					return r.PasswordResetLifetimeAttempts, nil
				},
				func(ctx context.Context, id int64, until pgtype.Timestamptz) error {
					return q.LockPlayerPasswordReset(ctx, sqlcgen.LockPlayerPasswordResetParams{
						ID: id, LockedUntil: until,
					})
				},
				q.ClearPlayerPasswordResetLock)
			if cerr != nil {
				return cerr
			}
			if lockedAfterAttempt || badCode {
				return nil
			}
			rows, qerr := q.CompletePlayerPasswordReset(ctx, sqlcgen.CompletePlayerPasswordResetParams{
				PasswordHash: hash, ID: row.ID, CodeHash: row.PasswordResetCodeHash,
			})
			if qerr != nil {
				return qerr
			}
			if rows == 0 {
				// A concurrent re-request replaced the challenge after the
				// compare; the code the caller used is no longer the live one.
				// Commit so the reserved attempt survives.
				badCode = true
				return nil
			}
			if qerr := cacheinvalidation.NotifySessionEpochs(ctx, tx, row.ID); qerr != nil {
				return qerr
			}
			resetPlayerID = row.ID
			if _, qerr := q.RevokeActivePlayerSessions(ctx, sqlcgen.RevokeActivePlayerSessionsParams{
				ProjectID: projectID, PlayerID: row.ID,
			}); qerr != nil {
				return qerr
			}
			return auditlog.Write(ctx, tx, row.ID, "auth.password_reset", "", nil)
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows), errors.Is(err, errVerifyExpired):
			d.Metrics.Verification(observability.VerifyInvalid)
			return nil, huma.Error400BadRequest("invalid email or code")
		case errors.Is(err, errVerifyExhausted), errors.Is(err, errVerifyAccountLocked):
			d.Metrics.Verification(observability.VerifyThrottled)
			return nil, huma.Error429TooManyRequests("too many attempts")
		case err != nil:
			return nil, serverError(ctx, "password reset: confirm tx", err)
		}
		if lockedAfterAttempt {
			d.Metrics.Verification(observability.VerifyThrottled)
			return nil, huma.Error429TooManyRequests("too many attempts")
		}
		if badCode {
			d.Metrics.Verification(observability.VerifyInvalid)
			return nil, huma.Error400BadRequest("invalid email or code")
		}
		dropCachedEpochs(d, resetPlayerID)
		return nil, nil
	}
}

func resendVerify(d Deps) func(context.Context, *resendVerifyInput) (*struct{}, error) {
	return func(ctx context.Context, in *resendVerifyInput) (*struct{}, error) {
		projectID, _, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}
		if !normalizeEmail(&in.Body.Email) {
			return nil, nil
		}
		now := apiNow(d)
		email := in.Body.Email

		// Unknown, locked, and inside-cooldown all stay silent.
		err = mintAndSendCode(ctx, d, email, mailerVerifySubject, mailerVerifyBodyTmpl,
			func(q *sqlcgen.Queries, codeHash, salt []byte) (bool, error) {
				n, qerr := q.ResendEmailChallenge(ctx, sqlcgen.ResendEmailChallengeParams{
					ProjectID:  projectID,
					Email:      email,
					CodeHash:   codeHash,
					Salt:       salt,
					ExpiresAt:  pgtype.Timestamptz{Time: now.Add(verifycode.CodeTTL), Valid: true},
					Now:        pgtype.Timestamptz{Time: now, Valid: true},
					SentBefore: pgtype.Timestamptz{Time: now.Add(-verifycode.ResendCooldown), Valid: true},
				})
				return n == 1, qerr
			})
		if err != nil {
			return nil, serverError(ctx, "verify resend", err)
		}
		return nil, nil
	}
}
