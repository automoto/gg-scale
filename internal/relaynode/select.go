package relaynode

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

// ErrNoEligibleNodes is returned when no node can be advertised.
var ErrNoEligibleNodes = errors.New("relaynode: no eligible relay nodes")

// cacheTTL is how long a Selector reuses one read of the eligible nodes. The
// set changes at most once per ProbeInterval, so a short reuse saves a
// database round trip per credential request at little cost in freshness.
const cacheTTL = 2 * time.Second

// EligibleFunc lists the nodes relay credentials may advertise.
type EligibleFunc func(ctx context.Context) ([]Node, error)

// Selection is the relay URLs one credential set advertises.
type Selection struct {
	URLs []string
	// Region is the region served, or "" when the nodes span regions.
	Region string
}

// Selector picks the relay URLs for a credential request. Safe for
// concurrent use.
type Selector struct {
	eligible EligibleFunc
	embedded *Node
	now      func() time.Time

	mu       sync.Mutex
	cached   []Node
	cachedAt time.Time
}

// NewSelector returns a Selector over eligible. embedded, when non-nil, is the
// relay running inside this API server: it has no region, it is always
// eligible while the process runs, and it is served only in the cross-region
// fallback.
func NewSelector(eligible EligibleFunc, embedded *Node) *Selector {
	return &Selector{eligible: eligible, embedded: embedded, now: time.Now}
}

// Select returns the URLs of one node, chosen by weighted rendezvous hashing
// on key, so every caller with the same key gets the same node while the
// eligible set and weights stay the same. Candidates are the eligible nodes in
// region (matched case-insensitively) with weight above 0. With none, or no
// region, they are every such node plus the embedded relay at weight 100. The
// node's URLs keep their registered order. When the eligible nodes cannot be
// read, the embedded relay is served alone if there is one.
func (s *Selector) Select(ctx context.Context, region, key string) (Selection, error) {
	nodes, err := s.nodes(ctx)
	if err != nil && s.embedded == nil {
		return Selection{}, err
	}
	region = strings.ToLower(strings.TrimSpace(region))
	var candidates []Node
	for _, n := range nodes {
		if n.Weight > 0 && region != "" && n.Region == region {
			candidates = append(candidates, n)
		}
	}
	if len(candidates) == 0 {
		for _, n := range nodes {
			if n.Weight > 0 {
				candidates = append(candidates, n)
			}
		}
		if s.embedded != nil {
			e := *s.embedded
			e.ID, e.Weight = 0, MaxWeight
			candidates = append(candidates, e)
		}
	}
	if len(candidates) == 0 {
		return Selection{}, ErrNoEligibleNodes
	}
	best, bestScore := candidates[0], score(candidates[0], key)
	for _, n := range candidates[1:] {
		if sc := score(n, key); sc > bestScore {
			best, bestScore = n, sc
		}
	}
	return Selection{URLs: slices.Clone(best.TURNURLs), Region: best.Region}, nil
}

// score is the weighted rendezvous score of n for key: the highest wins, and
// a node wins a share of keys in proportion to its weight.
func score(n Node, key string) float64 {
	h := fnv.New64a()
	h.Write([]byte(key))
	h.Write([]byte{0})
	_ = binary.Write(h, binary.BigEndian, n.ID)
	// FNV-1a barely mixes a final differing byte into the high bits, so nodes
	// with adjacent IDs would score almost alike. fmix64 spreads it.
	x := h.Sum64()
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	u := (float64(x>>11) + 0.5) / (1 << 53)
	return float64(n.Weight) / -math.Log(u)
}

// nodes returns the eligible nodes, reusing a read younger than cacheTTL. The
// returned slice is shared and must not be modified.
func (s *Selector) nodes(ctx context.Context) ([]Node, error) {
	now := s.now()
	s.mu.Lock()
	if !s.cachedAt.IsZero() && now.Sub(s.cachedAt) < cacheTTL {
		nodes := s.cached
		s.mu.Unlock()
		return nodes, nil
	}
	s.mu.Unlock()
	nodes, err := s.eligible(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.cached, s.cachedAt = nodes, now
	s.mu.Unlock()
	return nodes, nil
}
