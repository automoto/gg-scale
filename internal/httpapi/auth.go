package httpapi

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/crypto/bcrypt"

	"github.com/automoto/gg-scale/internal/auditlog"
	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/cacheinvalidation"
	"github.com/automoto/gg-scale/internal/customtoken"
	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/quota"
	"github.com/automoto/gg-scale/internal/verifycode"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	accessTokenTTL       = 15 * time.Minute
	refreshTokenTTL      = 30 * 24 * time.Hour
	signupNoticeCooldown = 15 * time.Minute
	maxPasswordBytes     = 72
	mailerVerifySubject  = "Verify your GG Scale email"
	mailerVerifyBodyTmpl = "Your GG Scale verification code is %s (valid 15 minutes)."
)

func apiNow(d Deps) time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// bcryptCost is webutil.BcryptCost re-bound locally so existing call
// sites stay untouched after the helper extraction.
const bcryptCost = webutil.BcryptCost

type anonymousResponse struct {
	AccessToken  string `json:"access_token" example:"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiI0MiJ9.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"`
	RefreshToken string `json:"refresh_token" example:"3f2c8a1d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b"`
	PlayerID     int64  `json:"player_id" example:"42"`
	ExternalID   string `json:"external_id" example:"anon_9f86d081884c7d659a2feaa0c55ad015"`
	ExpiresAt    string `json:"expires_at" example:"2026-01-02T15:04:05Z"`
}

type sessionResponse struct {
	AccessToken  string `json:"access_token" example:"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiI0MiJ9.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"`
	RefreshToken string `json:"refresh_token" example:"3f2c8a1d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b"`
	PlayerID     int64  `json:"player_id" example:"42"`
	ExpiresAt    string `json:"expires_at" example:"2026-01-02T15:04:05Z"`
}

// signup/login fields stay schema-optional: signup enforces password byte
// length (bcrypt's 72-byte limit — a rune-counting schema would be wrong) and a
// deliberately-vague combined 400; login funnels every malformed/mismatched
// input to a uniform 401 so the request shape reveals nothing. Both own their
// validation in the handler.
type signupRequest struct {
	Email    string `json:"email,omitempty" example:"player@example.com"`
	Password string `json:"password,omitempty" example:"correct-horse-battery-staple"`
}

type verifyRequest struct {
	Email string `json:"email" minLength:"1" example:"player@example.com"`
	Code  string `json:"code" minLength:"1" example:"482913"`
	// Password becomes the player's password after a signup. After a link or
	// a profile email change it must match the password the player has.
	Password string `json:"password" minLength:"1" example:"correct-horse-battery-staple"`
}

type loginRequest struct {
	Email    string `json:"email,omitempty" example:"player@example.com"`
	Password string `json:"password,omitempty" example:"correct-horse-battery-staple"`
}

type refreshRequest struct {
	RefreshToken string `json:"refresh_token" minLength:"1" example:"3f2c8a1d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b"`
}

type logoutRequest struct {
	RefreshToken string `json:"refresh_token" minLength:"1" example:"3f2c8a1d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b"`
}

type customTokenRequest struct {
	Token string `json:"token" minLength:"1" example:"eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJleHRlcm5hbF9pZCI6InN0ZWFtOjc2NTYxMTk4MDAwMDAwMDAifQ.k7HfXWY0mYbXvJqPz3sB4c9Q2rN8dEwTuVxYzA1bC2d"`
}

type anonymousOutput struct {
	Body anonymousResponse
}

type signupInput struct {
	Body signupRequest
}

type verifyInput struct {
	Body verifyRequest
}

type verifyResult struct {
	PlayerID int64 `json:"player_id" example:"42"`
	Verified bool  `json:"verified" example:"true"`
}

type verifyOutput struct {
	Body verifyResult
}

type loginInput struct {
	Body loginRequest
}

type sessionOutput struct {
	Body sessionResponse
}

type refreshInput struct {
	Body refreshRequest
}

type logoutInput struct {
	Body logoutRequest
}

type customTokenInput struct {
	Body customTokenRequest
}

// registerAuthPasswordRoutes registers the bcrypt-heavy /v1/auth/*
// operations (signup, verify, login); the router mounts them behind the
// fixed per-IP limiter.
func registerAuthPasswordRoutes(api huma.API, d Deps) {
	registerAuthResetRoutes(api, d)
	huma.Register(api, huma.Operation{
		OperationID:   "authSignup",
		Method:        http.MethodPost,
		Path:          "/v1/auth/signup",
		Summary:       "Sign up with email and password",
		Tags:          []string{"Authentication"},
		Security:      apiKeySecurity,
		DefaultStatus: http.StatusAccepted,
		Middlewares:   huma.Middlewares{refuseSignupWhenDisabled(api, d)},
	}, authSignup(d))

	huma.Register(api, huma.Operation{
		OperationID: "authVerify",
		Method:      http.MethodPost,
		Path:        "/v1/auth/verify",
		Summary:     "Verify an email address with a code",
		Description: "Completes email verification. Send the code from the verification " +
			"email and the password. After a signup, this password becomes the " +
			"password of the player. After a link or a profile email change, it " +
			"must be the password that the player already has. A wrong code " +
			"and a wrong password get the same 400, and both count against the " +
			"same attempt limit.",
		Tags:     []string{"Authentication"},
		Security: apiKeySecurity,
	}, authVerify(d))

	huma.Register(api, huma.Operation{
		OperationID: "authLogin",
		Method:      http.MethodPost,
		Path:        "/v1/auth/login",
		Summary:     "Log in with email and password",
		Tags:        []string{"Authentication"},
		Security:    apiKeySecurity,
	}, authLogin(d))

	huma.Register(api, huma.Operation{
		OperationID: "authDeleteCancel",
		Method:      http.MethodPost,
		Path:        "/v1/auth/delete/cancel",
		Summary:     "Cancel a pending player deletion with email and password",
		Description: "Re-authenticates with credentials because the delete request " +
			"revoked every session. Clears the pending deletion and re-enables " +
			"sign-in. 404 covers unknown email, wrong password, and no pending " +
			"deletion alike. 403 with detail delete_requested_by_team means the " +
			"project's team requested the deletion; only they can cancel it.",
		Tags:          []string{"Authentication"},
		Security:      apiKeySecurity,
		DefaultStatus: http.StatusNoContent,
	}, authDeleteCancel(d))
}

