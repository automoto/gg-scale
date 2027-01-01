package agones_test

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agonesbackend "github.com/automoto/gg-scale/internal/fleet/agones"
)

// The health check of the platform cluster honours the deadline of its
// context.
func TestHealthCheck_of_the_platform_cluster_should_end_at_the_deadline_of_the_context(t *testing.T) {
	c := newCluster(t)
	c.set(func(c *cluster) { c.hang = true })
	be, err := agonesbackend.NewFromEnvVars(agonesbackend.Config{Namespace: "games"}, c.srv.URL, "platform-token", base64.StdEncoding.EncodeToString([]byte(c.caPEM())))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()

	err = be.HealthCheck(ctx, nil)

	assert.Equal(t, []any{true, true}, []any{err != nil, time.Since(start) < 5*time.Second})
}

func TestHealthCheck_of_the_platform_cluster_should_ask_for_the_version(t *testing.T) {
	c := newCluster(t)
	be, err := agonesbackend.NewFromEnvVars(agonesbackend.Config{Namespace: "games"}, c.srv.URL, "platform-token", base64.StdEncoding.EncodeToString([]byte(c.caPEM())))
	require.NoError(t, err)

	err = be.HealthCheck(t.Context(), nil)

	require.NoError(t, err)
	assert.Equal(t, []string{"/version", "Bearer platform-token"}, []string{c.snapshot()[0].path, c.snapshot()[0].auth})
}
