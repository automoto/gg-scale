package httpapi

// Lifecycle sweeping for live WebSockets. The per-connection heartbeat check
// is pure in-memory (an idle socket never touches Postgres); a single
// per-process sweeper sends the queries of
// many tenants to the database in one round trip, so the time of a pass does
// not grow with each tenant. Definitive answers (revoked
// API key, revoked epoch, disabled/missing tenant, deleted player, a sign-out)
// mark the connection stale and the next heartbeat closes it. A connection also
// ends with the access token that opened it: the client refreshes the token and
// connects again. Infrastructure errors do NOT fail open
// indefinitely: they stop advancing the connection's last-verified stamp, and
// after a bounded grace the connection closes as unverifiable.

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/observability"
	"github.com/automoto/gg-scale/internal/playerauth"
	"github.com/automoto/gg-scale/internal/tenant"
)

var (
	errRealtimeSessionRevoked = errors.New("realtime: session revoked")
	errRealtimeUnverifiable   = errors.New("realtime: lifecycle unverifiable past grace")
	// The SDKs connect again after "going away", with a new token, and stop
	// after "policy violation".
	errRealtimeTokenEnded = websocket.CloseError{Code: websocket.StatusGoingAway, Reason: "session token ended: refresh it and connect again"}
	errRealtimeSignedOut  = websocket.CloseError{Code: websocket.StatusPolicyViolation, Reason: "signed out"}
)

// wsGraceIntervals bounds how many sweep intervals a connection may go
// without a successful lifecycle verification before it is closed.
const wsGraceIntervals = 4

// sweepTenantsPerBatch is how many tenants one round trip checks.
const sweepTenantsPerBatch = 100

// wsConnState is one live connection's lifecycle view. The sweeper writes,
// the connection's heartbeat reads; both sides stay lock-free via the
// owning wsLifecycle mutex (sweeper) and value copies (check).
type wsConnState struct {
	// id names this connection in the presence row of the player.
	id         string
	projectID  int64
	tenantID   int64
	apiKeyID   int64
	playerID   int64
	claimEpoch int64
	// loginID is empty for a token from a release that did not set it.
	loginID  string
	tokenEnd time.Time

	mu           sync.Mutex
	staleErr     error
	lastVerified time.Time
	closed       bool
}

func (s *wsConnState) markClosed() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
}

func (s *wsConnState) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *wsConnState) markStale(cause error) {
	s.mu.Lock()
	s.staleErr = cause
	s.mu.Unlock()
}

func (s *wsConnState) markVerified(now time.Time) {
	s.mu.Lock()
	if s.staleErr == nil {
		s.lastVerified = now
	}
	s.mu.Unlock()
}

// check is the per-heartbeat revalidation hook: no I/O, just the sweeper's
// latest verdict plus the end of the token and the bounded-grace clock.
func (s *wsConnState) check(grace time.Duration) error {
	s.mu.Lock()
	staleErr, lastVerified := s.staleErr, s.lastVerified
	s.mu.Unlock()
	if staleErr != nil {
		return staleErr
	}
	if !time.Now().Before(s.tokenEnd) {
		return errRealtimeTokenEnded
	}
	if time.Since(lastVerified) > grace {
		return errRealtimeUnverifiable
	}
	return nil
}

// wsLifecycle tracks live connections and runs the batched sweep. The sweep
// goroutine starts with the first connection and exits when none remain.
type wsLifecycle struct {
	pool     *db.Pool
	interval time.Duration
	metrics  *observability.Metrics
	presence *presenceLiveness

	mu      sync.Mutex
	conns   map[*wsConnState]struct{}
	running bool
}

func newWSLifecycle(d Deps, interval time.Duration) *wsLifecycle {
	return &wsLifecycle{
		pool:     d.Pool,
		interval: interval,
		metrics:  d.Metrics,
		presence: newPresenceLiveness(d, interval),
		conns:    map[*wsConnState]struct{}{},
	}
}

func (l *wsLifecycle) grace() time.Duration {
	return wsGraceIntervals * l.interval
}

// register adds the request's connection to the sweep set. ok is false when
// the request context lacks the identities (the WS handler rejects those
// requests itself).
func (l *wsLifecycle) register(ctx context.Context) (*wsConnState, bool) {
	tenantID, err := db.TenantFromContext(ctx)
	if err != nil {
		return nil, false
	}
	playerID, okPlayer := playerauth.IDFromContext(ctx)
	claims, okClaims := playerauth.ClaimsFromContext(ctx)
	if !okPlayer || !okClaims {
		return nil, false
	}
	key, _ := tenant.APIKeyFromContext(ctx)
	projectID, _ := playerauth.ProjectIDFromContext(ctx)
	st := &wsConnState{
		id:           rand.Text(),
		projectID:    projectID,
		tenantID:     tenantID,
		apiKeyID:     key.ID,
		playerID:     playerID,
		claimEpoch:   claims.SessionEpoch,
		loginID:      claims.LoginID,
		tokenEnd:     claims.ExpiresAt,
		lastVerified: time.Now(), // the handshake just validated everything
	}
	l.mu.Lock()
	l.conns[st] = struct{}{}
	if !l.running {
		l.running = true
		go l.run()
	}
	l.mu.Unlock()
	return st, true
}

func (l *wsLifecycle) unregister(st *wsConnState) {
	l.mu.Lock()
	delete(l.conns, st)
	l.mu.Unlock()
}