// registerAuthTokenRoutes registers the non-bcrypt /v1/auth/*
// operations; the router mounts them behind the tier-scaled
// per-(tenant, IP) limiter (see ratelimit.NewTokenIPLimiter).
func registerAuthTokenRoutes(api huma.API, d Deps) {
	huma.Register(api, huma.Operation{
		OperationID: "authAnonymous",
		Method:      http.MethodPost,
		Path:        "/v1/auth/anonymous",
		Summary:     "Create an anonymous player session",
		Tags:        []string{"Authentication"},
		Security:    apiKeySecurity,
	}, authAnonymous(d))

	huma.Register(api, huma.Operation{
		OperationID: "authRefresh",
		Method:      http.MethodPost,
		Path:        "/v1/auth/refresh",
		Summary:     "Rotate a refresh token",
		Tags:        []string{"Authentication"},
		Security:    apiKeySecurity,
	}, authRefresh(d))

	huma.Register(api, huma.Operation{
		OperationID:   "authLogout",
		Method:        http.MethodPost,
		Path:          "/v1/auth/logout",
		Summary:       "Revoke a refresh token",
		Tags:          []string{"Authentication"},
		Security:      apiKeySecurity,
		DefaultStatus: http.StatusNoContent,
	}, authLogout(d))

	registerAuthSteam(api, d)

	huma.Register(api, huma.Operation{
		OperationID: "authCustomToken",
		Method:      http.MethodPost,
		Path:        "/v1/auth/custom-token",
		Summary:     "Exchange a tenant-signed token for a session",
		Description: "The developer's backend signs a short-lived JWT (EdDSA or RS256, " +
			"aud \"" + customTokenAudience + "\", required exp, an external_id claim) " +
			"with its private key; GG Scale verifies it against the public key " +
			"configured in the control panel and signs the player in, creating " +
			"the player on first sign-in.",
		Tags:     []string{"Authentication"},
		Security: apiKeySecurity,
	}, authCustomToken(d))
}

func authAnonymous(d Deps) func(context.Context, *struct{}) (*anonymousOutput, error) {
	return func(ctx context.Context, _ *struct{}) (*anonymousOutput, error) {
		projectID, tenantID, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}

		externalID, err := webutil.RandomHex("anon_", 16)
		if err != nil {
			return nil, serverError(ctx, "anonymous: external_id rand", err)
		}
		refreshToken, err := webutil.RandomHex("", 32)
		if err != nil {
			return nil, serverError(ctx, "anonymous: refresh rand", err)
		}

		now := apiNow(d)
		accessExpiresAt := now.Add(accessTokenTTL)
		var playerID int64
		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			qc, err := playerQuotaContext(ctx, q)
			if err != nil {
				return err
			}
			if err := checkPlayerQuotaSnapshot(qc); err != nil {
				return err
			}
			user, err := q.CreateAnonymousPlayer(ctx, sqlcgen.CreateAnonymousPlayerParams{
				ProjectID:  projectID,
				ExternalID: externalID,
			})
			if err != nil {
				return fmt.Errorf("insert player: %w", err)
			}
			playerID = user.ID
			if err := insertSession(ctx, tx, projectID, user.ID, refreshToken, now); err != nil {
				return err
			}
			if err := auditlog.Write(ctx, tx, user.ID, "auth.anonymous", "", map[string]any{"external_id": externalID}); err != nil {
				return err
			}
			return reservePlayerSlot(ctx, q, qc)
		})
		if err != nil {
			var qe *quota.ErrQuotaExceeded
			if errors.As(err, &qe) {
				d.Metrics.QuotaRejection(qe.Axis)
				return nil, huma.Error403Forbidden("player creation is disabled: the tenant has reached its registered-player limit")
			}
			return nil, serverError(ctx, "anonymous: tx", err)
		}

		accessToken, err := d.Signer.Sign(auth.Claims{
			PlayerID: playerID, TenantID: tenantID, ProjectID: projectID,
			ExpiresAt: accessExpiresAt,
		})
		if err != nil {
			return nil, serverError(ctx, "anonymous: sign", err)
		}

		return &anonymousOutput{Body: anonymousResponse{
			AccessToken: accessToken, RefreshToken: refreshToken,
			PlayerID: playerID, ExternalID: externalID,
			ExpiresAt: accessExpiresAt.UTC().Format(time.RFC3339),
		}}, nil
	}
}

// refuseSignupWhenDisabled answers 403 before the body is parsed, so a
// malformed body cannot get a different status while signup is off.
func refuseSignupWhenDisabled(api huma.API, d Deps) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		if !d.PlayerSignupDisabled {
			next(ctx)
			return
		}
		_ = huma.WriteErr(api, ctx, http.StatusForbidden, "player signup is disabled")
	}
}

