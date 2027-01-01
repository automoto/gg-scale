package agones

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/automoto/gg-scale/internal/fleet"
)

// testCache is a cache whose clients hold no network state, with a clock
// that the test moves.
type testCache struct {
	*clientCache
	now    time.Time
	builds int
}

func newTestCache(size int, ttl time.Duration) *testCache {
	tc := &testCache{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	tc.clientCache = newClientCache(size, ttl)
	tc.clientCache.now = func() time.Time { return tc.now }
	tc.build = func(conn *fleet.Connection) (*connClient, error) {
		tc.builds++
		return newTestClient(conn), nil
	}
	return tc
}

func newTestClient(conn *fleet.Connection) *connClient {
	return newClientShell(conn, &http.Transport{})
}

func (c *clientCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func (c *clientCache) looseLen() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, set := range c.loose {
		n += len(set)
	}
	return n
}

func (c *clientCache) ids() []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Sorted(maps.Keys(c.entries))
}

func cacheConn(id, version int64) *fleet.Connection {
	return &fleet.Connection{
		ID: id, Version: version, TenantID: 1, ProjectID: 2,
		Settings:     map[string]string{"namespace": fmt.Sprintf("ns-%d", id)},
		Secrets:      fleet.Secrets{"service_account_token": fmt.Sprintf("tok-%d-%d", id, version)},
		AllowedCIDRs: []string{"127.0.0.0/8"},
	}
}

func (tc *testCache) get(t *testing.T, conn *fleet.Connection) *connClient {
	t.Helper()
	c, release, err := tc.acquire(conn)
	require.NoError(t, err)
	release()
	return c
}

func TestClientCache_should_reuse_the_client_of_the_same_id_and_version(t *testing.T) {
	tc := newTestCache(8, time.Minute)

	first := tc.get(t, cacheConn(1, 1))
	second := tc.get(t, cacheConn(1, 1))

	assert.Same(t, first, second)
}

func TestClientCache_should_replace_the_client_of_a_lower_version(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	old := tc.get(t, cacheConn(1, 1))

	newer := tc.get(t, cacheConn(1, 2))

	assert.Equal(t, []any{true, false}, []any{old.isClosed(), newer.isClosed()})
}

func TestClientCache_should_keep_the_newer_client_after_a_replace(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	tc.get(t, cacheConn(1, 1))
	newer := tc.get(t, cacheConn(1, 2))

	again := tc.get(t, cacheConn(1, 2))

	assert.Same(t, newer, again)
}

func TestClientCache_should_give_an_older_version_a_client_that_is_not_cached(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	newer := tc.get(t, cacheConn(1, 2))

	older, release, err := tc.acquire(cacheConn(1, 1))
	require.NoError(t, err)
	release()

	assert.Equal(t, []any{false, true, false}, []any{older == newer, older.isClosed(), newer.isClosed()})
}

func TestClientCache_should_not_cache_a_connection_without_an_id(t *testing.T) {
	tc := newTestCache(8, time.Minute)

	first := tc.get(t, cacheConn(0, 0))
	second := tc.get(t, cacheConn(0, 0))

	assert.Equal(t, []any{false, 0}, []any{first == second, tc.len()})
}

// Same id and version with other values (a copy of the row, another tenant,
// another allow-list) never gets the cached client.
func TestClientCache_should_not_hand_the_client_to_other_values_of_the_same_version(t *testing.T) {
	changes := map[string]func(c *fleet.Connection){
		"should_not_for_another_token":      func(c *fleet.Connection) { c.Secrets["service_account_token"] = "other" },
		"should_not_for_another_allow_list": func(c *fleet.Connection) { c.AllowedCIDRs = nil },
		"should_not_for_another_port_list":  func(c *fleet.Connection) { c.AllowedPorts = []uint16{8443} },
		"should_not_for_another_address":    func(c *fleet.Connection) { c.Settings["api_url"] = "https://203.0.113.9" },
		"should_not_for_another_namespace":  func(c *fleet.Connection) { c.Settings["namespace"] = "other" },
		"should_not_for_another_tenant":     func(c *fleet.Connection) { c.TenantID = 7 },
		"should_not_for_another_project":    func(c *fleet.Connection) { c.ProjectID = 7 },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			tc := newTestCache(8, time.Minute)
			cached := tc.get(t, cacheConn(1, 1))
			other := cacheConn(1, 1)
			change(other)

			got := tc.get(t, other)

			assert.NotSame(t, cached, got)
		})
	}
}

