package agones

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/automoto/gg-scale/internal/fleet"
)

// The default limits of the client cache. The host passes its own values
// (FLEET_PLUGIN_CLIENT_CACHE_SIZE, FLEET_PLUGIN_CLIENT_IDLE_TTL) in the
// plugin environment.
const (
	DefaultClientCacheSize = 256
	DefaultClientIdleTTL   = 10 * time.Minute
)

// clientCache keeps one client for each project connection, by connection
// id. A client is used only for a call with the same id, version and values
// (the fingerprint): a call for any other connection never gets it.
//
//   - A newer version replaces the cached client and closes it, which also
//     ends its watch streams: no stream runs on replaced credentials. It
//     also closes each older client that is not cached.
//   - An older version, a connection without an id (a test before the first
//     save), other values of the same version and a connection test get a
//     client that is not cached and is closed when the call ends. A watch
//     of an older version is refused.
//   - A forget closes each client of the connection, cached or not.
//   - A client idle for idleTTL is dropped, and over max entries the least
//     recently used one is dropped. A client in use is never dropped for
//     these two reasons.
type clientCache struct {
	mu      sync.Mutex
	max     int
	idleTTL time.Duration
	now     func() time.Time
	build   func(*fleet.Connection) (*connClient, error)
	entries map[int64]*cacheEntry
	// loose are the clients in use that are not cached, by connection id.
	// A forget closes them too, and a newer version closes the older ones.
	loose map[int64]map[*connClient]struct{}
}

// errStaleWatch is a watch of an older version of a connection than the
// cached client. The credentials of that version were replaced, so it has
// no legitimate watch.
var errStaleWatch = fmt.Errorf("agones: a watch of an older version of the connection: %w", fleet.ErrConnectionPlugin)

type cacheEntry struct {
	client   *connClient
	lastUsed time.Time
	inUse    int
}

func newClientCache(max int, idleTTL time.Duration) *clientCache {
	return &clientCache{
		max:     max,
		idleTTL: idleTTL,
		now:     time.Now,
		build:   newConnClient,
		entries: map[int64]*cacheEntry{},
		loose:   map[int64]map[*connClient]struct{}{},
	}
}

// acquire returns the client of conn and the function that ends its use.
// The caller calls release exactly once, when the call (or its stream) ends.
func (c *clientCache) acquire(conn *fleet.Connection) (*connClient, func(), error) {
	return c.get(conn, false)
}

// acquireWatch is acquire for a watch: a version older than the cached
// client is refused.
func (c *clientCache) acquireWatch(conn *fleet.Connection) (*connClient, func(), error) {
	return c.get(conn, true)
}

// acquireTest returns a client of conn that is not cached, for a connection
// test. A forget and a newer version close it, as any client that is not
// cached.
func (c *clientCache) acquireTest(conn *fleet.Connection) (*connClient, func(), error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.uncached(conn)
}

func (c *clientCache) get(conn *fleet.Connection, watch bool) (*connClient, func(), error) {
	fp := fingerprintOf(conn)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked()
	if conn.ID <= 0 {
		return c.uncached(conn)
	}
	e := c.entries[conn.ID]
	if e != nil && e.client.version == conn.Version && e.client.fingerprint == fp {
		return c.use(e)
	}
	if e != nil && e.client.version > conn.Version && watch {
		return nil, nil, errStaleWatch
	}
	if e != nil && e.client.version >= conn.Version {
		return c.uncached(conn)
	}
	if e != nil {
		// A newer version: the old credentials are replaced.
		delete(c.entries, conn.ID)
		e.client.close()
	}
	c.closeLooseLocked(conn.ID, conn.Version)
	client, err := c.build(conn)
	if err != nil {
		return nil, nil, err
	}
	e = &cacheEntry{client: client}
	c.entries[conn.ID] = e
	got, release, err := c.use(e)
	c.trimLocked()
	return got, release, err
}