func authSignup(d Deps) func(context.Context, *signupInput) (*struct{}, error) {
	return func(ctx context.Context, in *signupInput) (*struct{}, error) {
		if !validateEmail(in.Body.Email) || !validPassword(in.Body.Password) {
			return nil, huma.Error400BadRequest("email or password invalid")
		}

		projectID, _, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}

		hash, err := bcrypt.GenerateFromPassword([]byte(in.Body.Password), bcryptCost)
		if err != nil {
			return nil, serverError(ctx, "signup: bcrypt", err)
		}
		code, err := verifycode.GenerateCode()
		if err != nil {
			return nil, serverError(ctx, "signup: code", err)
		}
		salt, err := verifycode.NewSalt()
		if err != nil {
			return nil, serverError(ctx, "signup: salt", err)
		}
		codeHash := verifycode.HashCode(d.EmailVerifySigningKey, salt, code)
		externalID, err := webutil.RandomHex("user_", 16)
		if err != nil {
			return nil, serverError(ctx, "signup: ext_id rand", err)
		}
		now := apiNow(d)

		var (
			playerID        int64
			inserted        bool
			existingAccount bool
			inCooldown      bool
		)
		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			qc, err := playerQuotaContext(ctx, q)
			if err != nil {
				return err
			}
			email := in.Body.Email
			expires := pgtype.Timestamptz{Time: now.Add(verifycode.CodeTTL), Valid: true}
			upsert := func() (sqlcgen.UpsertUnverifiedEmailPlayerRow, error) {
				return q.UpsertUnverifiedEmailPlayer(ctx, sqlcgen.UpsertUnverifiedEmailPlayerParams{
					ProjectID:                  projectID,
					ExternalID:                 externalID,
					Email:                      &email,
					PasswordHash:               hash,
					EmailVerificationCodeHash:  codeHash,
					EmailVerificationSalt:      salt,
					EmailVerificationExpiresAt: expires,
					ResendBefore:               pgtype.Timestamptz{Time: now.Add(-signupNoticeCooldown), Valid: true},
				})
			}
			row, err := upsert()
			if errors.Is(err, pgx.ErrNoRows) {
				var free bool
				free, existingAccount, err = freeUnprovenEmail(ctx, tx, projectID, email)
				if err != nil {
					return err
				}
				if !free {
					inCooldown = !existingAccount
					return nil
				}
				row, err = upsert()
				if errors.Is(err, pgx.ErrNoRows) {
					// A parallel signup took the address first.
					inCooldown = true
					return nil
				}
			}
			if err != nil {
				return fmt.Errorf("upsert player: %w", err)
			}
			playerID, inserted = row.ID, row.Inserted
			// Only a new row takes a quota slot.
			if inserted {
				if err := checkPlayerQuotaSnapshot(qc); err != nil {
					return err
				}
			}
			if err := auditlog.Write(ctx, tx, playerID, "auth.signup", strconv.FormatInt(playerID, 10), nil); err != nil {
				return err
			}
			if inserted {
				return reservePlayerSlot(ctx, q, qc)
			}
			return nil
		})
		if err != nil {
			var qe *quota.ErrQuotaExceeded
			if errors.As(err, &qe) {
				d.Metrics.QuotaRejection(qe.Axis)
				return nil, huma.Error403Forbidden("player registration is disabled: the tenant has reached its registered-player limit")
			}
			return nil, serverError(ctx, "signup: tx", err)
		}

		if existingAccount {
			// Uniform 202 whether the email is new or already in use, so the
			// response status does not disclose which (account-enumeration oracle). The "you already have an account"
			// hint goes to the address itself, which only the legitimate owner
			// can read. The per-recipient cooldown stops a hostile caller from
			// turning repeated duplicate signups into an email flood.
			if d.Mailer != nil && noticeThrottleAllows(ctx, d, projectID, in.Body.Email) {
				existing := mailer.Message{
					From: d.MailFrom, To: []string{in.Body.Email},
					Subject: "Your GG Scale account",
					Body:    "Someone tried to sign up using this email. If that was you, sign in directly — your account already exists.",
				}
				if err := d.Mailer.Send(ctx, existing); err != nil {
					slog.Error("signup: existing-account mailer", "error", err)
				}
			}
			return nil, nil
		}
		if inCooldown {
			// The pending signup keeps its code; /v1/auth/verify/resend
			// mints a new one.
			return nil, nil
		}
		if inserted {
			d.Metrics.Signup(observability.SignupPlayer)
		}

		if d.Mailer != nil {
			msg := mailer.Message{
				From: d.MailFrom, To: []string{in.Body.Email},
				Subject: mailerVerifySubject,
				Body:    fmt.Sprintf(mailerVerifyBodyTmpl, code),
			}
			if err := d.Mailer.Send(ctx, msg); err != nil {
				slog.Error("signup: mailer", "error", err)
				// Only a brand-new row may be swept on undeliverable mail. A
				// refreshed row pre-existed this request, so deleting it would
				// drop another signup's pending account.
				if inserted {
					if delErr := deleteUndeliveredEmailPlayer(context.WithoutCancel(ctx), d, playerID, codeHash); delErr != nil {
						slog.Error("signup: delete undelivered player", "error", delErr)
					}
				}
				// Still the uniform 202: a duplicate signup answers 202 even when
				// its notice is not sent, so a 503 here would show which emails
				// are new. The player gets no code and signs up again.
			}
		}

		return nil, nil
	}
}

// authVerify accepts {email, code} and flips the player to verified when the
// code matches. Wrong guesses burn the per-code attempt budget (the bump is
// committed even though the request fails); the lifetime budget survives
// resends and trips a 24h lock. Already-verified accounts get the same uniform
// 400 as unknown emails: once verified the code hash is cleared, so no code can
// be checked, and a distinguishable 200 would confirm "this email is a verified
// account here" (and leak its player_id) to any publishable-key holder —
// undoing the anti-enumeration cost signup and login already pay.
// challengeState is the column-family-agnostic view of an emailed-code
// challenge (email verification, password reset).
type challengeState struct {
	ID          int64
	CodeHash    []byte
	Salt        []byte
	ExpiresAt   pgtype.Timestamptz
	LockedUntil pgtype.Timestamptz
}