// The fingerprint keeps each value apart: moving text from one value to the
// next gives another fingerprint.
func TestFingerprint_should_not_join_two_values_into_one(t *testing.T) {
	a := cacheConn(1, 1)
	a.Settings = map[string]string{"ab": "c"}
	b := cacheConn(1, 1)
	b.Settings = map[string]string{"a": "bc"}

	assert.NotEqual(t, fingerprintOf(a), fingerprintOf(b))
}

func TestClientCache_forget_should_drop_and_close_the_client(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	old := tc.get(t, cacheConn(1, 1))

	tc.forget(1)
	again := tc.get(t, cacheConn(1, 1))

	assert.Equal(t, []any{true, false}, []any{old.isClosed(), old == again})
}

func TestClientCache_should_drop_the_least_recently_used_client_over_the_limit(t *testing.T) {
	tc := newTestCache(2, time.Hour)
	first := tc.get(t, cacheConn(1, 1))
	tc.now = tc.now.Add(time.Second)
	tc.get(t, cacheConn(2, 1))
	tc.now = tc.now.Add(time.Second)
	tc.get(t, cacheConn(1, 1))
	tc.now = tc.now.Add(time.Second)

	tc.get(t, cacheConn(3, 1))

	assert.Equal(t, []any{2, []int64{1, 3}, false}, []any{tc.len(), tc.ids(), first.isClosed()})
}

func TestClientCache_should_not_drop_a_client_in_use(t *testing.T) {
	tc := newTestCache(1, time.Hour)
	inUse, release, err := tc.acquire(cacheConn(1, 1))
	require.NoError(t, err)
	defer release()

	tc.get(t, cacheConn(2, 1))

	assert.Equal(t, []any{false, []int64{1, 2}}, []any{inUse.isClosed(), tc.ids()})
}

func TestClientCache_should_drop_a_client_idle_for_the_ttl(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	old := tc.get(t, cacheConn(1, 1))
	tc.now = tc.now.Add(time.Minute)

	tc.sweep()

	assert.Equal(t, []any{0, true}, []any{tc.len(), old.isClosed()})
}

func TestClientCache_should_keep_a_client_used_within_the_ttl(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	tc.get(t, cacheConn(1, 1))
	tc.now = tc.now.Add(59 * time.Second)

	tc.sweep()

	assert.Equal(t, 1, tc.len())
}

func TestClientCache_should_drop_an_idle_client_at_the_next_call(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	old := tc.get(t, cacheConn(1, 1))
	tc.now = tc.now.Add(2 * time.Minute)

	tc.get(t, cacheConn(2, 1))

	assert.Equal(t, []any{[]int64{2}, true}, []any{tc.ids(), old.isClosed()})
}

func TestClientCache_sweep_should_not_drop_a_client_in_use(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	inUse, release, err := tc.acquire(cacheConn(1, 1))
	require.NoError(t, err)
	defer release()
	tc.now = tc.now.Add(time.Hour)

	tc.sweep()

	assert.Equal(t, []any{false, []int64{1}}, []any{inUse.isClosed(), tc.ids()})
}

// A stale version has no legitimate watch: a watch of a version older than
// the cached client is refused.
func TestClientCache_should_refuse_a_watch_of_a_version_older_than_the_cached_client(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	tc.get(t, cacheConn(1, 2))

	_, _, err := tc.acquireWatch(cacheConn(1, 1))

	assert.ErrorIs(t, err, fleet.ErrConnectionPlugin)
}

func TestClientCache_should_give_a_watch_of_the_cached_version_the_cached_client(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	cached := tc.get(t, cacheConn(1, 2))

	got, release, err := tc.acquireWatch(cacheConn(1, 2))
	require.NoError(t, err)
	release()

	assert.Same(t, cached, got)
}

// holdUncached returns a client of conn that is not cached and that stays in
// use until the test ends.
func (tc *testCache) holdUncached(t *testing.T, acquire func(*fleet.Connection) (*connClient, func(), error), conn *fleet.Connection) *connClient {
	t.Helper()
	c, release, err := acquire(conn)
	require.NoError(t, err)
	t.Cleanup(release)
	return c
}