// use marks e in use until the returned release runs.
func (c *clientCache) use(e *cacheEntry) (*connClient, func(), error) {
	e.inUse++
	e.lastUsed = c.now()
	var once sync.Once
	return e.client, func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			e.inUse--
			e.lastUsed = c.now()
		})
	}, nil
}

// uncached builds a client for one call; release closes it. The caller
// holds c.mu. A client of a saved connection (an id) is kept in c.loose
// while it is in use.
func (c *clientCache) uncached(conn *fleet.Connection) (*connClient, func(), error) {
	client, err := c.build(conn)
	if err != nil {
		return nil, nil, err
	}
	id := conn.ID
	if id <= 0 {
		return client, client.close, nil
	}
	if c.loose[id] == nil {
		c.loose[id] = map[*connClient]struct{}{}
	}
	c.loose[id][client] = struct{}{}
	var once sync.Once
	return client, func() {
		once.Do(func() {
			c.mu.Lock()
			c.dropLooseLocked(id, client)
			c.mu.Unlock()
			client.close()
		})
	}, nil
}

func (c *clientCache) dropLooseLocked(id int64, client *connClient) {
	delete(c.loose[id], client)
	if len(c.loose[id]) == 0 {
		delete(c.loose, id)
	}
}

// closeLooseLocked closes each client of connection id that is not cached
// and is of a version older than version.
func (c *clientCache) closeLooseLocked(id, version int64) {
	for client := range c.loose[id] {
		if client.version < version {
			client.close()
			c.dropLooseLocked(id, client)
		}
	}
}

// forget drops and closes each client of a connection: the cached one and
// the ones in use that are not cached.
func (c *clientCache) forget(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for client := range c.loose[id] {
		client.close()
	}
	delete(c.loose, id)
	e := c.entries[id]
	if e == nil {
		return
	}
	delete(c.entries, id)
	e.client.close()
}

// sweep drops each client idle for idleTTL.
func (c *clientCache) sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweepLocked()
}

func (c *clientCache) sweepLocked() {
	now := c.now()
	for id, e := range c.entries {
		if e.inUse == 0 && now.Sub(e.lastUsed) >= c.idleTTL {
			delete(c.entries, id)
			e.client.close()
		}
	}
}

// trimLocked drops the least recently used clients that are not in use
// while the cache is over its limit.
func (c *clientCache) trimLocked() {
	for len(c.entries) > c.max {
		var oldestID int64
		var oldest *cacheEntry
		for id, e := range c.entries {
			if e.inUse > 0 {
				continue
			}
			if oldest == nil || e.lastUsed.Before(oldest.lastUsed) {
				oldestID, oldest = id, e
			}
		}
		if oldest == nil {
			return
		}
		delete(c.entries, oldestID)
		oldest.client.close()
	}
}

// fingerprintOf is a hash of every value of conn that a client is built
// from. Each value is written with its length, so two values cannot join
// into one.
func fingerprintOf(conn *fleet.Connection) [32]byte {
	h := sha256.New()
	writeInt(h, conn.ID)
	writeInt(h, conn.Version)
	writeInt(h, conn.TenantID)
	writeInt(h, conn.ProjectID)
	writeMap(h, conn.Settings)
	writeMap(h, conn.Secrets)
	writeInt(h, int64(len(conn.AllowedCIDRs)))
	for _, p := range conn.AllowedCIDRs {
		writeString(h, p)
	}
	writeInt(h, int64(len(conn.AllowedPorts)))
	for _, p := range conn.AllowedPorts {
		writeInt(h, int64(p))
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func writeInt(h hash.Hash, v int64) {
	_ = binary.Write(h, binary.BigEndian, v)
}

func writeString(h hash.Hash, s string) {
	writeInt(h, int64(len(s)))
	_, _ = h.Write([]byte(s))
}

func writeMap(h hash.Hash, m map[string]string) {
	keys := slices.Sorted(maps.Keys(m))
	writeInt(h, int64(len(keys)))
	for _, k := range keys {
		writeString(h, k)
		writeString(h, m[k])
	}
}