// checkCodeChallenge runs the guard sequence both challenge families share:
// lockout, missing/expired challenge, atomic attempt reservation, the
// lifetime-cap lockout trip, and the constant-time compare. Contract: when
// locked or badCode is true the surrounding transaction must COMMIT so the
// attempt bump / lock survives (see authVerify for why); a non-nil err is an
// errVerify* sentinel or a query error and rolls back. reserve returns the
// lifetime attempt count (pgx.ErrNoRows at the per-code cap). clearLock
// restarts the lifetime budget once a lockout has expired — without it the
// reserve below would re-trip the cap on the old count before the compare,
// locking the account forever.
func checkCodeChallenge(ctx context.Context, key []byte, s challengeState, code string, now time.Time,
	reserve func(context.Context, int64, int32) (int32, error),
	lock func(context.Context, int64, pgtype.Timestamptz) error,
	clearLock func(context.Context, int64) error,
) (locked, badCode bool, err error) {
	if s.LockedUntil.Valid {
		if verifycode.AccountLocked(s.LockedUntil.Time, now) {
			return false, false, errVerifyAccountLocked
		}
		if cerr := clearLock(ctx, s.ID); cerr != nil {
			return false, false, cerr
		}
	}
	if len(s.Salt) == 0 || len(s.CodeHash) == 0 {
		return false, false, errVerifyExpired
	}
	if verifycode.Expired(s.ExpiresAt.Time, now) {
		return false, false, errVerifyExpired
	}
	lifetime, err := reserve(ctx, s.ID, int32(verifycode.MaxAttempts))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, errVerifyExhausted
		}
		return false, false, err
	}
	if verifycode.LifetimeExhausted(int(lifetime)) {
		until := pgtype.Timestamptz{Time: now.Add(verifycode.LockoutDuration), Valid: true}
		if lerr := lock(ctx, s.ID, until); lerr != nil {
			return false, false, lerr
		}
		return true, false, nil
	}
	if subtle.ConstantTimeCompare(verifycode.HashCode(key, s.Salt, code), s.CodeHash) != 1 {
		return false, true, nil
	}
	return false, false, nil
}

func authVerify(d Deps) func(context.Context, *verifyInput) (*verifyOutput, error) {
	return func(ctx context.Context, in *verifyInput) (*verifyOutput, error) {
		projectID, _, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}
		// The same uniform 400 as a wrong code: a format error says nothing
		// about the account, and one message keeps the answers alike.
		if !validPassword(in.Body.Password) {
			d.Metrics.Verification(observability.VerifyInvalid)
			return nil, huma.Error400BadRequest("invalid email or code")
		}
		now := apiNow(d)

		var (
			playerID           int64
			badCode            bool
			lockedAfterAttempt bool
		)
		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			email := in.Body.Email
			row, err := q.GetPlayerVerificationState(ctx, sqlcgen.GetPlayerVerificationStateParams{
				ProjectID: projectID,
				Email:     &email,
			})
			if err != nil {
				return err
			}
			if row.EmailVerifiedAt.Valid {
				return errVerifyBadCode
			}
			// A wrong code / lockout trip must COMMIT, not error out: an
			// error would roll the attempt bump back with the rest of the
			// tx, handing an attacker unlimited guesses at the 10^6 code
			// space. The 400/429 is raised from the flags after commit.
			var cerr error
			lockedAfterAttempt, badCode, cerr = checkCodeChallenge(ctx, d.EmailVerifySigningKey, challengeState{
				ID:          row.ID,
				CodeHash:    row.EmailVerificationCodeHash,
				Salt:        row.EmailVerificationSalt,
				ExpiresAt:   row.EmailVerificationExpiresAt,
				LockedUntil: row.EmailVerificationLockedUntil,
			}, in.Body.Code, now,
				func(ctx context.Context, id int64, max int32) (int32, error) {
					r, rerr := q.ReservePlayerVerifyAttempt(ctx, sqlcgen.ReservePlayerVerifyAttemptParams{
						ID: id, MaxAttempts: max,
					})
					if rerr != nil {
						return 0, rerr
					}
					return r.EmailVerificationLifetimeAttempts, nil
				},
				func(ctx context.Context, id int64, until pgtype.Timestamptz) error {
					return q.LockPlayerVerification(ctx, sqlcgen.LockPlayerVerificationParams{
						ID: id, LockedUntil: until,
					})
				},
				q.ClearPlayerVerificationLock)
			if cerr != nil {
				return cerr
			}
			if lockedAfterAttempt || badCode {
				return nil
			}
			var newHash []byte
			if row.SignupPending {
				// Any caller can sign up for an address, so the stored
				// password proves nothing. The code is the proof: the
				// password sent with it becomes the password (AUTH-1).
				if newHash, err = bcrypt.GenerateFromPassword([]byte(in.Body.Password), bcryptCost); err != nil {
					return fmt.Errorf("verify: bcrypt: %w", err)
				}
			} else if bcrypt.CompareHashAndPassword(row.PasswordHash, []byte(in.Body.Password)) != nil {
				// The row has a session (link, profile change): only the
				// player who set its password may verify it. The mismatch
				// commits, so the attempt stays spent. A NULL hash never
				// matches.
				badCode = true
				return nil
			}
			if err := q.MarkPlayerVerified(ctx, sqlcgen.MarkPlayerVerifiedParams{ID: row.ID, PasswordHash: newHash}); err != nil {
				return err
			}
			// A proven email also links the global account layer (display
			// names, friends) — the in-client counterpart of the hosted
			// invite-accept flow.
			if err := attachVerifiedAccount(ctx, q, projectID, row.ID, email); err != nil {
				return err
			}
			playerID = row.ID
			return auditlog.Write(ctx, tx, row.ID, "auth.verify", "", nil)
		})
		switch {
		case errors.Is(err, pgx.ErrNoRows), errors.Is(err, errVerifyBadCode), errors.Is(err, errVerifyExpired):
			d.Metrics.Verification(observability.VerifyInvalid)
			return nil, huma.Error400BadRequest("invalid email or code")
		case errors.Is(err, errVerifyExhausted):
			d.Metrics.Verification(observability.VerifyThrottled)
			return nil, huma.Error429TooManyRequests("too many attempts")
		case errors.Is(err, errVerifyAccountLocked):
			d.Metrics.Verification(observability.VerifyThrottled)
			return nil, huma.Error429TooManyRequests("account locked, contact support")
		case err != nil:
			return nil, serverError(ctx, "verify: tx", err)
		}
		if lockedAfterAttempt {
			d.Metrics.Verification(observability.VerifyThrottled)
			return nil, huma.Error429TooManyRequests("account locked, contact support")
		}
		if badCode {
			d.Metrics.Verification(observability.VerifyInvalid)
			return nil, huma.Error400BadRequest("invalid email or code")
		}

		d.Metrics.Verification(observability.VerifyOK)
		return &verifyOutput{Body: verifyResult{PlayerID: playerID, Verified: true}}, nil
	}
}

