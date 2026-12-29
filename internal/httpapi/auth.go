package httpapi

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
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
	"github.com/automoto/gg-scale/internal/playerauth"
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
	mailerVerifyBodyTmpl = "Your GG Scale verification code is %s (valid 15 minutes). Type it only in the game where you asked for it. Do not type it anywhere else, and do not give it to anyone."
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
	Code  string `json:"code" minLength:"8" maxLength:"8" pattern:"^[0-9]{8}$" example:"48291357"`
	// Password becomes the password of a new player, or of a signed-in player
	// that has none. A signed-in player that has a password sends that one.
	Password string `json:"password" minLength:"1" example:"correct-horse-battery-staple"`
	// A signed-in player that has no password and signs in with Steam or a
	// custom token proves that identity again with one of these.
	SteamTicket string `json:"steam_ticket,omitempty" maxLength:"8192" pattern:"^[0-9a-fA-F]+$" doc:"A fresh Steamworks session ticket. Necessary when the signed-in player signs in with Steam and has no password."`
	CustomToken string `json:"custom_token,omitempty" maxLength:"8192" doc:"A fresh custom token for the signed-in player. Necessary when that player signs in with a custom token and has no password."`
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
// operations (signup, login; verify is in registerAuthVerifyRoute); the
// router mounts them behind the fixed per-IP limiter. The operations that
// can mail a code go on codeMail, the API of the group that also has the
// code-mail limit.
func registerAuthPasswordRoutes(api, codeMail huma.API, d Deps) {
	registerAuthResetRoutes(api, codeMail, d)
	huma.Register(codeMail, huma.Operation{
		OperationID: "authSignup",
		Method:      http.MethodPost,
		Path:        "/v1/auth/signup",
		Summary:     "Sign up with email and password",
		Description: "Mails a verification code to the address. It creates no player " +
			"and stores no password: POST /v1/auth/verify with the code creates " +
			"the player, with the password sent there. Always answers 202 for a " +
			"valid body. An address that a player has gets a sign-in notice. " +
			"While a code is live for the address, nothing is sent; POST " +
			"/v1/auth/verify/resend mails a new code.",
		Tags:          []string{"Authentication"},
		Security:      apiKeySecurity,
		DefaultStatus: http.StatusAccepted,
		Middlewares:   huma.Middlewares{refuseSignupWhenDisabled(codeMail, d)},
	}, authSignup(d))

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

// registerAuthVerifyRoute is apart from the other password routes: the router
// mounts it behind the optional session middleware.
func registerAuthVerifyRoute(api huma.API, d Deps) {
	huma.Register(api, huma.Operation{
		OperationID: "authVerify",
		Method:      http.MethodPost,
		Path:        "/v1/auth/verify",
		Summary:     "Verify an email address with a code",
		Description: "Redeems the code from the verification email. The code proves the " +
			"address; the request says who gets it. With no X-Session-Token it " +
			"creates a new player with this email and password (a signup: 403 " +
			"while player signup is disabled or at the registered-player " +
			"limit). With X-Session-Token the email goes on the signed-in " +
			"player: a player with no email, no password and no account also " +
			"gets this password; a player that has a password must send its " +
			"current password. A signed-in player that signs in with Steam or " +
			"a custom token and has no password proves that identity again: " +
			"it sends a fresh steam_ticket or custom_token (400 when absent, " +
			"403 when it is for a different player). A session token that is " +
			"not valid gets 401. A " +
			"wrong code and a wrong password get the same 400, and both count " +
			"against the attempt limit of the address. A proven email makes a " +
			"GG Scale player account when the address has none, and links the " +
			"player to it. When a player account exists for the address, the " +
			"player is not linked: an invite from the studio links it. When " +
			"that player account is banned in the tenant, the verify gets 403 " +
			"and changes nothing.",
		Tags:        []string{"Authentication"},
		Security:    optionalPlayerSecurity,
		Middlewares: huma.Middlewares{refuseSignupWhenDisabled(api, d)},
	}, authVerify(d))
}

// registerAuthTokenRoutes registers the non-bcrypt /v1/auth/*
// operations; the router mounts them behind the tier-scaled
// per-(tenant, IP) limiter (see ratelimit.NewTokenIPLimiter). Anonymous
// sign-in goes on anonymous, the API of the group that also has its own
// limit.
func registerAuthTokenRoutes(api, anonymous huma.API, d Deps) {
	huma.Register(anonymous, huma.Operation{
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
			"the player on first sign-in. A new external_id must not start " +
			"with steam:, or be anon_ or user_ followed by 32 hex characters " +
			"(400): those are the identities that Steam and GG Scale make. A " +
			"token opens only a custom-token player: the external_id of a " +
			"Steam, anonymous, or email player is a 403.",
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
		sess, err := makeSession()
		if err != nil {
			return nil, serverError(ctx, "anonymous: refresh rand", err)
		}

		now := apiNow(d)
		accessExpiresAt := now.Add(accessTokenTTL)
		var playerID int64
		err = d.tenantTx(ctx, func(tx pgx.Tx) error {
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
			if err := insertSession(ctx, tx, projectID, user.ID, user.SessionGeneration, sess, now); err != nil {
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
			LoginID:   sess.loginID,
			ExpiresAt: accessExpiresAt,
		})
		if err != nil {
			return nil, serverError(ctx, "anonymous: sign", err)
		}

		return &anonymousOutput{Body: anonymousResponse{
			AccessToken: accessToken, RefreshToken: sess.refreshToken,
			PlayerID: playerID, ExternalID: externalID,
			ExpiresAt: accessExpiresAt.UTC().Format(time.RFC3339),
		}}, nil
	}
}

// refuseSignupWhenDisabled answers 403 before the body is parsed, so a
// malformed body cannot get a different status while signup is off. A request
// that the session middleware admitted is not a signup: verify with a session
// changes that player and creates none. Signup has no session middleware, so
// it is always refused.
func refuseSignupWhenDisabled(api huma.API, d Deps) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		if _, signedIn := playerauth.IDFromContext(ctx.Context()); !d.PlayerSignupDisabled || signedIn {
			next(ctx)
			return
		}
		_ = huma.WriteErr(api, ctx, http.StatusForbidden, "player signup is disabled")
	}
}

// authSignup only mints a challenge for the address. The password is checked
// for format: the one sent with the code in verify is the one that counts.
func authSignup(d Deps) func(context.Context, *signupInput) (*struct{}, error) {
	return func(ctx context.Context, in *signupInput) (*struct{}, error) {
		if !normalizeEmail(&in.Body.Email) || !validPassword(in.Body.Password) {
			return nil, huma.Error400BadRequest("email or password invalid")
		}
		projectID, _, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}
		holder, err := mintUnlessProven(ctx, d, projectID, 0, in.Body.Email)
		if err != nil {
			return nil, serverError(ctx, "signup: tx", err)
		}
		// The same 202 as a new signup, so the status does not show that the
		// address has an account. The notice goes to the address; the
		// cooldown stops a flood.
		if holder != 0 && d.Mailer != nil && noticeThrottleAllows(ctx, d, projectID, in.Body.Email) {
			existing := mailer.Message{
				From: d.MailFrom, To: []string{in.Body.Email},
				Subject: "Your GG Scale account",
				Body:    "Someone tried to sign up using this email. If that was you, sign in directly — your account already exists. If you do not know the password, reset it.",
			}
			if err := d.Mailer.Send(ctx, existing); err != nil {
				slog.Error("signup: existing-account mailer", "error", err)
			}
		}
		return nil, nil
	}
}

