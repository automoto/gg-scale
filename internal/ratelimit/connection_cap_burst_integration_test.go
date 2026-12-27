//go:build integration

package ratelimit

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// delayProxy forwards TCP to target and adds rtt/2 in each direction.
func delayProxy(t *testing.T, target string, rtt time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	type chunk struct {
		at   time.Time
		data []byte
	}
	pipe := func(dst, src net.Conn) {
		q := make(chan chunk, 4096)
		go func() {
			defer close(q)
			for {
				buf := make([]byte, 32768)
				n, err := src.Read(buf)
				if n > 0 {
					q <- chunk{time.Now().Add(rtt / 2), buf[:n]}
				}
				if err != nil {
					return
				}
			}
		}()
		for c := range q {
			time.Sleep(time.Until(c.at))
			if _, err := dst.Write(c.data); err != nil {
				break
			}
		}
		_ = dst.Close()
		_, _ = io.Copy(io.Discard, src)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			go pipe(up, c)
			go pipe(c, up)
		}
	}()
	return ln.Addr().String()
}

// acquiresAtRTT opens n connections of one tenant, one after the other, on a
// server that has this round trip time to Postgres.
func acquiresAtRTT(t *testing.T, rtt time.Duration, n int) (granted, emergency, refused int) {
	t.Helper()
	dsn := capDSN(t)
	admin, err := pgx.Connect(context.Background(), dsn)
	require.NoError(t, err)
	defer admin.Close(context.Background()) //nolint:errcheck
	_, err = admin.Exec(context.Background(), "INSERT INTO tenants (id, name) VALUES (7001, 'rtt')")
	require.NoError(t, err)
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.Host = delayProxy(t, u.Host, rtt)
	c := NewPostgresConnectionCap(capPool(t, u.String()), "eu-west", nil, 2*time.Second)
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	for range n {
		d, err := c.Acquire(context.Background(), 7001, CapLimits{Sustained: 2500, Ceiling: 5000})
		require.NoError(t, err)
		switch {
		case d.Emergency:
			emergency++
		case d.Allowed:
			granted++
		default:
			refused++
		}
	}
	t.Logf("rtt %s: granted %d, emergency %d, refused %d", rtt, granted, emergency, refused)
	return granted, emergency, refused
}

func TestPostgresConnectionCap_should_grant_connections_when_the_database_is_in_another_region(t *testing.T) {
	for _, rtt := range []time.Duration{25, 50, 80} {
		t.Run(fmt.Sprintf("rtt_%dms", rtt), func(t *testing.T) {
			_, emergency, refused := acquiresAtRTT(t, rtt*time.Millisecond, 20)

			assert.Zero(t, emergency+refused, "connections refused with 0 of 2500 in use")
		})
	}
}

func TestPostgresConnectionCap_control_should_grant_connections_when_the_database_is_near(t *testing.T) {
	_, emergency, refused := acquiresAtRTT(t, 2*time.Millisecond, 20)

	assert.Zero(t, emergency+refused)
}

// burstAfterQuietHour: one server holds `quiet` sockets for one hour with no
// Sync (renewals only), then has 120 sockets, renews, and asks for one more
// block. It returns the burst budget that is left.
func burstAfterQuietHour(t *testing.T, renewBeforeSync bool) (time.Duration, grantResult) {
	t.Helper()
	ctx := context.Background()
	dsn := capDSN(t)
	admin, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	defer admin.Close(ctx) //nolint:errcheck
	_, err = admin.Exec(ctx, "INSERT INTO tenants (id, name) VALUES (7001, 'burst')")
	require.NoError(t, err)
	store := newPostgresGrantStore(capPool(t, dsn))
	caps := CapLimits{Sustained: 100, Ceiling: 200}
	sync := func(used int64) grantResult {
		res, err := store.Sync(ctx, grantRequest{TenantID: 7001, Region: "us-east", HolderID: "a", Used: used, Requested: 32, Caps: caps, Lease: time.Minute})
		require.NoError(t, err)
		return res
	}
	sync(90) // 90 sockets, allocation 122
	// One hour passes. Only the renew loop talks to the store.
	_, err = admin.Exec(ctx, "UPDATE realtime_connection_cap_states SET last_assessed_at = last_assessed_at - interval '1 hour'")
	require.NoError(t, err)
	if renewBeforeSync {
		// 30 more players connect now; the local grant covers them.
		renewed, err := store.Renew(ctx, grantRenewRequest{Region: "us-east", HolderID: "a", Lease: time.Minute, Grants: []grantRenewal{{TenantID: 7001, Used: 120}}})
		require.NoError(t, err)
		require.Len(t, renewed, 1)
	}
	res := sync(122)
	var left int64
	require.NoError(t, admin.QueryRow(ctx, "SELECT burst_remaining_ns FROM realtime_connection_cap_states").Scan(&left))
	return time.Duration(left), res
}