// run sweeps until no connections remain, then exits (a later register
// starts a fresh goroutine). Keeps idle processes goroutine-free.
func (l *wsLifecycle) run() {
	ticker := time.NewTicker(l.interval)
	defer ticker.Stop()
	for range ticker.C {
		l.mu.Lock()
		if len(l.conns) == 0 {
			l.running = false
			l.mu.Unlock()
			return
		}
		byTenant := map[int64][]*wsConnState{}
		for st := range l.conns {
			byTenant[st.tenantID] = append(byTenant[st.tenantID], st)
		}
		l.mu.Unlock()

		for tenants := range slices.Chunk(slices.Collect(maps.Keys(byTenant)), sweepTenantsPerBatch) {
			l.sweepTenants(tenants, byTenant)
		}
	}
}

// distinctIDs returns one of each id that id reads from conns.
func distinctIDs[T cmp.Ordered](conns []*wsConnState, id func(*wsConnState) T) []T {
	ids := make([]T, 0, len(conns))
	for _, st := range conns {
		ids = append(ids, id(st))
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

// tenantState is what the database says about the connections of one tenant.
type tenantState struct {
	live   bool
	epochs map[int64]int64
	keys   []int64
	// signedOut has the sign-ins that a logout ended.
	signedOut []string
}

// sweepTenants verifies the connections of some tenants in one transaction
// and one round trip. Row security still limits each query to its own tenant.
// On an infrastructure error nothing is marked verified: the bounded grace in
// check() closes the sockets if the state stays unverifiable.
func (l *wsLifecycle) sweepTenants(tenants []int64, byTenant map[int64][]*wsConnState) {
	ctx, cancel := context.WithTimeout(context.Background(), l.interval)
	defer cancel()

	states := make(map[int64]*tenantState, len(tenants))
	batch := &pgx.Batch{}
	for _, tenantID := range tenants {
		state := &tenantState{epochs: map[int64]int64{}}
		states[tenantID] = state
		queueTenantState(batch, tenantID, byTenant[tenantID], state)
	}
	err := l.pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		return tx.SendBatch(ctx, batch).Close()
	})
	if err != nil {
		// Infrastructure failure: lastVerified stalls and the bounded grace
		// closes the sockets if this persists. One log line and one count for
		// the batch, never per socket, so a schema or permission regression
		// is visible before the closes hit.
		l.metrics.RealtimeSweepFailure()
		slog.Warn("realtime: lifecycle sweep failed; sockets close after bounded grace if this persists",
			"err", err, "tenants", len(tenants), "grace", l.grace())
		return
	}

	now := time.Now()
	live := make(map[int64][]*wsConnState, len(tenants))
	for _, tenantID := range tenants {
		state := states[tenantID]
		for _, st := range byTenant[tenantID] {
			epoch, ok := state.epochs[st.playerID]
			if !state.live || !ok || epoch != st.claimEpoch || !slices.Contains(state.keys, st.apiKeyID) {
				st.markStale(errRealtimeSessionRevoked)
				continue
			}
			if slices.Contains(state.signedOut, st.loginID) {
				st.markStale(errRealtimeSignedOut)
				continue
			}
			st.markVerified(now)
			live[tenantID] = append(live[tenantID], st)
		}
	}
	l.presence.keepOnline(live)
}

// queueTenantState adds the queries of one tenant. A player or a key that is
// missing from the result reads as revoked.
func queueTenantState(batch *pgx.Batch, tenantID int64, conns []*wsConnState, state *tenantState) {
	batch.Queue(`SELECT set_config('app.tenant_id', $1, true)`, strconv.FormatInt(tenantID, 10))
	batch.Queue(`SELECT EXISTS (SELECT 1 FROM tenants WHERE id = $1 AND deleted_at IS NULL AND disabled_at IS NULL)`, tenantID).
		QueryRow(func(row pgx.Row) error { return row.Scan(&state.live) })
	players := distinctIDs(conns, func(st *wsConnState) int64 { return st.playerID })
	batch.Queue(`SELECT id, session_epoch FROM project_players WHERE tenant_id = $1 AND id = ANY($2::bigint[]) AND deleted_at IS NULL`, tenantID, players).
		Query(func(rows pgx.Rows) error {
			var id, epoch int64
			_, err := pgx.ForEachRow(rows, []any{&id, &epoch}, func() error {
				state.epochs[id] = epoch
				return nil
			})
			return err
		})
	keys := distinctIDs(conns, func(st *wsConnState) int64 { return st.apiKeyID })
	batch.Queue(`SELECT id FROM api_keys WHERE tenant_id = $1 AND id = ANY($2::bigint[]) AND revoked_at IS NULL`, tenantID, keys).
		Query(func(rows pgx.Rows) error {
			var err error
			state.keys, err = pgx.CollectRows(rows, pgx.RowTo[int64])
			return err
		})
	logins := distinctIDs(conns, func(st *wsConnState) string { return st.loginID })
	batch.Queue(`SELECT DISTINCT login_id FROM sessions WHERE tenant_id = $1 AND login_id = ANY($2::text[]) AND revoked_reason = 'logout'`, tenantID, logins).
		Query(func(rows pgx.Rows) error {
			var err error
			state.signedOut, err = pgx.CollectRows(rows, pgx.RowTo[string])
			return err
		})
}