// errPlayerMailCooldown rolls a mint back when the player that asked for it
// is inside its mail cooldown.
var errPlayerMailCooldown = errors.New("auth: player mail cooldown")

// mintUnlessProven mails a verification code to email. It does nothing when a
// player has the address as a proven email (it returns that player), when a
// code is live, or when the address is locked. forPlayer is the signed-in
// player that asks (link), or 0 (signup); a player gets one code mail in a
// minute.
func mintUnlessProven(ctx context.Context, d Deps, projectID, forPlayer int64, email string) (holder int64, err error) {
	now := apiNow(d)
	err = mintAndSendCode(ctx, d, email, mailerVerifySubject, mailerVerifyBodyTmpl,
		func(q *sqlcgen.Queries, codeHash, salt []byte) (bool, error) {
			var qerr error
			if holder, qerr = provenEmailPlayer(ctx, q, projectID, email); qerr != nil || holder != 0 {
				return false, qerr
			}
			minted, qerr := mintEmailChallenge(ctx, q, projectID, email, codeHash, salt, now)
			if qerr != nil || !minted || forPlayer == 0 {
				return minted, qerr
			}
			// The challenge first, then the player row: the order of verify.
			if ok, qerr := stampPlayerEmailMint(ctx, q, forPlayer, now); qerr != nil {
				return false, qerr
			} else if !ok {
				return false, errPlayerMailCooldown
			}
			return true, nil
		})
	if errors.Is(err, errPlayerMailCooldown) {
		err = nil
	}
	return holder, err
}

// stampPlayerEmailMint takes the one-minute mail slot of a player. false: the
// player is inside its cooldown.
func stampPlayerEmailMint(ctx context.Context, q *sqlcgen.Queries, playerID int64, now time.Time) (bool, error) {
	n, err := q.StampPlayerEmailMint(ctx, sqlcgen.StampPlayerEmailMintParams{
		ID:         playerID,
		Now:        pgtype.Timestamptz{Time: now, Valid: true},
		SentBefore: pgtype.Timestamptz{Time: now.Add(-verifycode.ResendCooldown), Valid: true},
	})
	return n > 0, err
}

