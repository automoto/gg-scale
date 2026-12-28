//go:build integration

// e2e:bucket a

package httpapi_test

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The unique index on the id cannot hold a value of this size. Random bytes,
// because Postgres compresses a value that repeats.
func TestCustomToken_should_answer_400_when_the_external_id_is_too_long_for_the_index(t *testing.T) {
	c := startCluster(t)
	tenantID, _ := seedTenantWithAPIKey(t, c.bootstrapPool, 0, "long-id")
	priv := seedCustomTokenKey(t, c, tenantID)
	srv, _ := newFullStackServer(t, c)
	raw := make([]byte, 4096)
	_, err := rand.Read(raw)
	require.NoError(t, err)

	resp, _ := doJSON(t, http.MethodPost, srv.URL+"/v1/auth/custom-token", "long-id",
		map[string]string{"token": signCustomToken(t, priv, base64.RawURLEncoding.EncodeToString(raw))})

	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}
