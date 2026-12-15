package playerauth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/playerauth"
)

func newSigner(t *testing.T) *auth.Signer {
	t.Helper()
	s, err := auth.NewSigner([]byte("test-key-must-be-at-least-32-bytes-long"))
	require.NoError(t, err)
	return s
}

func reqWithTenant(tenantID int64) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	return r.WithContext(db.WithTenant(r.Context(), tenantID))
}

func capturePlayer(out *int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := playerauth.IDFromContext(r.Context()); ok {
			*out = id
		}
		w.WriteHeader(http.StatusOK)
	})
}

func capturePlayerProject(out *int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := playerauth.ProjectIDFromContext(r.Context()); ok {
			*out = id
		}
		w.WriteHeader(http.StatusOK)
	})
}

func TestMiddleware_returns_401_when_X_Session_Token_missing(t *testing.T) {
	mw := playerauth.New(newSigner(t), nil)

	rr := httptest.NewRecorder()
	req := reqWithTenant(1)
	mw(http.NotFoundHandler()).ServeHTTP(rr, req)

	assert.Equal(t, http.StatusUnauthorized, rr.Code)
}

func TestMiddleware_returns_401_when_token_signature_invalid(t *testing.T) {
	mw := playerauth.New(newSigner(t), nil)

	rr := httptest.NewRecorder()
	req := reqWithTenant(1)
	req.Header.Set("X-Session-Token", "not.a.valid.token")
	mw(http.NotFoundHandler()).ServeHTTP(rr, req)

	assert.Equal(t, http.StatusUnauthorized, rr.Code)
}

func TestMiddleware_returns_401_when_token_expired(t *testing.T) {
	signer := newSigner(t)
	// Hand-crafted: Sign refuses to mint already-expired tokens.
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"puid": float64(5),
		"tid":  float64(1),
		"exp":  time.Now().Add(-time.Hour).Unix(),
	}).SignedString([]byte("test-key-must-be-at-least-32-bytes-long"))
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	req := reqWithTenant(1)
	req.Header.Set("X-Session-Token", tok)
	playerauth.New(signer, nil)(http.NotFoundHandler()).ServeHTTP(rr, req)

	assert.Equal(t, http.StatusUnauthorized, rr.Code)
}

func TestMiddleware_returns_403_when_token_tenant_does_not_match_context(t *testing.T) {
	signer := newSigner(t)
	tok, err := signer.Sign(auth.Claims{PlayerID: 5, TenantID: 999, ExpiresAt: time.Now().Add(time.Hour)})
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	req := reqWithTenant(1) // api_key resolved tenant 1; token claims tenant 999.
	req.Header.Set("X-Session-Token", tok)
	playerauth.New(signer, nil)(http.NotFoundHandler()).ServeHTTP(rr, req)

	assert.Equal(t, http.StatusForbidden, rr.Code)
}

func TestMiddleware_injects_player_id_on_success(t *testing.T) {
	signer := newSigner(t)
	tok, err := signer.Sign(auth.Claims{PlayerID: 42, TenantID: 7, ExpiresAt: time.Now().Add(time.Hour)})
	require.NoError(t, err)

	var captured int64
	rr := httptest.NewRecorder()
	req := reqWithTenant(7)
	req.Header.Set("X-Session-Token", tok)
	playerauth.New(signer, nil)(capturePlayer(&captured)).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, int64(42), captured)
}

func TestMiddleware_injects_project_id_on_success(t *testing.T) {
	signer := newSigner(t)
	tok, err := signer.Sign(auth.Claims{
		PlayerID: 42, TenantID: 7, ProjectID: 9, ExpiresAt: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)

	var captured int64
	rr := httptest.NewRecorder()
	req := reqWithTenant(7)
	req.Header.Set("X-Session-Token", tok)
	playerauth.New(signer, nil)(capturePlayerProject(&captured)).ServeHTTP(rr, req)

	require.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, int64(9), captured)
}

