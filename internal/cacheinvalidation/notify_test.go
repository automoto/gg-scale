package cacheinvalidation

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"

	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// fakeTx records the arguments of each Exec. The embedded DBTX is nil, so any
// other method panics: the helpers must only Exec.
type fakeTx struct {
	sqlcgen.DBTX
	execs int
	args  []any
}

func (f *fakeTx) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	f.execs++
	f.args = args
	return pgconn.CommandTag{}, nil
}

func (f *fakeTx) payloads() []string {
	if len(f.args) < 2 {
		return nil
	}
	return f.args[1].([]string)
}

func TestNotify_should_send_payloads_the_listener_applies(t *testing.T) {
	tests := []struct {
		name          string
		notify        func(context.Context, sqlcgen.DBTX) error
		wantTenants   []int64
		wantOverrides []int64
		wantPlayers   []int64
	}{
		{
			name:        "api_keys",
			notify:      func(ctx context.Context, tx sqlcgen.DBTX) error { return NotifyAPIKeys(ctx, tx, 7) },
			wantTenants: []int64{7},
		},
		{
			name:          "overrides",
			notify:        func(ctx context.Context, tx sqlcgen.DBTX) error { return NotifyOverrides(ctx, tx, 8) },
			wantOverrides: []int64{8},
		},
		{
			name:        "session_epochs",
			notify:      func(ctx context.Context, tx sqlcgen.DBTX) error { return NotifySessionEpochs(ctx, tx, 9, 10) },
			wantPlayers: []int64{9, 10},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tx := &fakeTx{}
			keys, overrides, epochs := &fakeKeys{}, &fakeOverrides{}, &fakeEpochs{}
			listener := New(nil, keys, overrides, epochs, nil)

			err := tt.notify(context.Background(), tx)
			for _, payload := range tx.payloads() {
				listener.handle(payload)
			}

			assert.NoError(t, err)
			assert.Equal(t, Channel, tx.args[0])
			assert.Equal(t, tt.wantTenants, keys.tenants)
			assert.Equal(t, tt.wantOverrides, overrides.tenants)
			assert.Equal(t, tt.wantPlayers, epochs.players)
		})
	}
}

func TestNotifySessionEpochs_should_not_query_when_no_players(t *testing.T) {
	tx := &fakeTx{}

	_ = NotifySessionEpochs(context.Background(), tx)

	assert.Zero(t, tx.execs)
}
