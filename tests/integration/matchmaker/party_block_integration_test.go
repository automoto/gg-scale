//go:build integration

// e2e:bucket a

package matchmaker_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/party"
)

// partyPair is a leader with a party, and a friend who has an invite to it.
type partyPair struct {
	raw              *pgxpool.Pool
	ctx              context.Context
	store            *party.Store
	project          int64
	leader, friend   int64
	party, inviteVer int64
}

func newPartyPair(t *testing.T) partyPair {
	t.Helper()
	raw := startMigratedDB(t)
	tenantID, projectID, leader := seedTenantProjectPlayer(t, raw, "blocked-pair", "leader")
	_, _, friend := seedTenantProjectPlayerInto(t, raw, tenantID, projectID, "friend")
	w := partyPair{raw: raw, ctx: db.WithTenant(context.Background(), tenantID), store: party.NewStore(db.NewPool(raw)),
		project: projectID, leader: leader, friend: friend}
	for _, player := range []int64{leader, friend} {
		w.exec(t, `WITH account AS (INSERT INTO player_accounts(email,password_hash) VALUES('pair-'||$1::bigint::text||'@example.test','test'::bytea) RETURNING id)
			UPDATE project_players SET player_account_id=(SELECT id FROM account) WHERE id=$1`, player)
	}
	w.edge(t, leader, friend, "accepted")
	p, err := w.store.Create(w.ctx, projectID, leader, party.Settings{Mode: "match_only", MinCount: 2, MaxCount: 2, CountMultiple: 1})
	require.NoError(t, err)
	invite, err := w.store.InviteFriend(w.ctx, projectID, p.ID, leader, p.Version, friend)
	require.NoError(t, err)
	w.party, w.inviteVer = p.ID, invite.PartyVersion
	return w
}

func (w partyPair) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := w.raw.Exec(w.ctx, sql, args...)
	require.NoError(t, err)
}

func (w partyPair) edge(t *testing.T, from, to int64, status string) {
	t.Helper()
	w.exec(t, `INSERT INTO friend_edges(from_account_id,to_account_id,status) SELECT a.player_account_id,b.player_account_id,$3
		FROM project_players a,project_players b WHERE a.id=$1 AND b.id=$2
		ON CONFLICT (from_account_id,to_account_id) DO UPDATE SET status=EXCLUDED.status`, from, to, status)
}

func TestParty_should_keep_a_blocked_pair_apart(t *testing.T) {
	for name, tc := range map[string]struct {
		block   func(w partyPair) (from, to int64)
		invites int
		join    error
	}{
		"leader blocked the player": {func(w partyPair) (int64, int64) { return w.leader, w.friend }, 0, party.ErrInvite},
		"player blocked the leader": {func(w partyPair) (int64, int64) { return w.friend, w.leader }, 0, party.ErrInvite},
		"no block":                  {nil, 1, nil},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPartyPair(t)
			code, err := w.store.CreateCode(w.ctx, w.project, w.party, w.leader, w.inviteVer, 1)
			require.NoError(t, err)
			if tc.block != nil {
				from, to := tc.block(w)
				w.edge(t, from, to, "blocked")
			}

			invites, err := w.store.Invites(w.ctx, w.project, w.friend)
			require.NoError(t, err)
			_, joinErr := w.store.JoinCode(w.ctx, w.project, w.friend, code.Code, "127.0.0.1")

			assert.Len(t, invites, tc.invites)
			assert.ErrorIs(t, joinErr, tc.join)
		})
	}
}