func TestMiddleware_returns_403_when_token_project_pin_mismatches_api_key(t *testing.T) {
	signer := newSigner(t)
	// Session was minted under project 7 but is being presented under an
	// api_key pinned to project 8. Same tenant, different project pin.
	tok, err := signer.Sign(auth.Claims{
		PlayerID: 5, TenantID: 1, ProjectID: 7, ExpiresAt: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	req := reqWithTenant(1)
	req = req.WithContext(db.WithProject(req.Context(), 8))
	req.Header.Set("X-Session-Token", tok)
	playerauth.New(signer, nil)(http.NotFoundHandler()).ServeHTTP(rr, req)

	assert.Equal(t, http.StatusForbidden, rr.Code)
}

func TestMiddleware_passes_when_token_project_pin_matches_api_key(t *testing.T) {
	signer := newSigner(t)
	tok, err := signer.Sign(auth.Claims{
		PlayerID: 5, TenantID: 1, ProjectID: 7, ExpiresAt: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	req := reqWithTenant(1)
	req = req.WithContext(db.WithProject(req.Context(), 7))
	req.Header.Set("X-Session-Token", tok)
	playerauth.New(signer, nil)(http.NotFoundHandler()).ServeHTTP(rr, req)

	assert.Equal(t, http.StatusNotFound, rr.Code) // passes through to NotFoundHandler
}

func TestMiddleware_rejects_project_pinned_key_when_token_has_no_project_pin(t *testing.T) {
	signer := newSigner(t)
	tok, err := signer.Sign(auth.Claims{
		PlayerID: 5, TenantID: 1, ExpiresAt: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	req := reqWithTenant(1)
	req = req.WithContext(db.WithProject(req.Context(), 8))
	req.Header.Set("X-Session-Token", tok)
	playerauth.New(signer, nil)(http.NotFoundHandler()).ServeHTTP(rr, req)

	assert.Equal(t, http.StatusForbidden, rr.Code)
}

type fakeEpoch struct {
	epoch int64
	err   error
}

func (f fakeEpoch) CurrentEpoch(context.Context, int64) (int64, error) { return f.epoch, f.err }

func TestMiddleware_rejects_stale_session_epoch(t *testing.T) {
	signer := newSigner(t)
	// Token minted at epoch 1; the stored epoch has since moved to 2 (ban).
	tok, err := signer.Sign(auth.Claims{
		PlayerID: 5, TenantID: 1, SessionEpoch: 1, ExpiresAt: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	req := reqWithTenant(1)
	req.Header.Set("X-Session-Token", tok)
	playerauth.New(signer, fakeEpoch{epoch: 2})(http.NotFoundHandler()).ServeHTTP(rr, req)

	assert.Equal(t, http.StatusUnauthorized, rr.Code)
}

func TestMiddleware_passes_when_session_epoch_matches(t *testing.T) {
	signer := newSigner(t)
	tok, err := signer.Sign(auth.Claims{
		PlayerID: 5, TenantID: 1, SessionEpoch: 3, ExpiresAt: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	req := reqWithTenant(1)
	req.Header.Set("X-Session-Token", tok)
	playerauth.New(signer, fakeEpoch{epoch: 3})(http.NotFoundHandler()).ServeHTTP(rr, req)

	assert.Equal(t, http.StatusNotFound, rr.Code) // passed through
}

func TestMiddleware_rejects_when_player_revoked(t *testing.T) {
	signer := newSigner(t)
	tok, err := signer.Sign(auth.Claims{
		PlayerID: 5, TenantID: 1, SessionEpoch: 1, ExpiresAt: time.Now().Add(time.Hour),
	})
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	req := reqWithTenant(1)
	req.Header.Set("X-Session-Token", tok)
	playerauth.New(signer, fakeEpoch{err: playerauth.ErrRevoked})(http.NotFoundHandler()).ServeHTTP(rr, req)

	assert.Equal(t, http.StatusUnauthorized, rr.Code)
}

func TestIDFromContext_returns_false_on_bare_context(t *testing.T) {
	_, ok := playerauth.IDFromContext(context.Background())

	assert.False(t, ok)
}

func TestProjectIDFromContext_returns_false_on_bare_context(t *testing.T) {
	_, ok := playerauth.ProjectIDFromContext(context.Background())

	assert.False(t, ok)
}

func TestMiddleware_returns_500_when_no_tenant_in_context(t *testing.T) {
	signer := newSigner(t)
	tok, err := signer.Sign(auth.Claims{PlayerID: 1, TenantID: 1, ExpiresAt: time.Now().Add(time.Hour)})
	require.NoError(t, err)

	// Bare context — no api_key resolved upstream. This is a wiring bug;
	// fail closed with 500.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/x", nil)
	req.Header.Set("X-Session-Token", tok)
	playerauth.New(signer, nil)(http.NotFoundHandler()).ServeHTTP(rr, req)

	assert.Equal(t, http.StatusInternalServerError, rr.Code)
}

func TestOptional_should_pass_a_request_with_no_session_header_and_no_player(t *testing.T) {
	var got int64 = -1
	rr := httptest.NewRecorder()

	playerauth.Optional(newSigner(t), nil)(capturePlayer(&got)).ServeHTTP(rr, reqWithTenant(1))

	assert.Equal(t, []any{http.StatusOK, int64(-1)}, []any{rr.Code, got})
}

func TestOptional_should_install_the_player_of_a_valid_session(t *testing.T) {
	signer := newSigner(t)
	tok, err := signer.Sign(auth.Claims{PlayerID: 42, TenantID: 1, ExpiresAt: time.Now().Add(time.Minute)})
	require.NoError(t, err)
	var got int64
	rr := httptest.NewRecorder()
	req := reqWithTenant(1)
	req.Header.Set("X-Session-Token", tok)

	playerauth.Optional(signer, nil)(capturePlayer(&got)).ServeHTTP(rr, req)

	assert.Equal(t, []any{http.StatusOK, int64(42)}, []any{rr.Code, got})
}

// A session that is refused must not continue as a request with no session.
func TestOptional_should_answer_401_for_a_session_header_that_is_refused(t *testing.T) {
	signer := newSigner(t)
	otherTenant, err := signer.Sign(auth.Claims{PlayerID: 42, TenantID: 2, ExpiresAt: time.Now().Add(time.Minute)})
	require.NoError(t, err)
	for name, token := range map[string]string{"empty": "", "malformed": "not-a-token", "other tenant": otherTenant} {
		t.Run(name, func(t *testing.T) {
			called := false
			next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true })
			rr := httptest.NewRecorder()
			req := reqWithTenant(1)
			req.Header.Set("X-Session-Token", token)

			playerauth.Optional(signer, nil)(next).ServeHTTP(rr, req)

			assert.Equal(t, []any{http.StatusUnauthorized, false}, []any{rr.Code, called})
		})
	}
}
