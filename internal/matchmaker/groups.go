package matchmaker

import (
	"maps"
	"slices"
	"time"

	"github.com/automoto/gg-scale/internal/matchmaker/query"
)

// groupConfig tunes group formation for one bucket pass.
type groupConfig struct {
	entries map[int64][]*Ticket
	// relaxAfter is how long the oldest member of a below-max group must
	// have waited before the group commits at a smaller (still valid)
	// size. Groups at their joint max commit immediately.
	relaxAfter time.Duration
	// regionRelaxAfter is how long the bucket's oldest widen-eligible
	// ticket must have waited before cross-region grouping unlocks for
	// allow_cross_region tickets. 0 disables widening entirely.
	regionRelaxAfter time.Duration
	// queries maps ticket id → parsed criteria. A missing/nil entry
	// matches everything. Membership is mutual: every member's query must
	// accept every other member's properties.
	queries map[int64]query.Expr
	// props memoises each ticket's property view so acceptance checks don't
	// rebuild the same map on every pairing (formGroups is O(n^2) in
	// candidates). Populated once per bucket pass; a missing entry falls
	// back to computing on the fly.
	props map[int64]query.Props
	// onQueryReject fires once per candidate pairing rejected by mutual
	// acceptance (metrics hook). May be nil.
	onQueryReject func()
}

// accepts reports whether a's query accepts b's properties.
func (cfg groupConfig) accepts(a, b *Ticket) bool {
	e := cfg.queries[a.ID]
	if e == nil {
		return true
	}
	return e.Eval(cfg.propsFor(b))
}

// propsFor returns b's memoised property view, computing it if the cache
// wasn't pre-populated (e.g. a direct caller in tests).
func (cfg groupConfig) propsFor(b *Ticket) query.Props {
	if p, ok := cfg.props[b.ID]; ok {
		return p
	}
	return ticketProps(b)
}

// mutualAccept applies bidirectional query acceptance to one pair.
func (cfg groupConfig) mutualAccept(a, b *Ticket) bool {
	if cfg.accepts(a, b) && cfg.accepts(b, a) {
		return true
	}
	if cfg.onQueryReject != nil {
		cfg.onQueryReject()
	}
	return false
}

// ticketProps is the property view queries evaluate against: the ticket's
// string/numeric properties plus the implicit read-only region and
// game_mode keys.
func ticketProps(t *Ticket) query.Props {
	strs := make(map[string]string, len(t.StringProperties)+2)
	for k, v := range t.StringProperties {
		strs[k] = v
	}
	strs["region"] = t.Region
	strs["game_mode"] = t.GameMode
	return query.Props{Strings: strs, Numbers: t.NumericProperties}
}

// formGroups partitions claimed tickets into committable rosters.
//
// Greedy, oldest-first: each unused ticket seeds a group and pulls in
// compatible candidates (same-region first) until the group's joint max is
// reached. A group commits when it is full, or — once the seed has waited
// past relaxAfter — at the largest size every member's
// min/max/count_multiple accepts. Tickets that end up in no group stay
// claimed and are returned to the queue by the caller.
//
// Region rules (non-fleet buckets mix regions): members must share a region
// or have none, until the bucket widens — after the oldest
// allow_cross_region ticket has waited past regionRelaxAfter, widen-eligible
// tickets group across regions. Same-region candidates are still preferred
// after widening.
func formGroups(tickets []*Ticket, now time.Time, cfg groupConfig) [][]*Ticket {
	if cfg.props == nil {
		cfg.props = make(map[int64]query.Props, len(tickets))
		for _, t := range tickets {
			cfg.props[t.ID] = ticketProps(t)
		}
	}
	pool := slices.Clone(tickets)
	slices.SortFunc(pool, func(a, b *Ticket) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return int(a.ID - b.ID)
	})

	cfg.entries = make(map[int64][]*Ticket)
	for _, t := range pool {
		if t.EntryID != 0 {
			cfg.entries[t.EntryID] = append(cfg.entries[t.EntryID], t)
		}
	}
	widened := bucketWidened(pool, now, cfg.regionRelaxAfter)
	used := make(map[int64]bool, len(pool))
	var groups [][]*Ticket

	for _, seed := range pool {
		if used[seed.ID] {
			continue
		}
		group, size := seedGroup(seed, pool, used, widened, cfg)
		if size == 0 {
			continue
		}
		full := size == jointMax(group[:size])
		relaxed := now.Sub(seed.CreatedAt) >= cfg.relaxAfter
		if !full && !relaxed {
			continue
		}
		group = group[:size]
		for _, t := range group {
			used[t.ID] = true
		}
		groups = append(groups, group)
	}
	return groups
}

// bucketWidened reports whether cross-region grouping has unlocked: the
// oldest widen-eligible (allow_cross_region, region-pinned) ticket has
// waited past the window.
func bucketWidened(pool []*Ticket, now time.Time, window time.Duration) bool {
	if window <= 0 {
		return false
	}
	for _, t := range pool {
		if t.AllowCrossRegion && t.Region != "" && now.Sub(t.CreatedAt) >= window {
			return true
		}
	}
	return false
}

// maxGroupRetries limits how many entries seedGroup leaves out, one at a time.
const maxGroupRetries = 8

