// Package playerauth holds the middleware that authenticates a player via
// a JWT in the X-Session-Token header. Mount it after tenant.New on routes
// that need the calling player's identity (storage, leaderboards, friends,
// profile). The token's tid claim is checked against the api_key's tenant
// context — a stolen token cannot be replayed under a different tenant's
// api_key.
package playerauth

import (
	"context"
	"errors"
	"net/http"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/db"
)

const headerName = "X-Session-Token"

// ErrRevoked signals that the player no longer exists (deleted). An
// EpochValidator returns it so the middleware can treat the session as invalid
// rather than an infrastructure error.
var ErrRevoked = errors.New("playerauth: session revoked")

// EpochValidator reports a player's current session_epoch. The middleware
// rejects a token whose epoch claim is behind the stored value — the player was
// tenant-banned, disabled, or changed their password after the token was minted
// (all bump the epoch). This makes revocation immediate on every player route,
// not bounded by the access-token TTL.
type EpochValidator interface {
	CurrentEpoch(ctx context.Context, playerID int64) (int64, error)
}

type ctxKey struct{}
type projectCtxKey struct{}
type epochCtxKey struct{}
type claimsCtxKey struct{}

// WithID returns a derived context carrying playerID.
func WithID(ctx context.Context, playerID int64) context.Context {
	return context.WithValue(ctx, ctxKey{}, playerID)
}

// WithProjectID returns a derived context carrying the project id from the
// verified session token. A zero project id is treated as absent.
func WithProjectID(ctx context.Context, projectID int64) context.Context {
	return context.WithValue(ctx, projectCtxKey{}, projectID)
}

// IDFromContext extracts the player_id installed by the middleware.
// Returns (0, false) when no player has been authenticated.
func IDFromContext(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(ctxKey{}).(int64)
	if !ok || v == 0 {
		return 0, false
	}
	return v, true
}

// ProjectIDFromContext extracts the project_id claim installed by the
// middleware. Returns (0, false) for legacy tokens with no project pin.
func ProjectIDFromContext(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(projectCtxKey{}).(int64)
	if !ok || v == 0 {
		return 0, false
	}
	return v, true
}

// WithSessionEpoch returns a derived context carrying the verified token's
// session_epoch claim.
func WithSessionEpoch(ctx context.Context, epoch int64) context.Context {
	return context.WithValue(ctx, epochCtxKey{}, epoch)
}

// SessionEpochFromContext extracts the session_epoch claim installed by the
// middleware. Long-lived consumers (WebSockets) re-check it against the
// stored epoch so revocation reaches connections that outlive the handshake.
func SessionEpochFromContext(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(epochCtxKey{}).(int64)
	return v, ok
}

// ClaimsFromContext returns the verified claims of the session token that Admit
// accepted. A live connection uses them to end with its session.
func ClaimsFromContext(ctx context.Context) (auth.Claims, bool) {
	c, ok := ctx.Value(claimsCtxKey{}).(auth.Claims)
	return c, ok
}

// Refusal is why Admit refused a session. A zero Status means admitted.
type Refusal struct {
	Status int
	// Challenge is the WWW-Authenticate value, when the client can act on it.
	Challenge string
}

// Write sends the refusal with the same body text as the middleware.
func (r Refusal) Write(w http.ResponseWriter) {
	if r.Challenge != "" {
		w.Header().Set("WWW-Authenticate", r.Challenge)
	}
	msg := "internal error"
	switch r.Status {
	case http.StatusUnauthorized:
		msg = "unauthorized"
	case http.StatusForbidden:
		msg = "forbidden"
	}
	http.Error(w, msg, r.Status)
}

// Admit checks verified session claims against the tenant and project that
// the API key gave ctx, and against the player's current session epoch, then
// installs the player on ctx. The middleware and the realtime ticket path
// both use it, so the rules stay in one place.
func Admit(ctx context.Context, tenantID int64, claims auth.Claims, validator EpochValidator) (context.Context, Refusal) {
	if claims.TenantID != tenantID {
		return ctx, Refusal{Status: http.StatusForbidden}
	}
	// When the api_key is project-pinned, also assert the session's pid
	// claim matches. Closes a same-tenant cross-project session-replay seam:
	// a session minted under project A must not work when presented under
	// an api_key pinned to project B.
	if projectID, ok := db.ProjectFromContext(ctx); ok && claims.ProjectID != projectID {
		return ctx, Refusal{Status: http.StatusForbidden}
	}
	if validator != nil {
		var epoch int64
		var err error
		if tokenValidator, ok := validator.(TokenEpochValidator); ok {
			epoch, err = tokenValidator.CurrentEpochForToken(ctx, claims.PlayerID, claims.SessionEpoch)
		} else {
			epoch, err = validator.CurrentEpoch(ctx, claims.PlayerID)
		}
		if errors.Is(err, ErrRevoked) {
			return ctx, Refusal{Status: http.StatusUnauthorized}
		}
		if err != nil {
			return ctx, Refusal{Status: http.StatusInternalServerError}
		}
		if claims.SessionEpoch != epoch {
			// Stale epoch: the player was banned/disabled/changed password
			// after this token was minted.
			return ctx, Refusal{Status: http.StatusUnauthorized,
				Challenge: `Bearer error="invalid_token", error_description="session revoked"`}
		}
	}
	ctx = WithID(ctx, claims.PlayerID)
	ctx = WithSessionEpoch(ctx, claims.SessionEpoch)
	ctx = context.WithValue(ctx, claimsCtxKey{}, claims)
	if claims.ProjectID != 0 {
		ctx = WithProjectID(ctx, claims.ProjectID)
	}
	return ctx, Refusal{}
}

// authenticate checks the session header of r and installs the player on the
// request context.
func authenticate(r *http.Request, signer *auth.Signer, validator EpochValidator) (context.Context, Refusal) {
	tenantID, err := db.TenantFromContext(r.Context())
	if err != nil {
		return nil, Refusal{Status: http.StatusInternalServerError}
	}
	claims, err := signer.Verify(r.Header.Get(headerName))
	if errors.Is(err, auth.ErrTokenExpired) {
		return nil, Refusal{Status: http.StatusUnauthorized,
			Challenge: `Bearer error="invalid_token", error_description="token expired"`}
	}
	if err != nil {
		return nil, Refusal{Status: http.StatusUnauthorized}
	}
	return Admit(r.Context(), tenantID, claims, validator)
}

// New builds the middleware. The tenant middleware must run first so the
// request context already carries a tenant_id. When validator is non-nil the
// middleware also re-checks the player's session_epoch on every request so a
// ban/disable/password-change takes effect immediately (a nil validator skips
// that check, preserving the token-TTL window).
func New(signer *auth.Signer, validator EpochValidator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, refusal := authenticate(r, signer, validator)
			if refusal.Status != 0 {
				refusal.Write(w)
				return
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// Optional is New for a route that also works with no session. A request with
// no session header passes with no player. A header that is present must be
// valid: a session that is refused never continues as "no session". Every
// such refusal is 401, also where New answers 403.
func Optional(signer *auth.Signer, validator EpochValidator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(r.Header.Values(headerName)) == 0 {
				next.ServeHTTP(w, r)
				return
			}
			ctx, refusal := authenticate(r, signer, validator)
			if refusal.Status == http.StatusForbidden {
				refusal.Status = http.StatusUnauthorized
			}
			if refusal.Status != 0 {
				refusal.Write(w)
				return
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