func authLogin(d Deps) func(context.Context, *loginInput) (*sessionOutput, error) {
	return func(ctx context.Context, in *loginInput) (*sessionOutput, error) {
		if !validPassword(in.Body.Password) {
			return nil, huma.Error401Unauthorized("invalid credentials")
		}

		projectID, tenantID, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}

		refreshToken, err := webutil.RandomHex("", 32)
		if err != nil {
			return nil, serverError(ctx, "login: refresh rand", err)
		}
		now := apiNow(d)
		var playerID, sessionEpoch int64
		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			email := in.Body.Email
			row, err := q.GetPlayerByEmail(ctx, sqlcgen.GetPlayerByEmailParams{
				ProjectID: projectID,
				Email:     &email,
			})
			if err != nil {
				return err
			}
			if bcrypt.CompareHashAndPassword(row.PasswordHash, []byte(in.Body.Password)) != nil {
				return errBadCredentials
			}
			// Email verification gate: checked only after the password matches so
			// an attacker can't probe verification state without valid credentials.
			if !row.EmailVerifiedAt.Valid {
				return errEmailUnverified
			}
			if err := playerBanCheck(ctx, q, row.ID); err != nil {
				return err
			}
			playerID = row.ID
			if sessionEpoch, err = playerEpoch(ctx, q, row.ID); err != nil {
				return err
			}
			if err := insertSession(ctx, tx, projectID, row.ID, refreshToken, now); err != nil {
				return err
			}
			return auditlog.Write(ctx, tx, row.ID, "auth.login", strconv.FormatInt(row.ID, 10), nil)
		})
		if errors.Is(err, pgx.ErrNoRows) {
			_ = bcrypt.CompareHashAndPassword(dummyBcryptHash, []byte(in.Body.Password))
			d.Metrics.Login(observability.SurfaceAPI, observability.LoginInvalid)
			return nil, huma.Error401Unauthorized("invalid credentials")
		}
		if errors.Is(err, errBadCredentials) {
			d.Metrics.Login(observability.SurfaceAPI, observability.LoginInvalid)
			return nil, huma.Error401Unauthorized("invalid credentials")
		}
		if errors.Is(err, errEmailUnverified) {
			d.Metrics.Login(observability.SurfaceAPI, observability.LoginUnverified)
			return nil, huma.Error403Forbidden("email not verified")
		}
		if errors.Is(err, errPlayerBanned) {
			d.Metrics.Login(observability.SurfaceAPI, observability.LoginLocked)
			return nil, huma.Error403Forbidden("account banned")
		}
		if err != nil {
			return nil, serverError(ctx, "login: tx", err)
		}
		d.Metrics.Login(observability.SurfaceAPI, observability.LoginOK)

		return mintSession(ctx, d, "login", auth.Claims{
			PlayerID: playerID, TenantID: tenantID, ProjectID: projectID,
			SessionEpoch: sessionEpoch,
			ExpiresAt:    now.Add(accessTokenTTL),
		}, refreshToken)
	}
}

// authRefresh rotates the refresh token and issues a new access token.
func authRefresh(d Deps) func(context.Context, *refreshInput) (*sessionOutput, error) {
	return func(ctx context.Context, in *refreshInput) (*sessionOutput, error) {
		projectID, tenantID, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}
		oldHash := sha256.Sum256([]byte(in.Body.RefreshToken))
		newRefresh, err := webutil.RandomHex("", 32)
		if err != nil {
			return nil, serverError(ctx, "refresh: rand", err)
		}
		now := apiNow(d)

		var (
			playerID, sessionEpoch int64
			reuseDetected          bool
		)
		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			row, err := q.GetSessionByRefreshHash(ctx, sqlcgen.GetSessionByRefreshHashParams{
				ProjectID:   projectID,
				RefreshHash: oldHash[:],
			})
			if err != nil {
				return err
			}
			if row.RevokedAt.Valid {
				// Replaying a token revoked by *rotation* means it was
				// captured — the legitimate client already rotated past it.
				// Treat it as theft: revoke every live session for the player
				// and bump the epoch so outstanding access tokens die at the
				// gate immediately. (A client that lost the rotation response
				// and retries the old token trips this too and must re-auth —
				// the accepted cost of reuse detection.) A token revoked by
				// logout is a benign stale retry and falls through to the plain
				// 401 below. The mitigation must COMMIT, so we set a flag and
				// return nil (an error would roll it back) and surface the
				// opaque 401 after.
				if row.RevokedReason != nil && *row.RevokedReason == sessionRevokedRotated {
					if _, err := q.RevokeActivePlayerSessions(ctx, sqlcgen.RevokeActivePlayerSessionsParams{
						ProjectID: row.ProjectID,
						PlayerID:  row.PlayerID,
					}); err != nil {
						return err
					}
					if err := q.BumpPlayerSessionEpoch(ctx, row.PlayerID); err != nil {
						return err
					}
					if err := cacheinvalidation.NotifySessionEpochs(ctx, tx, row.PlayerID); err != nil {
						return err
					}
					playerID = row.PlayerID
					reuseDetected = true
					return auditlog.Write(ctx, tx, row.PlayerID, "auth.refresh_reuse", "", nil)
				}
				return errSessionRevoked
			}
			if row.ExpiresAt.Time.Before(now) {
				return errSessionRevoked
			}
			if err := playerBanCheck(ctx, q, row.PlayerID); err != nil {
				return err
			}
			playerID = row.PlayerID
			if sessionEpoch, err = playerEpoch(ctx, q, row.PlayerID); err != nil {
				return err
			}
			revokedRows, err := q.RevokeSession(ctx, row.ID)
			if err != nil {
				return err
			}
			if revokedRows == 0 {
				return errSessionRevoked
			}
			if err := insertSession(ctx, tx, row.ProjectID, row.PlayerID, newRefresh, now); err != nil {
				return err
			}
			return auditlog.Write(ctx, tx, row.PlayerID, "auth.refresh", "", nil)
		})
		if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errSessionRevoked) {
			return nil, huma.Error401Unauthorized("invalid refresh")
		}
		if errors.Is(err, errPlayerBanned) {
			return nil, huma.Error403Forbidden("account banned")
		}
		if err != nil {
			return nil, serverError(ctx, "refresh: tx", err)
		}
		if reuseDetected {
			dropCachedEpochs(d, playerID)
			return nil, huma.Error401Unauthorized("invalid refresh")
		}

		return mintSession(ctx, d, "refresh", auth.Claims{
			PlayerID: playerID, TenantID: tenantID, ProjectID: projectID,
			SessionEpoch: sessionEpoch,
			ExpiresAt:    now.Add(accessTokenTTL),
		}, newRefresh)
	}
}

