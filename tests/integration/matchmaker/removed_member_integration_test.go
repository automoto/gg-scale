//go:build integration

// e2e:bucket b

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

// removedMember is a party of a leader and a friend, and the friend is the one
// that the leader removes.
type removedMember struct {
	store           *party.Store
	ctx             context.Context
	project         int64
	leader, friend  int64
	party           *party.Party
	bootstrapDBPool *pgxpool.Pool
}

func newRemovedMember(t *testing.T) *removedMember {
	t.Helper()
	pool := startMigratedDB(t)
	tenantID, projectID, leader := seedTenantProjectPlayer(t, pool, "removed-member", "leader")
	_, _, friend := seedTenantProjectPlayerInto(t, pool, tenantID, projectID, "friend")
	ctx := db.WithTenant(context.Background(), tenantID)
	for _, player := range []int64{leader, friend} {
		_, err := pool.Exec(ctx, `WITH account AS (INSERT INTO player_accounts(email,password_hash) VALUES('party-'||$1::bigint::text||'@example.test','test'::bytea) RETURNING id) UPDATE project_players SET player_account_id=(SELECT id FROM account) WHERE id=$1`, player)
		require.NoError(t, err)
	}
	_, err := pool.Exec(ctx, `INSERT INTO friend_edges(from_account_id,to_account_id,status) SELECT a.player_account_id,b.player_account_id,'accepted' FROM project_players a,project_players b WHERE a.id=$1 AND b.id=$2`, leader, friend)
	require.NoError(t, err)
	store := party.NewStore(db.NewPool(pool))
	p, err := store.Create(ctx, projectID, leader, party.Settings{Mode: "match_only", MinCount: 2, MaxCount: 4, CountMultiple: 1})
	require.NoError(t, err)
	return &removedMember{store: store, ctx: ctx, project: projectID, leader: leader, friend: friend, party: p, bootstrapDBPool: pool}
}

func (r *removedMember) invite(t *testing.T) *party.Invite {
	t.Helper()
	inv, err := r.store.InviteFriend(r.ctx, r.project, r.party.ID, r.leader, r.party.Version, r.friend)
	require.NoError(t, err)
	r.party.Version = inv.PartyVersion
	return inv
}

func (r *removedMember) joinWithCode(t *testing.T) string {
	t.Helper()
	code, err := r.store.CreateCode(r.ctx, r.project, r.party.ID, r.leader, r.party.Version, 7)
	require.NoError(t, err)
	r.party, err = r.store.JoinCode(r.ctx, r.project, r.friend, code.Code, "127.0.0.1")
	require.NoError(t, err)
	return code.Code
}

func (r *removedMember) remove(t *testing.T) {
	t.Helper()
	var err error
	r.party, err = r.store.Remove(r.ctx, r.project, r.party.ID, r.leader, r.friend, false)
	require.NoError(t, err)
}

func TestPartyRemove_should_end_an_invite_that_the_player_did_not_use(t *testing.T) {
	r := newRemovedMember(t)
	inv := r.invite(t)
	r.joinWithCode(t)
	r.remove(t)

	_, err := r.store.ResolveInvite(r.ctx, r.project, inv.ID, r.friend, r.party.Version, true)

	assert.ErrorIs(t, err, party.ErrInvite)
}

// A member of an older release can still have an open invite.
func TestPartyRemove_should_end_an_invite_that_is_open_for_a_member(t *testing.T) {
	r := newRemovedMember(t)
	inv := r.invite(t)
	r.joinWithCode(t)
	_, err := r.bootstrapDBPool.Exec(r.ctx, `UPDATE party_invites SET status='pending' WHERE id=$1`, inv.ID)
	require.NoError(t, err)
	r.remove(t)

	_, err = r.store.ResolveInvite(r.ctx, r.project, inv.ID, r.friend, r.party.Version, true)

	assert.ErrorIs(t, err, party.ErrInvite)
}

func TestPartyRemove_should_end_the_code_of_the_party(t *testing.T) {
	r := newRemovedMember(t)
	code := r.joinWithCode(t)
	r.remove(t)

	_, err := r.store.JoinCode(r.ctx, r.project, r.friend, code, "127.0.0.1")

	assert.ErrorIs(t, err, party.ErrInvite)
}

func TestPartyLeave_should_keep_the_code_of_the_party(t *testing.T) {
	r := newRemovedMember(t)
	code := r.joinWithCode(t)
	_, err := r.store.Remove(r.ctx, r.project, r.party.ID, r.friend, r.friend, false)
	require.NoError(t, err)

	_, err = r.store.JoinCode(r.ctx, r.project, r.friend, code, "127.0.0.1")

	assert.NoError(t, err)
}

func TestPartyInvite_should_refuse_a_player_who_is_a_member(t *testing.T) {
	r := newRemovedMember(t)
	r.joinWithCode(t)

	_, err := r.store.InviteFriend(r.ctx, r.project, r.party.ID, r.leader, r.party.Version, r.friend)

	assert.ErrorIs(t, err, party.ErrMembership)
}

func TestPartyRemove_should_let_the_leader_invite_the_player_again(t *testing.T) {
	r := newRemovedMember(t)
	r.joinWithCode(t)
	r.remove(t)
	inv := r.invite(t)

	_, err := r.store.ResolveInvite(r.ctx, r.project, inv.ID, r.friend, inv.PartyVersion, true)

	assert.NoError(t, err)
}