// provenEmailPlayer returns the player that has email as a proven address,
// or 0.
func provenEmailPlayer(ctx context.Context, q *sqlcgen.Queries, projectID int64, email string) (int64, error) {
	id, err := q.GetPlayerIDByEmail(ctx, sqlcgen.GetPlayerIDByEmailParams{ProjectID: projectID, Email: &email})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// mintEmailChallenge stores a new code for email in one guarded statement, so
// parallel requests mail one code. false: a code is live or the address is
// locked, and the caller sends nothing.
func mintEmailChallenge(ctx context.Context, q *sqlcgen.Queries, projectID int64, email string, codeHash, salt []byte, now time.Time) (bool, error) {
	n, err := q.MintEmailChallenge(ctx, sqlcgen.MintEmailChallengeParams{
		ProjectID: projectID, Email: email, CodeHash: codeHash, Salt: salt,
		ExpiresAt: pgtype.Timestamptz{Time: now.Add(verifycode.CodeTTL), Valid: true},
		Now:       pgtype.Timestamptz{Time: now, Valid: true},
	})
	return n == 1, err
}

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

// authVerify redeems an emailed code. The code proves the address; the
// request says who gets it: a new player (no session), or the player of the
// session. Wrong guesses spend the budget of the address (the bump commits
// though the request fails); the lifetime budget survives resends and trips a
// 24h lock. Every refusal that is not a lock is the same 400.
func authVerify(d Deps) func(context.Context, *verifyInput) (*verifyOutput, error) {
	return func(ctx context.Context, in *verifyInput) (*verifyOutput, error) {
		projectID, tenantID, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}
		// The same 400 as a wrong code, so the answers stay alike.
		if !validPassword(in.Body.Password) {
			d.Metrics.Verification(observability.VerifyInvalid)
			return nil, huma.Error400BadRequest("invalid email or code")
		}
		me, signedIn := playerauth.IDFromContext(ctx)
		now := apiNow(d)
		normalizeEmail(&in.Body.Email)
		email := in.Body.Email
		// Before the code check: a refusal here spends no guess.
		var provenIdentity string
		sessionEpoch, _ := playerauth.SessionEpochFromContext(ctx)
		if signedIn {
			if provenIdentity, err = proveSessionIdentity(ctx, d, projectID, me, in.Body, now); err != nil {
				return nil, err
			}
		}

		var (
			playerID           int64
			badCode            bool
			lockedAfterAttempt bool
		)
		err = d.tenantTx(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			var qc sqlcgen.GetTenantQuotaContextRow
			if !signedIn {
				// Before the code check, so at the limit every code gets the
				// same 403.
				var err error
				if qc, err = playerQuotaContext(ctx, q); err != nil {
					return err
				}
				if err := checkPlayerQuotaSnapshot(qc); err != nil {
					return err
				}
			}
			ch, err := q.GetEmailChallenge(ctx, sqlcgen.GetEmailChallengeParams{ProjectID: projectID, Email: email})
			if err != nil {
				return err
			}
			// The account row first, then the challenge and the player: the
			// order of a ban and of a profile change. The other order
			// deadlocks.
			if err := q.LockPlayerAccountByEmail(ctx, email); err != nil {
				return err
			}
			// A wrong code / lockout trip must COMMIT, not error out: an
			// error would roll the attempt bump back with the rest of the
			// tx, handing an attacker unlimited guesses at the 10^8 code
			// space. The 400/429 is raised from the flags after commit.
			// The challenge has no id: its key is the address.
			var cerr error
			lockedAfterAttempt, badCode, cerr = checkCodeChallenge(ctx, d.EmailVerifySigningKey, challengeState{
				CodeHash:    ch.CodeHash,
				Salt:        ch.Salt,
				ExpiresAt:   ch.ExpiresAt,
				LockedUntil: ch.LockedUntil,
			}, in.Body.Code, now,
				func(ctx context.Context, _ int64, max int32) (int32, error) {
					return q.ReserveEmailChallengeAttempt(ctx, sqlcgen.ReserveEmailChallengeAttemptParams{
						ProjectID: projectID, Email: email, MaxAttempts: max,
					})
				},
				func(ctx context.Context, _ int64, until pgtype.Timestamptz) error {
					return q.LockEmailChallenge(ctx, sqlcgen.LockEmailChallengeParams{
						ProjectID: projectID, Email: email, LockedUntil: until,
					})
				},
				func(ctx context.Context, _ int64) error {
					return q.ClearEmailChallengeLock(ctx, sqlcgen.ClearEmailChallengeLockParams{
						ProjectID: projectID, Email: email, Now: pgtype.Timestamptz{Time: now, Valid: true},
					})
				})
			if cerr != nil {
				return cerr
			}
			if lockedAfterAttempt || badCode {
				return nil
			}
			var creds sqlcgen.GetPlayerAuthCredentialsRow
			if signedIn {
				if creds, err = q.GetPlayerAuthCredentials(ctx, me); err != nil {
					return err
				}
				// Before the challenge ends: the refusal commits, so the
				// attempt stays spent and a held code cannot be used to guess
				// the password.
				if !sessionMayTakeEmail(creds, in.Body.Password) {
					badCode = true
					return nil
				}
			}
			// 0 rows: a new code replaced the one that was compared, or
			// another request used it.
			n, err := q.DeleteEmailChallenge(ctx, sqlcgen.DeleteEmailChallengeParams{
				ProjectID: projectID, Email: email, CodeHash: ch.CodeHash,
			})
			if err != nil {
				return err
			}
			if n == 0 {
				badCode = true
				return nil
			}
			if _, err := q.ClearUnverifiedPlayerEmail(ctx, sqlcgen.ClearUnverifiedPlayerEmailParams{
				ProjectID: projectID, Email: &email,
			}); err != nil {
				return err
			}
			// A refused write is an error: the rollback keeps the challenge,
			// so the owner of the address can still use the code.
			playerID = me
			if signedIn {
				err = setProvenEmail(ctx, q, creds, sessionEpoch, provenIdentity, email, in.Body.Password)
			} else {
				playerID, err = createVerifiedPlayer(ctx, q, projectID, email, in.Body.Password)
			}
			if err != nil {
				return err
			}
			// A proven email makes a player account when the address has
			// none, and links the player to it (display names, friends).
			// When a player account exists, the player gets no link. A ban
			// of that account is an error: the rollback makes no player.
			if err := attachVerifiedAccount(ctx, q, tenantID, projectID, playerID, email); err != nil {
				return err
			}
			// The address of a purged player that was banned or disabled.
			if err := playerBanCheck(ctx, q, playerID); err != nil {
				return err
			}
			if signedIn {
				return auditlog.Write(ctx, tx, playerID, "auth.verify", "", nil)
			}
			if err := auditlog.Write(ctx, tx, playerID, "auth.signup", strconv.FormatInt(playerID, 10), nil); err != nil {
				return err
			}
			return reservePlayerSlot(ctx, q, qc)
		})
		var qe *quota.ErrQuotaExceeded
		switch {
		case errors.Is(err, pgx.ErrNoRows), errors.Is(err, errVerifyBadCode), errors.Is(err, errVerifyExpired),
			webutil.UniqueViolationConstraint(err) == "project_players_email_uniq":
			d.Metrics.Verification(observability.VerifyInvalid)
			return nil, huma.Error400BadRequest("invalid email or code")
		case errors.Is(err, errVerifyExhausted):
			d.Metrics.Verification(observability.VerifyThrottled)
			return nil, huma.Error429TooManyRequests("too many attempts")
		case errors.Is(err, errVerifyAccountLocked):
			d.Metrics.Verification(observability.VerifyThrottled)
			return nil, huma.Error429TooManyRequests("account locked, contact support")
		case errors.As(err, &qe):
			d.Metrics.QuotaRejection(qe.Axis)
			return nil, huma.Error403Forbidden("player registration is disabled: the tenant has reached its registered-player limit")
		case errors.Is(err, errPlayerBanned):
			return nil, huma.Error403Forbidden("account banned")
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
		if !signedIn {
			d.Metrics.Signup(observability.SignupPlayer)
		}
		return &verifyOutput{Body: verifyResult{PlayerID: playerID, Verified: true}}, nil
	}
}

