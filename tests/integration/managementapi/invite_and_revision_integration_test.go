//go:build integration

package managementapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/cache/memory"
	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/httpapi"
	"github.com/automoto/gg-scale/internal/projectadmin"
	"github.com/automoto/gg-scale/internal/ratelimit"
)

type heldKey struct{}

// heldGate stops the marked call before its first query that contains match.
type heldGate struct {
	match   string
	reached chan struct{}
	release chan struct{}
}

func newHeldGate(match string) *heldGate {
	return &heldGate{match: match, reached: make(chan struct{}, 1), release: make(chan struct{})}
}

func (g *heldGate) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if ctx.Value(heldKey{}) == nil || !strings.Contains(data.SQL, g.match) {
		return ctx
	}
	select {
	case g.reached <- struct{}{}:
	default:
		return ctx
	}
	select {
	case <-g.release:
	case <-time.After(10 * time.Second):
	}
	return ctx
}

func (g *heldGate) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// overlap runs held until gate stops it, then runs other, then ends held. It
// returns the two errors.
func overlap(t *testing.T, gate *heldGate, held, other func(context.Context) error) (error, error) {
	t.Helper()
	heldDone := make(chan error, 1)
	go func() { heldDone <- held(context.WithValue(context.Background(), heldKey{}, true)) }()
	select {
	case <-gate.reached:
	case err := <-heldDone:
		require.FailNow(t, "the held call ended early", "%v", err)
	case <-time.After(15 * time.Second):
		require.FailNow(t, "the held call did not reach the gate")
	}
	otherDone := make(chan error, 1)
	go func() { otherDone <- other(context.Background()) }()
	var otherErr error
	finished := false
	select {
	case otherErr = <-otherDone:
		finished = true
	case <-time.After(time.Second):
	}
	close(gate.release)
	heldErr := <-heldDone
	if !finished {
		otherErr = <-otherDone
	}
	return heldErr, otherErr
}

func (f *fixture) actor() projectadmin.Actor { return projectadmin.Actor{UserID: f.ownerID} }

// inviteAfterExpiry invites an address that has an expired invite.
func inviteAfterExpiry(t *testing.T, targetPlayer bool) error {
	t.Helper()
	f := newFixture(t)
	inviter := &projectadmin.PlayerInviter{Pool: f.pool, SigningKey: []byte("0123456789abcdef0123456789abcdef")}
	ctx := context.Background()
	var player *int64
	if targetPlayer {
		id := f.player(f.projectA)
		player = &id
	}
	_, err := inviter.Invite(ctx, f.tenantA, f.projectA, "friend@example.com", player, time.Now().Add(-10*24*time.Hour), f.actor())
	require.NoError(t, err)
	require.Equal(t, 1, f.count(`SELECT count(*) FROM player_invitations WHERE expires_at < now()`))
	_, err = inviter.Invite(ctx, f.tenantA, f.projectA, "friend@example.com", player, time.Now(), f.actor())
	return err
}

func TestPlayerInvite_should_allow_a_new_invite_after_the_old_one_expired(t *testing.T) {
	assert.NoError(t, inviteAfterExpiry(t, false))
}

func TestPlayerInvite_control_should_allow_a_new_link_invite_after_the_old_one_expired(t *testing.T) {
	assert.NoError(t, inviteAfterExpiry(t, true))
}

// armedGate marks each query for gate while armed is true.
type armedGate struct {
	gate  *heldGate
	armed atomic.Bool
}

func (a *armedGate) TraceQueryStart(ctx context.Context, c *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if a.armed.Load() {
		ctx = context.WithValue(ctx, heldKey{}, true)
	}
	return a.gate.TraceQueryStart(ctx, c, data)
}

