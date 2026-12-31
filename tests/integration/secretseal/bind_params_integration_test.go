//go:build integration

package secretseal_test

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sealArgs keeps the arguments of each SealServerSecret statement. Postgres
// writes the arguments of a statement to its log with
// log_min_duration_statement, log_statement = mod or auto_explain.
type sealArgs struct {
	mu   sync.Mutex
	args [][]any
}

func (r *sealArgs) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "-- name: SealServerSecret ") {
		r.mu.Lock()
		r.args = append(r.args, data.Args)
		r.mu.Unlock()
	}
	return ctx
}

func (r *sealArgs) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestSealServerSecret_should_not_send_the_plain_value_as_an_argument(t *testing.T) {
	// Arrange
	_, owner := storeDB(t)
	seedRow(t, owner, testSecretName, plainSecret, nil)
	rec := &sealArgs{}
	recording := appPoolWithHook(t, rec)

	// Act
	openStore(t, recording, keyring(t, rootKeyA))

	// Assert
	require.NotEmpty(t, rec.args, "no SealServerSecret statement ran")
	sent := false
	for _, args := range rec.args {
		for _, a := range args {
			if b, ok := a.([]byte); ok && bytes.Contains(b, plainSecret) {
				sent = true
			}
		}
	}
	assert.False(t, sent)
}
