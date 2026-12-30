//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/auth"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/ratelimit"
	"github.com/automoto/gg-scale/internal/rbac"
	"github.com/automoto/gg-scale/internal/secretconvert"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/steamauth"
	"github.com/automoto/gg-scale/internal/tenant"
)

// keyRecordingValve answers as Valve and records the key= parameter.
type keyRecordingValve struct {
	mu   sync.Mutex
	keys []string
}

func (v *keyRecordingValve) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		v.keys = append(v.keys, r.URL.Query().Get("key"))
		v.mu.Unlock()
		_, _ = w.Write([]byte(valveOK(steamTestID, false, false)))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// keyedSteamServer runs a keyed start (root key, then the conversion with
// legacyKey as CREDENTIAL_ENC_KEY) and returns the API server with the
// credential cipher of that start.
func keyedSteamServer(t *testing.T, c *cluster, legacyKey []byte) (*httptest.Server, *keyRecordingValve) {
	t.Helper()
	pool := db.NewPool(c.appPool)
	root, err := secretseal.NewCipherKeyring(bytes.Repeat([]byte{0x11}, 32))
	require.NoError(t, err)
	store, err := secretseal.OpenStore(context.Background(), pool, root)
	require.NoError(t, err)
	_, cred, err := secretconvert.Load(context.Background(), pool, store,
		secretconvert.Settings{CredentialEncKey: hex.EncodeToString(legacyKey), BatchSize: 50}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	valve := &keyRecordingValve{}
	valveSrv := valve.server(t)
	signer, err := auth.NewSigner([]byte(testSignerKey))
	require.NoError(t, err)
	authorizer, err := rbac.NewAuthorizer(pool)
	require.NoError(t, err)
	t.Cleanup(authorizer.Close)
	srv := httptest.NewServer(httpapi.NewRouter(httpapi.Deps{
		Version: "v1", Commit: "test", Pool: pool,
		Lookup:           tenant.NewSQLLookup(c.appPool),
		Limiter:          ratelimit.NewCacheLimiter(c.cache),
		Signer:           signer,
		Cache:            c.cache,
		RBAC:             authorizer,
		CredentialCipher: cred,
		SteamAuth:        &steamauth.Client{BaseURL: valveSrv.URL},
	}))
	t.Cleanup(srv.Close)
	return srv, valve
}

func TestAuthSteam_should_send_the_key_converted_to_the_data_key(t *testing.T) {
	// Arrange: a key sealed under CREDENTIAL_ENC_KEY, as the previous release
	// stored it, then a keyed start.
	c := startCluster(t)
	_, projectID := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "st")
	legacyKey := bytes.Repeat([]byte{0x31}, 32)
	legacy, err := secretseal.NewCipherKeyring(legacyKey)
	require.NoError(t, err)
	seedSteamConfig(t, c, legacy, projectID, "480", steamTestKey)
	srv, valve := keyedSteamServer(t, c, legacyKey)

	// Act
	resp, body := postSteamAuth(t, srv.URL, "st", steamTestTicket)

	// Assert
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	assert.Equal(t, []string{steamTestKey}, valve.keys)
}

func TestAuthSteam_should_answer_unconfigured_with_the_data_key(t *testing.T) {
	// Arrange
	c := startCluster(t)
	seedTenantWithAPIKey(t, c.bootstrapPool, 0, "nk")
	srv, valve := keyedSteamServer(t, c, bytes.Repeat([]byte{0x31}, 32))

	// Act
	resp, body := postSteamAuth(t, srv.URL, "nk", steamTestTicket)

	// Assert
	assert.Equal(t, []any{http.StatusBadRequest, 0}, []any{resp.StatusCode, len(valve.keys)}, string(body))
}
