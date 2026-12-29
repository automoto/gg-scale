// Package gamesession owns game-session creation so both the player-facing
// HTTP handler and the matchmaker worker can mint sessions through one code
// path (join-code generation, per-project open-session cap, peer seeding).
package gamesession

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
	"github.com/automoto/gg-scale/internal/quota"
	"github.com/automoto/gg-scale/internal/webutil"
)

const (
	// DefaultTTL is a session's lifetime window. Member heartbeats slide it
	// forward (see HeartbeatExtendThreshold), so an active session lives as
	// long as its match while an idle or abandoned one frees its cap slot
	// within the hour. Hosts should still DELETE the session when the match
	// ends — that frees the slot immediately.
	DefaultTTL = time.Hour
	// HeartbeatExtendThreshold gates the sliding extension: a heartbeat
	// pushes expires_at out to now+DefaultTTL only when less than this
	// remains, so steady heartbeats don't rewrite the row on every call.
	HeartbeatExtendThreshold = 30 * time.Minute
	// MatchPendingTTL is the initial lifetime of a matchmade session. It
	// covers the window between match formation and the first join; the
	// first join extends the session to DefaultTTL. Keeps sessions nobody
	// ever joins from holding an open-session cap slot for hours.
	MatchPendingTTL     = 10 * time.Minute
	joinCodeAlphabet    = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // no I O 0 1 (ambiguous)
	joinCodeLen         = 6
	joinCodeMaxAttempts = 5
	// SessionsHardCap is the absolute per-project live-session ceiling for
	// every tenant, enforced or not — it protects the server, not the
	// business model. Enforced tenants additionally sit under the (lower)
	// per-class quota.Limits.OpenSessionsPerProject.
	SessionsHardCap = 10_000
	// MaxPlayersLimit caps a single session's roster size.
	MaxPlayersLimit = 64
	// DefaultMaxPropsBytes is the props size limit of a Service that gets no
	// setting. GAME_SESSION_MAX_PROPS_BYTES has the same default.
	DefaultMaxPropsBytes = 16384
	// DefaultMaxQoSBytes is the qos size limit of a Service that gets no
	// setting. GAME_SESSION_MAX_QOS_BYTES has the same default.
	DefaultMaxQoSBytes = 4096
	// DefaultMaxOpenPerHost is the limit of open sessions that one player can
	// create, for a Service that gets no setting.
	// GAME_SESSION_MAX_OPEN_PER_HOST has the same default.
	DefaultMaxOpenPerHost = 10
)

// ErrProjectCapped is returned by Create when the project is at its
// open-session limit — the hard cap, or the class quota for enforced
// tenants. The quota case additionally wraps *quota.ErrQuotaExceeded so
// callers can label the rejection metric.
var ErrProjectCapped = errors.New("game session: project cap reached")

// ErrHostCapped is returned by Create when the host already has the largest
// number of open sessions that one player can create.
var ErrHostCapped = errors.New("game session: host cap reached")

// TooLargeError reports a props or qos value that is over its size limit.
type TooLargeError struct {
	Field string
	Limit int
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("%s must not exceed %d bytes", e.Field, e.Limit)
}

// checkSize refuses a value that is over limit bytes. A limit of 0 or less
// means no limit.
func checkSize(field string, value []byte, limit int) error {
	if limit > 0 && len(value) > limit {
		return &TooLargeError{Field: field, Limit: limit}
	}
	return nil
}

// Addr is a peer's announced public endpoint.
type Addr struct {
	IP   string
	Port int32
}

// Member is a player seeded onto the session roster at creation. Addr is
// optional: matchmade members have no endpoint until they join/heartbeat.
type Member struct {
	PlayerID int64
	Addr     *Addr
}

// CreateParams describes a session to create. HostPlayerID must be present
// in Members.
type CreateParams struct {
	ProjectID    int64
	HostPlayerID int64
	TitleID      string
	Props        json.RawMessage
	MaxPlayers   int
	Private      bool
	Members      []Member
	TTL          time.Duration
	// Matchmade is true for a session of the matchmaker. It does not count
	// toward the limit of its host.
	Matchmade bool
}

// Created is the persisted session view.
type Created struct {
	SessionID string
	JoinCode  string
	State     string
	ExpiresAt time.Time
	Peers     []sqlcgen.ListGameSessionPeersRow
}

