//go:build integration

// e2e:bucket a

package controlpanel_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/controlpanel"
	"github.com/automoto/gg-scale/internal/mailer"
	"github.com/automoto/gg-scale/internal/twofactor"
)

// gatedPanel is startGatedControlPanel on a database that exists, with any
// tracer. It returns the address of the server.
func gatedPanel(t *testing.T, raw *pgxpool.Pool, tracer pgx.QueryTracer) (string, *pgxpool.Pool, *twofactor.Cipher) {
	t.Helper()
	cipher, err := twofactor.NewCipher(testTwoFactorHexKey)
	require.NoError(t, err)
	noopMailer, err := mailer.New("noop", "", "", "", "noreply@test", "off")
	require.NoError(t, err)
	root := chi.NewRouter()
	root.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get(heldRequestHeader) != "" {
				r = r.WithContext(context.WithValue(r.Context(), heldRequestKey{}, true))
			}
			next.ServeHTTP(w, r)
		})
	})
	root.Mount(pathControlPanel, controlpanel.New(controlpanel.Deps{
		Pool: tracedPool(t, raw, tracer), Config: controlpanel.Config{Mount: true}, Mailer: noopMailer,
		TwoFactor: cipher, VerifySigningKey: []byte(testEmailVerifySigningKey), CSRFKey: []byte(testCSRFKey),
	}))
	srv := httptest.NewServer(root)
	t.Cleanup(srv.Close)
	return srv.URL, raw, cipher
}
