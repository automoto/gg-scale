package agones

import (
	"crypto/sha256"
	"encoding/binary"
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
//     ends its watch streams: no stream runs on replaced credentials.
//   - An older version, a connection without an id (a test before the first
//     save) and other values of the same version get a client that is not
//     cached and is closed when the call ends.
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
}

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
	}
}

// acquire returns the client of conn and the function that ends its use.
// The caller calls release exactly once, when the call (or its stream) ends.
func (c *clientCache) acquire(conn *fleet.Connection) (*connClient, func(), error) {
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
	if e != nil && e.client.version >= conn.Version {
		return c.uncached(conn)
	}
	if e != nil {
		// A newer version: the old credentials are replaced.
		delete(c.entries, conn.ID)
		e.client.close()
	}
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

// uncached builds a client for one call; release closes it.
func (c *clientCache) uncached(conn *fleet.Connection) (*connClient, func(), error) {
	client, err := c.build(conn)
	if err != nil {
		return nil, nil, err
	}
	return client, client.close, nil
}

// forget drops and closes the client of a connection.
func (c *clientCache) forget(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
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