func (a *armedGate) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// lostSave reads the remote config over the management API while a second
// person saves v2, and then writes with the revision of that read. It reports
// if the write replaced v2 although the read did not show v2.
func lostSave(t *testing.T, together bool, gateOn string) bool {
	t.Helper()
	tracer := &armedGate{gate: newHeldGate(gateOn)}
	f := newFixtureWith(t, func(d *httpapi.Deps) {
		var name string
		require.NoError(t, d.Pool.BootstrapQ(context.Background(), func(tx pgx.Tx) error {
			return tx.QueryRow(context.Background(), `SELECT current_database()`).Scan(&name)
		}))
		dsn, err := dsnForDatabase(pg.templateDSN, name)
		require.NoError(t, err)
		cfg, err := pgxpool.ParseConfig(dsn)
		require.NoError(t, err)
		cfg.ConnConfig.Tracer = tracer
		app, err := pgxpool.NewWithConfig(context.Background(), cfg)
		require.NoError(t, err)
		t.Cleanup(app.Close)
		d.Pool = db.NewPool(app)
	})
	set := func(config string, expected *int64) error {
		_, err := projectadmin.SetRemoteConfig(context.Background(), f.pool, f.tenantA, f.projectA, []byte(config), expected, f.actor())
		return err
	}
	require.NoError(t, set(`{"v":1}`, nil))
	tok := f.scopedToken("config:read")
	var got response
	read := func(context.Context) error {
		got = f.do(tok, http.MethodGet, "/v1/project/remote-config", "")
		return nil
	}
	save := func(context.Context) error { return set(`{"v":2}`, nil) }
	if together {
		tracer.armed.Store(true)
		heldErr, otherErr := overlap(t, tracer.gate, read, save)
		require.NoError(t, errors.Join(heldErr, otherErr))
	} else {
		require.NoError(t, errors.Join(read(context.Background()), save(context.Background())))
	}
	require.Equal(t, http.StatusOK, got.status, got.raw)
	var out struct {
		Config   json.RawMessage `json:"config"`
		Revision int64           `json:"revision"`
	}
	require.NoError(t, json.Unmarshal([]byte(got.raw), &out))
	err := set(`{"v":3}`, &out.Revision)
	if err != nil {
		require.ErrorIs(t, err, projectadmin.ErrRevisionConflict)
		return false
	}
	var seen struct {
		V int `json:"v"`
	}
	require.NoError(t, json.Unmarshal(out.Config, &seen))
	return seen.V != 2
}

// The save of the second person can commit before or between the two reads of
// the request.
func TestRevision_a_write_should_not_replace_a_save_that_the_read_did_not_show(t *testing.T) {
	for _, gateOn := range []string{"name: LatestSettingsRevision", "name: GetRemoteConfig :"} {
		t.Run(gateOn, func(t *testing.T) {
			assert.False(t, lostSave(t, true, gateOn))
		})
	}
}

func TestRevision_control_a_write_should_not_replace_a_save_that_came_after_the_read(t *testing.T) {
	assert.False(t, lostSave(t, false, "no query"))
}

// invitesAfterForeignTries lets an admin of tenant A use the project of
// tenant B as often as the limit of one address. It returns the error of the
// first invite of tenant B to that address.
func invitesAfterForeignTries(t *testing.T, tries int) error {
	t.Helper()
	f := newFixture(t)
	store := memory.New()
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	inviter := &projectadmin.PlayerInviter{
		Pool: f.pool, SigningKey: []byte("0123456789abcdef0123456789abcdef"),
	}
	ctx := context.Background()
	seen := &tokensSeen{Limiter: ratelimit.NewCacheLimiter(store)}
	inviter.Throttle = ratelimit.NewInviteThrottle(seen, ratelimit.DefaultInviteLimits, prometheus.NewRegistry())
	for range tries {
		_, err := inviter.Invite(ctx, f.tenantA, f.projectC, "friend@example.com", nil, time.Now(), f.actor())
		require.ErrorIs(t, err, projectadmin.ErrProjectNotInTenant)
	}
	assert.Zero(t, seen.n.Load(), "the limit of a project of another tenant was used")
	_, err := inviter.Invite(ctx, f.tenantB, f.projectC, "friend@example.com", nil, time.Now(), f.actor())
	return err
}

// tokensSeen counts the tokens that were asked for.
type tokensSeen struct {
	ratelimit.Limiter
	n atomic.Int32
}

func (s *tokensSeen) Allow(ctx context.Context, key string, rate, burst float64) (ratelimit.Decision, error) {
	s.n.Add(1)
	return s.Limiter.Allow(ctx, key, rate, burst)
}

func TestPlayerInvite_should_not_use_the_limit_of_a_project_of_another_tenant(t *testing.T) {
	assert.NoError(t, invitesAfterForeignTries(t, 5))
}