// Service creates game sessions inside the caller's tenant scope.
type Service struct {
	pool          *db.Pool
	maxPropsBytes int
	maxQoSBytes   int
	maxPerHost    int
}

// NewService returns a Service bound to the app pool, with the default limits.
func NewService(pool *db.Pool) *Service {
	return &Service{
		pool:          pool,
		maxPropsBytes: DefaultMaxPropsBytes,
		maxQoSBytes:   DefaultMaxQoSBytes,
		maxPerHost:    DefaultMaxOpenPerHost,
	}
}

// WithMaxPropsBytes sets the largest props that a session can store. 0 means
// no limit. Returns the service for chaining.
func (s *Service) WithMaxPropsBytes(n int) *Service {
	s.maxPropsBytes = n
	return s
}

// WithMaxQoSBytes sets the largest qos that a peer can store. 0 means no
// limit. Returns the service for chaining.
func (s *Service) WithMaxQoSBytes(n int) *Service {
	s.maxQoSBytes = n
	return s
}

// WithMaxOpenPerHost sets the largest number of open sessions that one player
// can create. 0 means no limit. Returns the service for chaining.
func (s *Service) WithMaxOpenPerHost(n int) *Service {
	s.maxPerHost = n
	return s
}

// CheckQoS refuses a qos value that is over the size limit. Call it before
// each write of a peer's qos.
func (s *Service) CheckQoS(qos []byte) error {
	return checkSize("qos", qos, s.maxQoSBytes)
}

// Create mints a session with a unique join code, enforcing the per-project
// open-session cap, and seeds the given members onto the roster. The caller
// must supply a tenant-scoped ctx.
func (s *Service) Create(ctx context.Context, p CreateParams) (*Created, error) {
	if p.MaxPlayers <= 0 {
		p.MaxPlayers = 2
	}
	if p.MaxPlayers > MaxPlayersLimit {
		return nil, fmt.Errorf("game session: max_players %d exceeds limit %d", p.MaxPlayers, MaxPlayersLimit)
	}
	if err := checkSize("props", p.Props, s.maxPropsBytes); err != nil {
		return nil, err
	}
	if p.TTL <= 0 {
		p.TTL = DefaultTTL
	}
	props := p.Props
	if len(props) == 0 {
		props = json.RawMessage("{}")
	}
	if !p.Matchmade {
		var err error
		if props, err = withoutMatchmade(props); err != nil {
			return nil, err
		}
	}

	sessionID, err := webutil.RandomHex("gs_", 16)
	if err != nil {
		return nil, fmt.Errorf("game session: rand id: %w", err)
	}
	expires := pgtype.Timestamptz{Time: time.Now().Add(p.TTL), Valid: true}

	var (
		sess  sqlcgen.CreateGameSessionRow
		peers []sqlcgen.ListGameSessionPeersRow
	)
	// Retry on the (astronomically rare) join-code unique collision.
	for attempt := 0; ; attempt++ {
		joinCode, jerr := newJoinCode()
		if jerr != nil {
			return nil, fmt.Errorf("game session: join code: %w", jerr)
		}
		err = s.pool.Q(ctx, func(tx pgx.Tx) error {
			q := sqlcgen.New(tx)
			// Serialize creation per project so the open-session cap can't
			// be raced past, then count + insert in the same transaction.
			if qerr := q.LockProjectForGameSessionCreate(ctx, p.ProjectID); qerr != nil {
				return qerr
			}
			openCount, qerr := q.CountOpenGameSessionsForProject(ctx, p.ProjectID)
			if qerr != nil {
				return qerr
			}
			if qerr := checkOpenSessionLimit(ctx, q, openCount); qerr != nil {
				return qerr
			}
			if qerr := s.checkHostLimit(ctx, q, p); qerr != nil {
				return qerr
			}
			sess, qerr = q.CreateGameSession(ctx, sqlcgen.CreateGameSessionParams{
				ID:           sessionID,
				JoinCode:     joinCode,
				ProjectID:    p.ProjectID,
				TitleID:      p.TitleID,
				HostPlayerID: p.HostPlayerID,
				Props:        []byte(props),
				MaxPlayers:   int32(p.MaxPlayers), //nolint:gosec // validated ≤ MaxPlayersLimit above
				Private:      p.Private,
				ExpiresAt:    expires,
			})
			if qerr != nil {
				return qerr
			}
			for _, m := range p.Members {
				var ip *string
				var port *int32
				if m.Addr != nil {
					ip, port = &m.Addr.IP, &m.Addr.Port
				}
				if qerr := q.UpsertGameSessionPeer(ctx, sqlcgen.UpsertGameSessionPeerParams{
					SessionID: sessionID,
					PlayerID:  m.PlayerID,
					Ip:        ip,
					Port:      port,
					Qos:       []byte("{}"),
				}); qerr != nil {
					return qerr
				}
			}
			peers, qerr = q.ListGameSessionPeers(ctx, sqlcgen.ListGameSessionPeersParams{SessionID: sessionID, ViewerID: p.HostPlayerID})
			return qerr
		})
		if err != nil && webutil.IsUniqueViolation(err) && attempt < joinCodeMaxAttempts {
			continue
		}
		break
	}
	if err != nil {
		return nil, err
	}
	return &Created{SessionID: sess.ID, JoinCode: sess.JoinCode, State: sess.State, ExpiresAt: expires.Time, Peers: peers}, nil
}