// sessionMayTakeEmail is the read-side check of verify with a session. A
// player that has a password proves that it is the owner with it. A player
// that has none must have no owner yet (the guard of link): a session alone
// never sets credentials on a player with an email or an account.
func sessionMayTakeEmail(creds sqlcgen.GetPlayerAuthCredentialsRow, password string) bool {
	if len(creds.PasswordHash) > 0 {
		return bcrypt.CompareHashAndPassword(creds.PasswordHash, []byte(password)) == nil
	}
	return !creds.HasEmail && !creds.HasAccount
}

// proveSessionIdentity is the step-up of verify with a session. A Steam or
// custom-token identity is an owner: a player that has one and no password
// shows a fresh ticket or token for it, so a session alone cannot add an
// email and a password there. A player with a password proves itself with
// that; a generated identity has nothing to prove. The kind is the stored
// identity_kind of the player, not the text of its id. It returns the
// identity it read, which the write compares.
func proveSessionIdentity(ctx context.Context, d Deps, projectID, me int64, body verifyRequest, now time.Time) (string, error) {
	creds, err := playerCredentials(ctx, d, me)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", serverError(ctx, "verify: identity read", err)
	}
	ext := creds.ExternalID
	if len(creds.PasswordHash) > 0 || creds.IdentityKind == identityGenerated {
		return ext, nil
	}
	// The proof is the credential that signs in to this exact player: a Steam
	// ticket for a Steam player, a custom token for a custom-token player.
	switch {
	case creds.IdentityKind == identitySteam && body.SteamTicket != "":
		res, err := verifySteamTicketForProject(ctx, d, projectID, body.SteamTicket)
		var status huma.StatusError
		if errors.As(err, &status) && status.GetStatus() == http.StatusUnauthorized {
			// 401 on this route means the session; a bad ticket is a refused proof.
			return "", huma.Error403Forbidden("steam ticket invalid")
		}
		if err != nil {
			return "", err
		}
		if steamExternalIDPrefix+res.SteamID != ext {
			return "", huma.Error403Forbidden("steam ticket is for a different account")
		}
	case creds.IdentityKind == identityCustom && body.CustomToken != "":
		var claims *customTokenClaims
		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			var qerr error
			claims, qerr = parseTenantCustomToken(ctx, sqlcgen.New(tx), body.CustomToken, now)
			return qerr
		})
		switch {
		case errors.Is(err, errCustomTokenNotConfigured):
			return "", huma.Error400BadRequest("custom-token not configured for this tenant")
		case errors.Is(err, errCustomTokenInvalid):
			return "", huma.Error403Forbidden("custom token invalid")
		case err != nil:
			return "", serverError(ctx, "verify: custom token", err)
		case claims.External != ext:
			return "", huma.Error403Forbidden("custom token is for a different player")
		}
	case creds.IdentityKind == identitySteam:
		return "", huma.Error400BadRequest("steam_ticket required: this player signs in with steam")
	default:
		return "", huma.Error400BadRequest("custom_token required: this player signs in with a custom token")
	}
	return ext, nil
}