// seedGroup returns the group of seed and its largest valid size, 0 when there
// is none. Oldest-first filling can pick an entry that leaves no room for the
// one that would complete the group, for example a single player in front of
// two pairs. It then tries again without each picked entry.
func seedGroup(seed *Ticket, pool []*Ticket, used map[int64]bool, widened bool, cfg groupConfig) ([]*Ticket, int) {
	group, noRoom := fillGroup(seed, pool, used, widened, cfg)
	size := largestValidSize(group)
	if size > 0 || !noRoom {
		return group, size
	}
	tries := 0
	for i := len(cfg.entryMembers(seed)); i < len(group) && tries < maxGroupRetries; tries++ {
		entry := cfg.entryMembers(group[i])
		without := maps.Clone(used)
		for _, t := range entry {
			without[t.ID] = true
		}
		other, _ := fillGroup(seed, pool, without, widened, cfg)
		if size := largestValidSize(other); size > 0 {
			return other, size
		}
		i += len(entry)
	}
	return nil, 0
}

// fillGroup pulls candidates into seed's group, same-region first, without
// exceeding any member's max_count. noRoom reports that a candidate was left
// out because of the size.
func fillGroup(seed *Ticket, pool []*Ticket, used map[int64]bool, widened bool, cfg groupConfig) (group []*Ticket, noRoom bool) {
	group = cfg.entryMembers(seed)
	if !entryCompatible(nil, group, widened, cfg) {
		return nil, false
	}
	sameRegionFirst := func(preferSame bool) {
		for _, c := range pool {
			if used[c.ID] || c.ID == seed.ID || slices.Contains(group, c) {
				continue
			}
			if preferSame != (c.Region == seed.Region) {
				continue
			}
			entry := cfg.entryMembers(c)
			if len(group)+len(entry) > min(jointMax(group), jointMax(entry)) {
				noRoom = true
				continue
			}
			if !canBecomeValid(slices.Concat(group, entry)) {
				continue
			}
			if !entryCompatible(group, entry, widened, cfg) {
				continue
			}
			group = append(group, entry...)
			if len(group) == jointMax(group) {
				return
			}
		}
	}
	sameRegionFirst(true)
	if len(group) < jointMax(group) {
		sameRegionFirst(false)
	}
	return group, noRoom
}

// playerInGroup reports whether playerID already holds a ticket in group.
func playerInGroup(group []*Ticket, playerID int64) bool {
	for _, m := range group {
		if m.PlayerID == playerID {
			return true
		}
	}
	return false
}

// compatibleWithAll reports whether candidate c may join every member of
// group under the region and mutual-query rules.
func compatibleWithAll(group []*Ticket, c *Ticket, widened bool, cfg groupConfig) bool {
	for _, m := range group {
		if !regionsCompatible(m, c, widened) {
			return false
		}
		if !cfg.mutualAccept(m, c) {
			return false
		}
	}
	return true
}

// regionsCompatible applies the soft-region rule to one pair.
func regionsCompatible(a, b *Ticket, widened bool) bool {
	if a.Region == b.Region || a.Region == "" || b.Region == "" {
		return true
	}
	return widened && a.AllowCrossRegion && b.AllowCrossRegion
}

// jointMax is the largest size every member's max_count accepts.
func jointMax(group []*Ticket) int {
	m := group[0].MaxCount
	for _, t := range group[1:] {
		m = min(m, t.MaxCount)
	}
	return m
}

// largestValidSize trims the group (built oldest-first) to the largest
// prefix size that satisfies every kept member's min/max/count_multiple.
// Returns 0 when no prefix works.
func largestValidSize(group []*Ticket) int {
	for size := len(group); size >= 1; size-- {
		if wholeEntryPrefix(group, size) && validSize(group[:size], size) {
			return size
		}
	}
	return 0
}

// canBecomeValid reports whether the group can reach a size that every member
// accepts, now or with more members.
func canBecomeValid(group []*Ticket) bool {
	smallest := len(group)
	for _, t := range group {
		smallest = max(smallest, t.MinCount)
	}
	for size := smallest; size <= jointMax(group); size++ {
		if validSize(group, size) {
			return true
		}
	}
	return false
}

func validSize(members []*Ticket, size int) bool {
	for _, t := range members {
		if size < t.MinCount || size > t.MaxCount || size%t.CountMultiple != 0 {
			return false
		}
	}
	return true
}

// Zero entry IDs denote legacy test fixtures; production tickets always have an entry.
func (cfg groupConfig) entryMembers(seed *Ticket) []*Ticket {
	if seed.EntryID == 0 {
		return []*Ticket{seed}
	}
	return cfg.entries[seed.EntryID]
}

func entryCompatible(group, entry []*Ticket, widened bool, cfg groupConfig) bool {
	if len(entry) == 0 || len(group)+len(entry) > jointMax(entry) {
		return false
	}
	combined := slices.Clone(group)
	for _, t := range entry {
		if playerInGroup(combined, t.PlayerID) || !compatibleWithAll(combined, t, widened, cfg) {
			return false
		}
		combined = append(combined, t)
	}
	return true
}

func wholeEntryPrefix(group []*Ticket, size int) bool {
	for _, kept := range group[:size] {
		if kept.EntryID == 0 {
			continue
		}
		for _, dropped := range group[size:] {
			if kept.EntryID == dropped.EntryID {
				return false
			}
		}
	}
	return true
}