func authLogout(d Deps) func(context.Context, *logoutInput) (*struct{}, error) {
	return func(ctx context.Context, in *logoutInput) (*struct{}, error) {
		hash := sha256.Sum256([]byte(in.Body.RefreshToken))
		err := d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			playerID, err := q.RevokeSessionByRefreshHash(ctx, hash[:])
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					// Unknown or already-revoked refresh token. Treat the
					// logout as a no-op rather than 500 — the client's
					// goal (no live session for this token) is satisfied.
					return nil
				}
				return err
			}
			return auditlog.Write(ctx, tx, playerID, "auth.logout", "", nil)
		})
		if err != nil {
			return nil, serverError(ctx, "logout: tx", err)
		}
		return nil, nil
	}
}

// authCustomToken accepts a tenant-signed JWT carrying an external_id; ggscale
// verifies and mints a session for that user.
func authCustomToken(d Deps) func(context.Context, *customTokenInput) (*sessionOutput, error) {
	return func(ctx context.Context, in *customTokenInput) (*sessionOutput, error) {
		projectID, tenantID, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}
		refreshTok, err := webutil.RandomHex("", 32)
		if err != nil {
			return nil, serverError(ctx, "custom-token: rand", err)
		}
		now := apiNow(d)

		var playerID, sessionEpoch int64
		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			pemKey, err := q.GetTenantCustomTokenPublicKey(ctx)
			if err != nil {
				return err
			}
			if pemKey == "" {
				return errCustomTokenNotConfigured
			}
			// The control panel validates keys on write, so a bad stored key
			// is operator-corrupted state (raw SQL), not a client fault.
			pub, err := customtoken.ParsePublicKey(pemKey)
			if err != nil {
				return fmt.Errorf("stored custom-token public key invalid: %w", err)
			}
			parsed, err := parseCustomToken(in.Body.Token, pub, now)
			if err != nil {
				return err
			}
			playerID, sessionEpoch, err = signInExternalPlayer(ctx, tx, projectID, parsed.External, "auth.custom_token", refreshTok, now)
			return err
		})
		switch {
		case errors.Is(err, errCustomTokenNotConfigured):
			return nil, huma.Error400BadRequest("custom-token not configured for this tenant")
		case errors.Is(err, errCustomTokenInvalid):
			return nil, huma.Error401Unauthorized("invalid custom token")
		case errors.Is(err, errPlayerBanned):
			return nil, huma.Error403Forbidden("account banned")
		case isPlayerQuotaError(err):
			d.Metrics.QuotaRejection(quota.AxisPlayers)
			return nil, huma.Error403Forbidden("player creation is disabled: the tenant has reached its registered-player limit")
		case err != nil:
			return nil, serverError(ctx, "custom-token: tx", err)
		}

		return mintSession(ctx, d, "custom-token", auth.Claims{
			PlayerID: playerID, TenantID: tenantID, ProjectID: projectID,
			SessionEpoch: sessionEpoch,
			ExpiresAt:    now.Add(accessTokenTTL),
		}, refreshTok)
	}
}

// signInExternalPlayer is the shared external-identity sign-in body used by
// the custom-token and Steam handlers, inside the caller's auth transaction:
// get-or-create the player by external id (respecting the tenant's player
// quota), enforce bans, read the session epoch, audit, persist the refresh
// session, and reserve a quota slot when the player is fresh.
func signInExternalPlayer(ctx context.Context, tx pgx.Tx, projectID int64, externalID, auditAction, refreshTok string, now time.Time) (playerID, sessionEpoch int64, err error) {
	q := sqlcgen.New(tx)
	qc, err := playerQuotaContext(ctx, q)
	if err != nil {
		return 0, 0, err
	}
	existing, err := q.GetPlayerByExternalID(ctx, sqlcgen.GetPlayerByExternalIDParams{
		ProjectID: projectID, ExternalID: externalID,
	})
	created := false
	switch {
	case err == nil:
		playerID = existing.ID
	case errors.Is(err, pgx.ErrNoRows):
		if err := checkPlayerQuotaSnapshot(qc); err != nil {
			return 0, 0, err
		}
		row, err := q.UpsertPlayerByExternalID(ctx, sqlcgen.UpsertPlayerByExternalIDParams{
			ProjectID: projectID, ExternalID: externalID,
		})
		if err != nil {
			return 0, 0, fmt.Errorf("upsert player: %w", err)
		}
		playerID = row.ID
		created = row.Inserted
	default:
		return 0, 0, fmt.Errorf("find player: %w", err)
	}
	if err := playerBanCheck(ctx, q, playerID); err != nil {
		return 0, 0, err
	}
	if sessionEpoch, err = playerEpoch(ctx, q, playerID); err != nil {
		return 0, 0, err
	}
	// The external id is chosen by the developer and can be an address, so
	// the row names the player by id.
	if err := auditlog.Write(ctx, tx, playerID, auditAction, strconv.FormatInt(playerID, 10), nil); err != nil {
		return 0, 0, err
	}
	if err := insertSession(ctx, tx, projectID, playerID, refreshTok, now); err != nil {
		return 0, 0, err
	}
	if created {
		if err := reservePlayerSlot(ctx, q, qc); err != nil {
			return 0, 0, err
		}
	}
	return playerID, sessionEpoch, nil
}