func TestPostgresGrantStore_should_keep_the_burst_budget_when_the_tenant_was_above_sustained_for_seconds(t *testing.T) {
	left, res := burstAfterQuietHour(t, true)

	assert.Greater(t, left, 9*time.Minute, "the burst of a few seconds was charged for the full hour")
	assert.Equal(t, int64(154), res.Allocated, "refused with reason %q", res.Reason)
}

func TestPostgresGrantStore_control_should_keep_the_burst_budget_when_no_renewal_ran_before_the_sync(t *testing.T) {
	left, res := burstAfterQuietHour(t, false)

	assert.Greater(t, left, 9*time.Minute)
	assert.Equal(t, int64(154), res.Allocated)
}

// capTenant gives a new database with tenant 7001 and an admin connection.
func capTenant(t *testing.T) (*pgx.Conn, *postgresGrantStore) {
	t.Helper()
	ctx := context.Background()
	dsn := capDSN(t)
	admin, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close(ctx) })
	_, err = admin.Exec(ctx, "INSERT INTO tenants (id, name) VALUES (7001, 'cap')")
	require.NoError(t, err)
	return admin, newPostgresGrantStore(capPool(t, dsn))
}

// Server a has 60 of 100 places, and its lease is about to end. Its renewal
// writes the row in time but commits after the end. A Sync of server b in
// between must see the renewed row.
func TestPostgresGrantStore_should_stay_under_the_ceiling_when_a_renewal_commits_after_the_lease_end(t *testing.T) {
	ctx := context.Background()
	admin, store := capTenant(t)
	_, err := admin.Exec(ctx, "INSERT INTO tenants (id, name) VALUES (7002, 'second')")
	require.NoError(t, err)
	sync := func(tenantID int64, holder string, used, requested int64) error {
		_, err := store.Sync(ctx, grantRequest{TenantID: tenantID, Region: "us-east", HolderID: holder, Used: used, Requested: requested, Caps: CapLimits{Sustained: 100, Ceiling: 100}, Lease: time.Minute})
		return err
	}
	require.NoError(t, sync(7001, "a", 60, 4))
	require.NoError(t, sync(7002, "a", 60, 4))
	_, err = admin.Exec(ctx, "UPDATE realtime_connection_grants SET expires_at = clock_timestamp() + interval '1 second'")
	require.NoError(t, err)
	// The row of the second tenant keeps the renewal open.
	blocker, err := admin.Begin(ctx)
	require.NoError(t, err)
	_, err = blocker.Exec(ctx, "SELECT 1 FROM realtime_connection_grants WHERE tenant_id = 7002 FOR UPDATE")
	require.NoError(t, err)
	renewed := make(chan error, 1)
	go func() {
		_, err := store.Renew(ctx, grantRenewRequest{Region: "us-east", HolderID: "a", Lease: time.Minute, Grants: []grantRenewal{{TenantID: 7001, Used: 60}, {TenantID: 7002, Used: 60}}})
		renewed <- err
	}()
	time.Sleep(1200 * time.Millisecond)
	synced := make(chan error, 1)
	go func() { synced <- sync(7001, "b", 0, 100) }()
	time.Sleep(300 * time.Millisecond)
	require.NoError(t, blocker.Rollback(ctx))
	require.NoError(t, <-renewed)
	require.NoError(t, <-synced)

	var allocated int64
	require.NoError(t, admin.QueryRow(ctx, "SELECT sum(allocated) FROM realtime_connection_grants WHERE tenant_id = 7001").Scan(&allocated))
	assert.Equal(t, int64(100), allocated)
}