// setProvenEmail writes the proven email on the player of the session. The
// UPDATE repeats the check of sessionMayTakeEmail, because the player row can
// change after that read, and compares the epoch of the session, because a
// ban or a disable can end the session. errVerifyBadCode: one of them did.
func setProvenEmail(ctx context.Context, q *sqlcgen.Queries, creds sqlcgen.GetPlayerAuthCredentialsRow, sessionEpoch int64, identity, email, password string) error {
	var n int64
	var err error
	if len(creds.PasswordHash) > 0 {
		n, err = q.ChangePlayerProvenEmail(ctx, sqlcgen.ChangePlayerProvenEmailParams{
			Email: &email, ID: creds.ID, ComparedHash: creds.PasswordHash, SessionEpoch: sessionEpoch,
		})
	} else {
		hash, herr := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
		if herr != nil {
			return fmt.Errorf("verify: bcrypt: %w", herr)
		}
		n, err = q.LinkPlayerProvenEmail(ctx, sqlcgen.LinkPlayerProvenEmailParams{
			Email: &email, PasswordHash: hash, ID: creds.ID, ExternalID: identity, SessionEpoch: sessionEpoch,
		})
	}
	if err == nil && n == 0 {
		return errVerifyBadCode
	}
	return err
}

// createVerifiedPlayer is verify with no session: a new player with the
// proven email and this password. The email unique index refuses an address
// that a player has.
func createVerifiedPlayer(ctx context.Context, q *sqlcgen.Queries, projectID int64, email, password string) (int64, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return 0, fmt.Errorf("verify: bcrypt: %w", err)
	}
	externalID, err := webutil.RandomHex("user_", 16)
	if err != nil {
		return 0, fmt.Errorf("verify: external id: %w", err)
	}
	return q.CreateVerifiedEmailPlayer(ctx, sqlcgen.CreateVerifiedEmailPlayerParams{
		ProjectID: projectID, ExternalID: externalID, Email: &email, PasswordHash: hash,
	})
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

		sess, err := makeSession()
		if err != nil {
			return nil, serverError(ctx, "login: refresh rand", err)
		}
		now := apiNow(d)
		var playerID, sessionEpoch int64
		normalizeEmail(&in.Body.Email)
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
			// A player with no password (an invited player) costs one compare
			// too, so the time does not show that the address is a player.
			if !webutil.PasswordMatches(row.PasswordHash, dummyBcryptHash, in.Body.Password) {
				return errBadCredentials
			}
			if err := playerBanCheck(ctx, q, row.ID); err != nil {
				return err
			}
			playerID = row.ID
			sessionEpoch = int64(row.SessionEpoch)
			if err := insertSession(ctx, tx, projectID, row.ID, row.SessionGeneration, sess, now); err != nil {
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
		}, sess)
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
		sess, err := makeSession()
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
				// The reuse response must commit. A reused token returns nil
				// here, and the handler answers 401 after the commit. A token
				// that a logout revoked is a stale retry and gets only the 401.
				reused, err := endSessionsOnTokenReuse(ctx, tx, row)
				if err != nil {
					return err
				}
				if !reused {
					return errSessionRevoked
				}
				playerID = row.PlayerID
				reuseDetected = true
				return nil
			}
			if row.Blocked || row.ExpiresAt.Time.Before(now) {
				return errSessionRevoked
			}
			if err := playerBanCheck(ctx, q, row.PlayerID); err != nil {
				return err
			}
			playerID = row.PlayerID
			sessionEpoch = int64(row.SessionEpoch)
			if row.LoginID != nil {
				sess.loginID = *row.LoginID
			}
			revokedRows, err := q.RevokeSession(ctx, row.ID)
			if err != nil {
				return err
			}
			if revokedRows == 0 {
				return errSessionRevoked
			}
			if err := insertSession(ctx, tx, row.ProjectID, row.PlayerID, row.SessionGeneration, sess, now); err != nil {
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
		}, sess)
	}
}