// parseCustomToken verifies a tenant-signed custom token against the tenant's
// public key and returns its claims. Every validation failure collapses to
// errCustomTokenInvalid so the wire can't distinguish a bad signature from an
// expired or wrong-audience token. The accepted algorithm is pinned by the
// stored key's type — EdDSA for Ed25519, RS256 for RSA — blocking alg=none
// and algorithm-confusion attacks. The parser requires exp, checks aud, and
// allows a small clock skew; the explicit future-iat guard rejects tokens
// minted further ahead than that leeway (a clock fault or a forged token).
func parseCustomToken(tokenStr string, pub crypto.PublicKey, now time.Time) (*customTokenClaims, error) {
	var method string
	switch pub.(type) {
	case ed25519.PublicKey:
		method = jwt.SigningMethodEdDSA.Alg()
	case *rsa.PublicKey:
		method = jwt.SigningMethodRS256.Alg()
	default:
		return nil, errCustomTokenInvalid
	}
	parsed := &customTokenClaims{}
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{method}),
		jwt.WithExpirationRequired(),
		jwt.WithAudience(customTokenAudience),
		jwt.WithLeeway(30*time.Second),
	)
	if _, err := parser.ParseWithClaims(tokenStr, parsed, func(*jwt.Token) (any, error) {
		return pub, nil
	}); err != nil {
		return nil, errCustomTokenInvalid
	}
	if parsed.External == "" {
		return nil, errCustomTokenInvalid
	}
	if parsed.IssuedAt != nil && parsed.IssuedAt.After(now.Add(5*time.Minute)) {
		return nil, errCustomTokenInvalid
	}
	return parsed, nil
}

type customTokenClaims struct {
	jwt.RegisteredClaims
	External string `json:"external_id"`
}

// customTokenAudience is the required aud claim on tenant-signed custom
// tokens. Pinning aud prevents a token issued for another system that
// happens to share the secret from being replayed against ggscale.
const customTokenAudience = "ggscale-custom-token" //nolint:gosec // aud claim value, not a credential

var (
	errBadCredentials           = errors.New("auth: bad credentials")
	errSessionRevoked           = errors.New("auth: session revoked or expired")
	errPlayerBanned             = errors.New("auth: player banned in tenant")
	errEmailUnverified          = errors.New("auth: email not verified")
	errAdminDeleteRequest       = errors.New("auth: deletion requested by admin")
	errCustomTokenNotConfigured = errors.New("auth: custom token public key not set")
	errCustomTokenInvalid       = errors.New("auth: custom token invalid")
	errVerifyBadCode            = errors.New("auth: bad verification code")
	errVerifyExpired            = errors.New("auth: verification code expired")
	errVerifyExhausted          = errors.New("auth: verification attempts exhausted")
	errVerifyAccountLocked      = errors.New("auth: account locked after too many verification attempts")
)

// sessionRevokedRotated is the sessions.revoked_reason value auth.sql writes
// when a refresh token is superseded by rotation (RevokeSession). authRefresh
// reads it to tell a replayed rotated token (reuse/theft) from a logged-out
// one; the 'logout' and 'reuse_detected' values are only ever written in SQL,
// never read here.
const sessionRevokedRotated = "rotated"

// dummyBcryptHash is a valid bcryptCost=12 hash used to flatten login timing
// when the email lookup misses. Without this, /v1/auth/login returns ~5ms on
// unknown emails versus ~250ms on known emails, leaking enumeration.
var dummyBcryptHash = mustGenerateDummyHash()

func mustGenerateDummyHash() []byte {
	h, err := bcrypt.GenerateFromPassword([]byte("dummy-password-for-timing-equalisation"), bcryptCost)
	if err != nil {
		panic(err)
	}
	return h
}

// noticeThrottleAllows reports whether a duplicate-signup notice may be sent to
// email now, recording the send in the shared cache when it returns true. The
// window is per (project, email); the email is hashed so no address sits in a
// cache key. With no cache wired (d.Cache == nil) it always allows, so
// zero-config self-host still notifies — it just forgoes the throttle. Any
// cache error fails open (send) rather than dropping a legitimate notice; a
// race between two concurrent duplicates sends at most one extra, which is
// harmless.
func noticeThrottleAllows(ctx context.Context, d Deps, projectID int64, email string) bool {
	if d.Cache == nil {
		return true
	}
	// The player row is matched without case (citext), so the key is too.
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	key := fmt.Sprintf("signup-notice:%d:%x", projectID, sum[:])
	if v, err := d.Cache.Get(ctx, key); err == nil && v != nil {
		return false
	}
	_ = d.Cache.Set(ctx, key, []byte{1}, signupNoticeCooldown)
	return true
}

// pinnedProject extracts the project and tenant IDs the API-key middleware
// pinned onto ctx. Every /v1/auth handler needs the project pin; returning
// the shared 400 keeps the "api key has no project pin" contract identical
// across sites. The tenant is guaranteed present by the tenant middleware
// that fronts these routes, so its lookup error is intentionally discarded.
func pinnedProject(ctx context.Context) (projectID, tenantID int64, err error) {
	projectID, ok := db.ProjectFromContext(ctx)
	if !ok {
		return 0, 0, huma.Error400BadRequest("api key has no project pin")
	}
	tenantID, _ = db.TenantFromContext(ctx)
	return projectID, tenantID, nil
}

