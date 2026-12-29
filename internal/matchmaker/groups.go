package matchmaker

import (
	"maps"
	"math"
	"slices"
	"time"

	"github.com/automoto/gg-scale/internal/matchmaker/query"
)

// groupConfig tunes group formation for one bucket pass.
type groupConfig struct {
	entries map[int64][]*Ticket
	// work is what the tickets may still use, see maxGroupWork. nil is a full
	// limit. The claims of one event share it.
	work *groupWork
	// seedLeft is the part of work that the seed may still use.
	seedLeft *int
	// stopped is not nil when the pass must end early. May be nil.
	stopped func() error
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
	*cfg.seedLeft -= 1 + len(a.Query)/16 // A long query has many terms.
	return e.Eval(cfg.propsFor(b))
}

// mustStop reports whether the search for the seed must end.
func (cfg groupConfig) mustStop() bool {
	return *cfg.seedLeft <= 0 || (cfg.stopped != nil && cfg.stopped() != nil)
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

	if cfg.work == nil {
		cfg.work = newGroupWork()
	}
	cfg.entries = make(map[int64][]*Ticket)
	for _, t := range pool {
		if t.EntryID != 0 {
			cfg.entries[t.EntryID] = append(cfg.entries[t.EntryID], t)
		}
	}
	widened := bucketWidened(pool, now, cfg.regionRelaxAfter)
	used := make(map[int64]bool, len(pool))
	var groups [][]*Ticket
	leastMax := math.MaxInt
	for _, t := range pool {
		leastMax = min(leastMax, t.MaxCount)
	}

	for _, seed := range pool {
		// Too few tickets are left for this seed: do not search.
		if used[seed.ID] || len(pool)-len(used) < seed.MinCount {
			continue
		}
		relaxed := now.Sub(seed.CreatedAt) >= cfg.relaxAfter
		if !relaxed && len(pool)-len(used) < leastMax {
			continue // It must wait for a full game, and none is possible.
		}
		left := cfg.work.of(seed)
		part := max(*left/4, minSeedWork)
		cfg.seedLeft = new(int)
		*cfg.seedLeft = part
		if cfg.mustStop() {
			break
		}
		group, size := seedGroup(seed, pool, used, widened, cfg)
		*left -= part - *cfg.seedLeft
		if size == 0 {
			continue
		}
		full := size == jointMax(group[:size])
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

// maxGroupWork limits the checks of one event to about a second. Only hundreds
// of tickets that want games of hundreds of players, or that have long queries,
// come near it.
const maxGroupWork = 20000000

// minSeedWork is what each seed may use, also after the limit. It is enough for
// a game of up to a hundred players without long queries.
const minSeedWork = 20000

// groupWork is the work that is left. The seeds for a small game have a limit of
// their own, so that large games cannot stop them. Each seed gets a quarter of
// what is left, and at least minSeedWork: old tickets that cost much and fit no
// group must not stop the tickets behind them. searched is the time of the
// searches of the event.
type groupWork struct {
	large, small int
	searched     time.Duration
}

func newGroupWork() *groupWork { return &groupWork{large: maxGroupWork, small: maxGroupWork} }

func (w *groupWork) of(seed *Ticket) *int {
	if seed.MaxCount <= maxGroupRetries {
		return &w.small
	}
	return &w.large
}

// seedGroup returns the group of seed and its largest valid size, 0 when there
// is none. Oldest-first filling can pick an entry that stops the group: one
// that needs more players than there are, or one that keeps out the entry that
// would complete the group, for example a single player in front of two pairs.
// It then tries again without the entries that need more than seed, and
// without each picked entry.
func seedGroup(seed *Ticket, pool []*Ticket, used map[int64]bool, widened bool, cfg groupConfig) ([]*Ticket, int) {
	group, leftOut := fillGroup(seed, pool, used, widened, cfg)
	if size := largestValidSize(group); size > 0 {
		return group, size
	}
	for _, needsMore := range []func(*Ticket) bool{
		func(t *Ticket) bool { return t.MinCount > seed.MinCount },
		func(t *Ticket) bool { return t.CountMultiple > seed.CountMultiple },
		func(t *Ticket) bool { return t.MinCount > seed.MinCount || t.CountMultiple > seed.CountMultiple },
	} {
		if cfg.mustStop() || !slices.ContainsFunc(group, needsMore) {
			continue
		}
		other, _ := fillGroup(seed, pool, usedAnd(used, pool, needsMore), widened, cfg)
		if size := largestValidSize(other); size > 0 {
			return other, size
		}
	}
	if !leftOut {
		return nil, 0
	}
	tries := 0
	for i := len(cfg.entryMembers(seed)); i < len(group) && tries < maxGroupRetries && !cfg.mustStop(); tries++ {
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

// usedAnd returns used with the tickets of pool that match.
func usedAnd(used map[int64]bool, pool []*Ticket, match func(*Ticket) bool) map[int64]bool {
	out := maps.Clone(used)
	for _, t := range pool {
		if match(t) {
			out[t.ID] = true
		}
	}
	return out
}

// fillGroup pulls candidates into seed's group, same-region first, without
// exceeding any member's max_count. leftOut reports that a candidate did not
// fit to the group. The group stays as it is when the work limit is reached.
func fillGroup(seed *Ticket, pool []*Ticket, used map[int64]bool, widened bool, cfg groupConfig) (group []*Ticket, leftOut bool) {
	*cfg.seedLeft -= len(pool)
	defer func() { *cfg.seedLeft -= len(group) * len(group) }()
	counts := roster{most: math.MaxInt32, step: 1}
	players := make(map[int64]bool)
	add := func(entry []*Ticket) bool {
		joint := counts.with(entry)
		if !joint.possible(len(group)+len(entry)) || !entryCompatible(group, entry, players, widened, cfg) {
			return false
		}
		group, counts = append(group, entry...), joint
		for _, t := range entry {
			players[t.PlayerID] = true
		}
		return true
	}
	if !add(cfg.entryMembers(seed)) {
		return nil, false
	}
	for _, sameRegion := range []bool{true, false} {
		for _, c := range pool {
			if len(group) == counts.most || cfg.mustStop() {
				return group, leftOut
			}
			if used[c.ID] || players[c.PlayerID] || sameRegion != (c.Region == seed.Region) {
				continue
			}
			if !add(cfg.entryMembers(c)) {
				leftOut = true
			}
		}
	}
	return group, leftOut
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

// playerInGroup reports whether playerID already holds a ticket in group.
func playerInGroup(group []*Ticket, playerID int64) bool {
	for _, m := range group {
		if m.PlayerID == playerID {
			return true
		}
	}
	return false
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
		if validSize(group[:size], size) && wholeEntryPrefix(group, size) {
			return size
		}
	}
	return 0
}

// roster is the joint count rule of some tickets.
type roster struct{ least, most, step int }

// with adds the rules of the members.
func (r roster) with(members []*Ticket) roster {
	for _, t := range members {
		r.least, r.most = max(r.least, t.MinCount), min(r.most, t.MaxCount)
		// The least common multiple. The limit is above each valid size and
		// keeps the next product in an int64.
		r.step = min(r.step/gcd(r.step, t.CountMultiple)*t.CountMultiple, math.MaxInt32+1)
	}
	return r
}

// possible reports whether size players can become a roster that every rule
// accepts, now or with more members.
func (r roster) possible(size int) bool {
	size = max(size, r.least)
	return (size+r.step-1)/r.step*r.step <= r.most
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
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

// entryCompatible reports whether entry may join group, which has players.
func entryCompatible(group, entry []*Ticket, players map[int64]bool, widened bool, cfg groupConfig) bool {
	for i, t := range entry {
		if players[t.PlayerID] || playerInGroup(entry[:i], t.PlayerID) ||
			!compatibleWithAll(group, t, widened, cfg) || !compatibleWithAll(entry[:i], t, widened, cfg) {
			return false
		}
	}
	return len(entry) > 0
}

// wholeEntryPrefix reports whether the first size tickets split no entry. The
// tickets of an entry are next to each other.
func wholeEntryPrefix(group []*Ticket, size int) bool {
	return size == len(group) || group[size].EntryID == 0 || group[size].EntryID != group[size-1].EntryID
}