// authLogout ends the session of a refresh token in the project of the API
// key. The answer is 204 for each state of the token, so the answer does not
// show that state.
func authLogout(d Deps) func(context.Context, *logoutInput) (*struct{}, error) {
	return func(ctx context.Context, in *logoutInput) (*struct{}, error) {
		projectID, _, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}
		hash := sha256.Sum256([]byte(in.Body.RefreshToken))

		var reusePlayerID int64
		err = d.Pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			playerID, err := q.RevokeSessionByRefreshHash(ctx, sqlcgen.RevokeSessionByRefreshHashParams{
				ProjectID:   projectID,
				RefreshHash: hash[:],
			})
			if err == nil {
				return auditlog.Write(ctx, tx, playerID, "auth.logout", "", nil)
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			// No live session of this project has the token. The revoke
			// waits for a refresh that rotates the token at the same time,
			// so this read sees that rotation.
			row, err := q.GetSessionByRefreshHash(ctx, sqlcgen.GetSessionByRefreshHashParams{
				ProjectID:   projectID,
				RefreshHash: hash[:],
			})
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			reused, err := endSessionsOnTokenReuse(ctx, tx, row)
			if reused {
				reusePlayerID = row.PlayerID
			}
			return err
		})
		if err != nil {
			return nil, serverError(ctx, "logout: tx", err)
		}
		if reusePlayerID != 0 {
			dropCachedEpochs(d, reusePlayerID)
		}
		return nil, nil
	}
}

// endSessionsOnTokenReuse is the response to a refresh token that a rotation
// replaced and that a client sends again. The client that rotated it holds the
// newer token, so a second holder has the old one. The response ends each
// session of the player in the project and makes its access tokens stale. A
// client that lost the answer of a rotation and sends the old token gets the
// same response and must sign in again.
//
// The function reports false and changes nothing for a token in another
// state. After a true result, the caller commits and then calls
// dropCachedEpochs.
func endSessionsOnTokenReuse(ctx context.Context, tx pgx.Tx, row sqlcgen.GetSessionByRefreshHashRow) (bool, error) {
	if row.RevokedReason == nil || *row.RevokedReason != sessionRevokedRotated {
		return false, nil
	}
	q := sqlcgen.New(tx)
	if _, err := q.RevokeActivePlayerSessions(ctx, sqlcgen.RevokeActivePlayerSessionsParams{
		ProjectID: row.ProjectID,
		PlayerID:  row.PlayerID,
	}); err != nil {
		return false, err
	}
	if err := q.BumpPlayerSessionEpoch(ctx, row.PlayerID); err != nil {
		return false, err
	}
	if err := cacheinvalidation.NotifySessionEpochs(ctx, tx, row.PlayerID); err != nil {
		return false, err
	}
	if err := auditlog.Write(ctx, tx, row.PlayerID, "auth.refresh_reuse", "", nil); err != nil {
		return false, err
	}
	return true, nil
}