// playerBanCheck returns errPlayerBanned when the player is banned in the
// current tenant, nil when not, or the underlying error. IsPlayerBannedByTenant
// returns a row (nil error) IFF a ban exists, so the nil-error branch is the
// "banned" case — inverted from the usual Go idiom, which is exactly why it
// lives behind one audited helper rather than being retyped at each call site.
func playerBanCheck(ctx context.Context, q *sqlcgen.Queries, playerID int64) error {
	if _, err := q.IsPlayerBannedByTenant(ctx, playerID); err == nil {
		return errPlayerBanned
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}

func playerQuotaContext(ctx context.Context, q *sqlcgen.Queries) (sqlcgen.GetTenantQuotaContextRow, error) {
	qc, err := q.GetTenantQuotaContext(ctx)
	if err != nil {
		return sqlcgen.GetTenantQuotaContextRow{}, fmt.Errorf("tenant quota context: %w", err)
	}
	return qc, nil
}

// checkPlayerQuotaSnapshot cheaply rejects an at-cap tenant before any insert
// work, from the lock-free quota-context snapshot. A no-op for unenforced
// tenants (zero-config self-host stays uncapped). The authoritative gate is
// reservePlayerSlot — a concurrent create can invalidate this snapshot,
// never the reservation.
func checkPlayerQuotaSnapshot(qc sqlcgen.GetTenantQuotaContextRow) error {
	if !qc.EnforceQuotas {
		return nil
	}
	limits, err := playerLimits(qc)
	if err != nil {
		return err
	}
	return limits.CheckPlayers(qc.PlayerCount)
}

// freeUnprovenEmail runs when signup found the address on a row it may not
// refresh. An unproven address on a row that signup did not make (link,
// profile change) is taken off that row, so signup can make its own player:
// that row has a session, and a verify would give the session the account.
// free is false for a verified account (existing) and for a pending signup
// inside its cooldown.
func freeUnprovenEmail(ctx context.Context, tx pgx.Tx, projectID int64, email string) (free, existing bool, err error) {
	q := sqlcgen.New(tx)
	st, err := q.GetPlayerVerificationState(ctx, sqlcgen.GetPlayerVerificationStateParams{
		ProjectID: projectID, Email: &email,
	})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, false, nil
	case err != nil:
		return false, false, fmt.Errorf("signup: read pending row: %w", err)
	case st.EmailVerifiedAt.Valid:
		return false, true, nil
	case st.SignupPending:
		return false, false, nil
	}
	n, err := q.DetachUnverifiedPlayerEmail(ctx, st.ID)
	if err != nil {
		return false, false, fmt.Errorf("signup: detach email: %w", err)
	}
	if n == 0 {
		return false, true, nil
	}
	return true, false, auditlog.Write(ctx, tx, 0, "auth.email_detached", strconv.FormatInt(st.ID, 10), nil)
}

// deleteUndeliveredEmailPlayer removes a new player whose verification email
// failed and gives its slot back, so a retry is a fresh signup.
func deleteUndeliveredEmailPlayer(ctx context.Context, d Deps, playerID int64, codeHash []byte) error {
	return d.Pool.Q(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		n, err := q.DeleteUndeliveredEmailPlayer(ctx, sqlcgen.DeleteUndeliveredEmailPlayerParams{ID: playerID, ExpectedCodeHash: codeHash})
		if err != nil || n == 0 {
			return err
		}
		return q.ReleaseTenantPlayerSlots(ctx, n)
	})
}

// reservePlayerSlot atomically claims a registered-player slot via the
// conditional increment of tenants.player_count. Call it as the LAST
// statement before commit: the tenant-row lock is then held for a single
// round trip, so concurrent creates for one tenant no longer serialize
// across the whole transaction. It runs for unenforced tenants too — always
// admitted, but counted, so the counter stays exact if enforcement is ever
// flipped on.
func reservePlayerSlot(ctx context.Context, q *sqlcgen.Queries, qc sqlcgen.GetTenantQuotaContextRow) error {
	limits, err := playerLimits(qc)
	if err != nil {
		return err
	}
	rows, err := q.ReserveTenantPlayerSlot(ctx, limits.Players)
	if err != nil {
		return fmt.Errorf("reserve player slot: %w", err)
	}
	if rows == 0 {
		return &quota.ErrQuotaExceeded{Axis: quota.AxisPlayers, Limit: limits.Players, Current: qc.PlayerCount}
	}
	return nil
}

func playerLimits(qc sqlcgen.GetTenantQuotaContextRow) (quota.Limits, error) {
	return quota.ResolveSnapshot(int(qc.Tier), qc.Overrides)
}

func isPlayerQuotaError(err error) bool {
	var qe *quota.ErrQuotaExceeded
	return errors.As(err, &qe) && qe.Axis == quota.AxisPlayers
}

// playerEpoch reads the player's session epoch, widening the generated int32
// column to the int64 the JWT claim carries.
func playerEpoch(ctx context.Context, q *sqlcgen.Queries, playerID int64) (int64, error) {
	ep, err := q.GetPlayerSessionEpoch(ctx, playerID)
	return int64(ep), err
}

// mintSession signs an access token for claims and packages it with
// refreshToken into the shared session response. op labels the 500 log line
// on a signing failure. Reading PlayerID and ExpiresAt back off claims keeps
// the response body and the signed token from ever disagreeing.
func mintSession(ctx context.Context, d Deps, op string, claims auth.Claims, refreshToken string) (*sessionOutput, error) {
	accessToken, err := d.Signer.Sign(claims)
	if err != nil {
		return nil, serverError(ctx, op+": sign", err)
	}
	return &sessionOutput{Body: sessionResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		PlayerID:     claims.PlayerID,
		ExpiresAt:    claims.ExpiresAt.UTC().Format(time.RFC3339),
	}}, nil
}

func insertSession(ctx context.Context, tx pgx.Tx, projectID, playerID int64, refreshToken string, now time.Time) error {
	q := sqlcgen.New(tx)
	sum := sha256.Sum256([]byte(refreshToken))
	_, err := q.CreateSession(ctx, sqlcgen.CreateSessionParams{
		ProjectID:   projectID,
		PlayerID:    playerID,
		RefreshHash: sum[:],
		ExpiresAt:   pgtype.Timestamptz{Time: now.Add(refreshTokenTTL), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("insert session: %w", err)
	}
	return nil
}

// writeJSON is the last raw JSON writer, used only by the verify body-callback
// (which owns its response entirely to keep the opaque-401 shape).
func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	//nolint:gosec // gosec G117 false-positive: handler contract is to return tokens.
	_ = json.NewEncoder(w).Encode(body)
}

func validateEmail(s string) bool {
	_, err := webutil.ValidateEmail(s)
	return err == nil
}

func validPassword(s string) bool {
	return len(s) >= 8 && len(s) <= maxPasswordBytes
}