// checkOpenSessionLimit gates session creation on the project's open-session
// count: the absolute hard cap applies to everyone; enforced tenants also sit
// under their class quota. Runs inside the create transaction, after the
// per-project lock, so the check-then-insert cannot be raced past. Both
// rejections satisfy errors.Is(err, ErrProjectCapped); the quota one also
// carries *quota.ErrQuotaExceeded for the rejection metric.
func checkOpenSessionLimit(ctx context.Context, q *sqlcgen.Queries, openCount int64) error {
	if openCount >= SessionsHardCap {
		return ErrProjectCapped
	}
	qc, err := q.GetTenantQuotaContext(ctx)
	if err != nil {
		return fmt.Errorf("game session: tenant quota context: %w", err)
	}
	if !qc.EnforceQuotas {
		return nil
	}
	limits, err := quota.ResolveSnapshot(int(qc.Tier), qc.Overrides)
	if err != nil {
		return fmt.Errorf("game session: %w", err)
	}
	if err := limits.CheckOpenSessions(openCount); err != nil {
		return fmt.Errorf("%w: %w", ErrProjectCapped, err)
	}
	return nil
}

// checkHostLimit refuses one more session of a player who is at the limit. The
// caller holds the create lock of the project.
func (s *Service) checkHostLimit(ctx context.Context, q *sqlcgen.Queries, p CreateParams) error {
	if p.Matchmade || s.maxPerHost <= 0 {
		return nil
	}
	n, err := q.CountOpenGameSessionsCreatedByHost(ctx, sqlcgen.CountOpenGameSessionsCreatedByHostParams{
		ProjectID: p.ProjectID, HostPlayerID: p.HostPlayerID,
	})
	if err != nil {
		return err
	}
	if n < int64(s.maxPerHost) {
		return nil
	}
	// A game that crashed did not end its session, and the player cannot name
	// it any more. The new session takes its place.
	ended, err := q.EndSilentGameSessionOfHost(ctx, sqlcgen.EndSilentGameSessionOfHostParams{
		ProjectID: p.ProjectID, HostPlayerID: p.HostPlayerID,
	})
	if err != nil {
		return err
	}
	if ended == 0 {
		return ErrHostCapped
	}
	return nil
}

// EffectiveState is the state a client should see. A session past its expiry
// must never read as live, even while the row lingers before GC removes it.
func EffectiveState(state string, expiresAt time.Time) string {
	if state != "ended" && !expiresAt.After(time.Now()) {
		return "expired"
	}
	return state
}

// withoutMatchmade removes the flag of the matchmaker from props that a player
// sent. With the flag, the session would not count toward the limit of its
// host.
func withoutMatchmade(props json.RawMessage) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(props, &fields); err != nil {
		// Props that are not an object cannot have the flag.
		return props, nil //nolint:nilerr // the insert refuses invalid JSON
	}
	if _, ok := fields["matchmade"]; !ok {
		return props, nil
	}
	delete(fields, "matchmade")
	out, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("game session: props: %w", err)
	}
	return out, nil
}

// IsMatchmade reports whether the session props carry the matchmade flag the
// matchmaker adapter sets. Unparsable props count as not matchmade.
func IsMatchmade(props []byte) bool {
	var p struct {
		Matchmade bool `json:"matchmade"`
	}
	if err := json.Unmarshal(props, &p); err != nil {
		return false
	}
	return p.Matchmade
}

func newJoinCode() (string, error) {
	return webutil.RandomCode(joinCodeAlphabet, joinCodeLen)
}