// authCustomToken accepts a tenant-signed JWT carrying an external_id; ggscale
// verifies and mints a session for that user.
func authCustomToken(d Deps) func(context.Context, *customTokenInput) (*sessionOutput, error) {
	return func(ctx context.Context, in *customTokenInput) (*sessionOutput, error) {
		projectID, tenantID, err := pinnedProject(ctx)
		if err != nil {
			return nil, err
		}
		sess, err := makeSession()
		if err != nil {
			return nil, serverError(ctx, "custom-token: rand", err)
		}
		now := apiNow(d)

		var playerID, sessionEpoch int64
		err = d.signInTx(ctx, func(tx pgx.Tx, create bool) error {
			q := sqlcgen.New(tx)
			parsed, err := parseTenantCustomToken(ctx, q, in.Body.Token, now)
			if err != nil {
				return err
			}
			playerID, sessionEpoch, err = signInExternalPlayer(ctx, tx, create, projectID, parsed.External, "auth.custom_token", identityCustom, sess, now)
			return err
		})
		switch {
		case errors.Is(err, errCustomTokenNotConfigured):
			return nil, huma.Error400BadRequest("custom-token not configured for this tenant")
		case errors.Is(err, errCustomTokenInvalid):
			return nil, huma.Error401Unauthorized("invalid custom token")
		case errors.Is(err, errCustomTokenReservedID):
			return nil, huma.Error400BadRequest("external_id must not start with steam: or have the form of a generated id")
		case errors.Is(err, errIdentityKindMismatch):
			return nil, huma.Error403Forbidden("this player does not sign in with a custom token")
		case errors.Is(err, errPlayerBanned):
			return nil, huma.Error403Forbidden("account banned")
		case errors.Is(err, errPlayerDisabled):
			return nil, huma.Error403Forbidden("account disabled")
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
		}, sess)
	}
}

// parseTenantCustomToken checks a custom token against the key of the tenant.
func parseTenantCustomToken(ctx context.Context, q *sqlcgen.Queries, token string, now time.Time) (*customTokenClaims, error) {
	pemKey, err := q.GetTenantCustomTokenPublicKey(ctx)
	if err != nil {
		return nil, err
	}
	if pemKey == "" {
		return nil, errCustomTokenNotConfigured
	}
	// The control panel validates keys on write, so a bad stored key
	// is operator-corrupted state (raw SQL), not a client fault.
	pub, err := customtoken.ParsePublicKey(pemKey)
	if err != nil {
		return nil, fmt.Errorf("stored custom-token public key invalid: %w", err)
	}
	return parseCustomToken(token, pub, now)
}