// Each client of a connection that is not cached is closed by a forget too:
// no call or stream keeps running on replaced or deleted credentials.
func TestClientCache_forget_should_close_each_client_of_the_connection_that_is_not_cached(t *testing.T) {
	cases := map[string]func(tc *testCache, t *testing.T) *connClient{
		"should_close_an_older_version": func(tc *testCache, t *testing.T) *connClient {
			return tc.holdUncached(t, tc.acquire, cacheConn(1, 1))
		},
		"should_close_other_values_of_the_same_version": func(tc *testCache, t *testing.T) *connClient {
			other := cacheConn(1, 2)
			other.Secrets["service_account_token"] = "other"
			return tc.holdUncached(t, tc.acquireWatch, other)
		},
		"should_close_a_connection_test": func(tc *testCache, t *testing.T) *connClient {
			return tc.holdUncached(t, tc.acquireTest, cacheConn(1, 2))
		},
	}
	for name, hold := range cases {
		t.Run(name, func(t *testing.T) {
			tc := newTestCache(8, time.Minute)
			tc.get(t, cacheConn(1, 2))
			loose := hold(tc, t)

			tc.forget(1)

			assert.True(t, loose.isClosed())
		})
	}
}

func TestClientCache_newer_version_should_close_each_older_client_that_is_not_cached(t *testing.T) {
	cases := map[string]func(tc *testCache, t *testing.T) *connClient{
		"should_close_an_older_version": func(tc *testCache, t *testing.T) *connClient {
			return tc.holdUncached(t, tc.acquire, cacheConn(1, 1))
		},
		"should_close_other_values_of_the_cached_version": func(tc *testCache, t *testing.T) *connClient {
			other := cacheConn(1, 2)
			other.Secrets["service_account_token"] = "other"
			return tc.holdUncached(t, tc.acquireWatch, other)
		},
		"should_close_a_connection_test": func(tc *testCache, t *testing.T) *connClient {
			return tc.holdUncached(t, tc.acquireTest, cacheConn(1, 2))
		},
	}
	for name, hold := range cases {
		t.Run(name, func(t *testing.T) {
			tc := newTestCache(8, time.Minute)
			tc.get(t, cacheConn(1, 2))
			loose := hold(tc, t)

			tc.get(t, cacheConn(1, 3))

			assert.True(t, loose.isClosed())
		})
	}
}

// A newer version closes only the older clients of its own connection.
func TestClientCache_newer_version_should_not_close_a_client_of_another_connection(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	tc.get(t, cacheConn(2, 2))
	other := tc.holdUncached(t, tc.acquire, cacheConn(2, 1))

	tc.get(t, cacheConn(1, 3))

	assert.False(t, other.isClosed())
}

// A client that is not cached is closed and let go when its call ends.
func TestClientCache_should_let_go_of_a_client_that_is_not_cached_when_its_call_ends(t *testing.T) {
	tc := newTestCache(8, time.Minute)
	tc.get(t, cacheConn(1, 2))
	loose, release, err := tc.acquireTest(cacheConn(1, 2))
	require.NoError(t, err)

	release()

	assert.Equal(t, []any{true, 0}, []any{loose.isClosed(), tc.looseLen()})
}

// Many calls of many connections at the same time: each gets a client of its
// own connection. Run with -race.
func TestClientCache_concurrent_calls_should_never_get_the_client_of_another_connection(t *testing.T) {
	tc := newTestCache(4, time.Minute)
	var mu sync.Mutex
	tc.build = func(conn *fleet.Connection) (*connClient, error) {
		mu.Lock()
		defer mu.Unlock()
		return newTestClient(conn), nil
	}
	var wg sync.WaitGroup
	wrong := make(chan string, 1000)
	for i := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn := cacheConn(int64(i%7+1), int64(i%3+1))
			c, release, err := tc.acquire(conn)
			if err != nil {
				wrong <- err.Error()
				return
			}
			defer release()
			if c.fingerprint != fingerprintOf(conn) {
				wrong <- fmt.Sprintf("connection %d version %d got another client", conn.ID, conn.Version)
			}
		}()
	}
	wg.Wait()
	close(wrong)

	var got []string
	for w := range wrong {
		got = append(got, w)
	}
	assert.Empty(t, got)
}