// budgetAfterBurstHour: server a holds 200 sockets (2 x sustained) for one hour
// after its last Sync. Then server b asks for a block. When crashed is true, the
// lease of a ended just before that. It returns the burst budget that is left.
func budgetAfterBurstHour(t *testing.T, crashed bool) time.Duration {
	t.Helper()
	ctx := context.Background()
	admin, store := capTenant(t)
	sync := func(holder string, used int64) {
		_, err := store.Sync(ctx, grantRequest{TenantID: 7001, Region: "us-east", HolderID: holder, Used: used, Requested: 32, Caps: CapLimits{Sustained: 100, Ceiling: 400}, Lease: time.Minute})
		require.NoError(t, err)
	}
	sync("a", 200)
	_, err := admin.Exec(ctx, "UPDATE realtime_connection_cap_states SET last_assessed_at = last_assessed_at - interval '1 hour'")
	require.NoError(t, err)
	if crashed {
		_, err = admin.Exec(ctx, "UPDATE realtime_connection_grants SET expires_at = now() - interval '1 second'")
		require.NoError(t, err)
	}
	sync("b", 1)
	var left int64
	require.NoError(t, admin.QueryRow(ctx, "SELECT burst_remaining_ns FROM realtime_connection_cap_states").Scan(&left))
	return time.Duration(left)
}

func TestPostgresGrantStore_should_charge_the_burst_of_a_server_that_crashed(t *testing.T) {
	assert.Less(t, budgetAfterBurstHour(t, true), time.Second, "one hour at 2 x sustained was not charged")
}

func TestPostgresGrantStore_control_should_charge_the_burst_of_a_live_server(t *testing.T) {
	assert.Zero(t, budgetAfterBurstHour(t, false))
}

// renewHookStore runs before each Renew, after the cap took its snapshot.
type renewHookStore struct {
	grantStore
	before func()
}

func (s renewHookStore) Renew(ctx context.Context, req grantRenewRequest) (map[int64]struct{}, error) {
	s.before()
	return s.grantStore.Renew(ctx, req)
}

// rowUsedAfterRenew: 3 sockets are open when the renewal takes its snapshot.
// change runs between the snapshot and the UPDATE. It returns the open sockets
// and the count in the row.
func rowUsedAfterRenew(t *testing.T, change func(*LeasedConnectionCap)) (open, row int64) {
	t.Helper()
	ctx := context.Background()
	admin, store := capTenant(t)
	hook := &renewHookStore{grantStore: store}
	c := newLeasedConnectionCap(hook, nil, leasedCapOptions{Region: "us-east", HolderID: "a", RenewInterval: -1})
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	hook.before = func() { change(c) }
	for range 3 {
		d, err := c.Acquire(ctx, 7001, CapLimits{Sustained: 100, Ceiling: 200})
		require.NoError(t, err)
		require.True(t, d.Allowed)
	}

	c.renewAll()

	require.NoError(t, admin.QueryRow(ctx, "SELECT used FROM realtime_connection_grants").Scan(&row))
	return c.grants[7001].used, row
}

func TestLeasedConnectionCap_should_store_the_open_count_when_sockets_change_during_a_renewal(t *testing.T) {
	open, row := rowUsedAfterRenew(t, func(c *LeasedConnectionCap) {
		// All three sockets close. The next connection writes a new row.
		for range 3 {
			require.NoError(t, c.Release(context.Background(), 7001))
		}
		_, err := c.Acquire(context.Background(), 7001, CapLimits{Sustained: 100, Ceiling: 200})
		require.NoError(t, err)
	})

	assert.LessOrEqual(t, row, open, "the row has more sockets than the server")
}

func TestLeasedConnectionCap_control_should_store_the_open_count_when_nothing_changes(t *testing.T) {
	open, row := rowUsedAfterRenew(t, func(*LeasedConnectionCap) {})

	assert.LessOrEqual(t, row, open)
}