// signInExternalPlayer is the shared external-identity sign-in body used by
// the custom-token and Steam handlers, inside the caller's auth transaction:
// get-or-create the player by external id (respecting the tenant's player
// quota), enforce bans, read the session epoch, audit, persist the refresh
// session, and reserve a quota slot when the player is fresh. Without create, a
// player that does not exist gives errPlayerIsNew.
func signInExternalPlayer(ctx context.Context, tx pgx.Tx, create bool, projectID int64, externalID, auditAction, kind string, sess newSession, now time.Time) (playerID, sessionEpoch int64, err error) {
	q := sqlcgen.New(tx)
	qc, err := playerQuotaContext(ctx, q)
	if err != nil {
		return 0, 0, err
	}
	existing, err := q.GetPlayerByExternalID(ctx, sqlcgen.GetPlayerByExternalIDParams{
		ProjectID: projectID, ExternalID: externalID,
	})
	created := false
	var generation int32
	switch {
	case err == nil:
		if existing.Blocked {
			return 0, 0, errPlayerDisabled
		}
		// The epoch from the same read as the lifecycle state: a disable
		// that commits after it makes this token stale.
		playerID, sessionEpoch = existing.ID, int64(existing.SessionEpoch)
		generation = existing.SessionGeneration
	case errors.Is(err, pgx.ErrNoRows) && !create:
		return 0, 0, errPlayerIsNew
	case errors.Is(err, pgx.ErrNoRows):
		// No new player gets a developer-chosen id in the space of the
		// identities that the server or Steam makes. A player from before
		// this rule keeps its sign-in (the case above).
		if kind == identityCustom && reservedIdentityID(externalID) {
			return 0, 0, errCustomTokenReservedID
		}
		if err := checkPlayerQuotaSnapshot(qc); err != nil {
			return 0, 0, err
		}
		row, err := q.UpsertPlayerByExternalID(ctx, sqlcgen.UpsertPlayerByExternalIDParams{
			ProjectID: projectID, ExternalID: externalID, IdentityKind: &kind,
		})
		if err != nil {
			return 0, 0, fmt.Errorf("upsert player: %w", err)
		}
		if row.Blocked {
			return 0, 0, errPlayerDisabled
		}
		playerID, sessionEpoch = row.ID, int64(row.SessionEpoch)
		generation = row.SessionGeneration
		created = row.Inserted
	default:
		return 0, 0, fmt.Errorf("find player: %w", err)
	}
	if !created {
		// A credential opens only a player of its own kind. The id alone
		// does not say the kind: a Steam or generated player is not opened
		// by a custom token that names its id, and an old custom-token
		// player with a steam: id is not opened by a Steam ticket.
		creds, err := q.GetPlayerAuthCredentials(ctx, playerID)
		if err != nil {
			return 0, 0, fmt.Errorf("identity kind: %w", err)
		}
		if creds.IdentityKind != kind {
			return 0, 0, errIdentityKindMismatch
		}
	}
	if err := playerBanCheck(ctx, q, playerID); err != nil {
		return 0, 0, err
	}
	// The external id is chosen by the developer and can be an address, so
	// the row names the player by id.
	if err := auditlog.Write(ctx, tx, playerID, auditAction, strconv.FormatInt(playerID, 10), nil); err != nil {
		return 0, 0, err
	}
	if err := insertSession(ctx, tx, projectID, playerID, generation, sess, now); err != nil {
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
	errPlayerDisabled           = errors.New("auth: player disabled or unlinked")
	errAdminDeleteRequest       = errors.New("auth: deletion requested by admin")
	errCustomTokenNotConfigured = errors.New("auth: custom token public key not set")
	errCustomTokenInvalid       = errors.New("auth: custom token invalid")
	errCustomTokenReservedID    = errors.New("auth: custom token external_id has a reserved prefix")
	errPlayerIsNew              = errors.New("auth: the player does not exist yet")
	errIdentityKindMismatch     = errors.New("auth: the player signs in with another kind of credential")
	errVerifyBadCode            = errors.New("auth: bad verification code")
	errVerifyExpired            = errors.New("auth: verification code expired")
	errVerifyExhausted          = errors.New("auth: verification attempts exhausted")
	errVerifyAccountLocked      = errors.New("auth: account locked after too many verification attempts")
)

// sessionRevokedRotated is the sessions.revoked_reason value auth.sql writes
// when a refresh token is superseded by rotation (RevokeSession).
// endSessionsOnTokenReuse reads it for refresh and logout, to tell a rotated
// token that comes back (reuse/theft) from a logged-out one. The 'logout' and
// 'reuse_detected' values are only ever written in SQL, never read here.
const sessionRevokedRotated = "rotated"

// dummyBcryptHash is a valid bcryptCost=12 hash used to flatten login timing
// when the email lookup misses or the player has no password. Without this,
// /v1/auth/login returns ~5ms on unknown emails versus ~250ms on known
// emails, leaking enumeration.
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

// mintSession signs an access token for claims and packages it with
// refreshToken into the shared session response. op labels the 500 log line
// on a signing failure. Reading PlayerID and ExpiresAt back off claims keeps
// the response body and the signed token from ever disagreeing.
func mintSession(ctx context.Context, d Deps, op string, claims auth.Claims, sess newSession) (*sessionOutput, error) {
	claims.LoginID = sess.loginID
	accessToken, err := d.Signer.Sign(claims)
	if err != nil {
		return nil, serverError(ctx, op+": sign", err)
	}
	return &sessionOutput{Body: sessionResponse{
		AccessToken:  accessToken,
		RefreshToken: sess.refreshToken,
		PlayerID:     claims.PlayerID,
		ExpiresAt:    claims.ExpiresAt.UTC().Format(time.RFC3339),
	}}, nil
}

// newSession is what a sign-in or a refresh makes for its session row.
type newSession struct {
	refreshToken string
	// loginID is the same for all session rows of one sign-in.
	loginID string
}

func makeSession() (newSession, error) {
	refreshToken, err := webutil.RandomHex("", 32)
	return newSession{refreshToken: refreshToken, loginID: rand.Text()}, err
}

// insertSession stores the generation that the caller read with the player:
// see CreateSession.
func insertSession(ctx context.Context, tx pgx.Tx, projectID, playerID int64, generation int32, sess newSession, now time.Time) error {
	q := sqlcgen.New(tx)
	sum := sha256.Sum256([]byte(sess.refreshToken))
	_, err := q.CreateSession(ctx, sqlcgen.CreateSessionParams{
		ProjectID:         projectID,
		PlayerID:          playerID,
		RefreshHash:       sum[:],
		ExpiresAt:         pgtype.Timestamptz{Time: now.Add(refreshTokenTTL), Valid: true},
		SessionGeneration: generation,
		LoginID:           sess.loginID,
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

// normalizeEmail checks the address and replaces it with the form that is
// stored and mailed (trimmed, lower-case domain), so one inbox is one row.
func normalizeEmail(s *string) bool {
	n, err := webutil.ValidateEmail(*s)
	if err != nil {
		return false
	}
	*s = n
	return true
}

func validPassword(s string) bool {
	return len(s) >= 8 && len(s) <= maxPasswordBytes
}
