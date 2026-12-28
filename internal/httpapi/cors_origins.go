package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"
)

// originSet decides which browser origins may call the API and open the
// realtime WebSocket. An origin is allowed when CORS_ALLOWED_ORIGINS lists it
// or any live project lists it. A preflight carries no API key, so the check
// cannot be per project; the API key is the access control.
type originSet struct {
	env      []string
	wildcard bool
	load     func(context.Context) ([]string, error)
	ttl      time.Duration
	now      func() time.Time

	mu       sync.Mutex
	projects map[string]bool
	// checkAt is when the list must be read again. The zero time means now.
	checkAt time.Time
	// loading is open while a read runs, and closes at its end.
	loading chan struct{}
	// dropped is true from a drop until a read that started after it ends.
	// Callers then wait for the read and do not use the last list.
	dropped bool
	// drops counts the drops, so a read that was open during one is not the
	// newest list.
	drops uint64
}

const (
	// originLoadTimeout ends a read of the origins that gets no answer.
	originLoadTimeout = 5 * time.Second
	// originRetry is the pause after a failed read.
	originRetry = time.Second
)

func newOriginSet(env []string, load func(context.Context) ([]string, error), ttl time.Duration) *originSet {
	return &originSet{
		env:      env,
		wildcard: slices.Contains(env, "*"),
		load:     load,
		ttl:      ttl,
		now:      time.Now,
	}
}

// allowOrigin has the signature of cors.Options.AllowOriginFunc and
// realtime.Options.AllowOrigin. A nil set allows nothing extra.
func (s *originSet) allowOrigin(r *http.Request, origin string) bool {
	return s != nil && s.allowed(r.Context(), origin)
}

func (s *originSet) allowed(ctx context.Context, origin string) bool {
	if s.wildcard || slices.Contains(s.env, origin) {
		return true
	}
	return s.projectOrigins(ctx)[origin]
}

// projectOrigins returns the cached project origins and reads them again when
// they are older than the cache TTL. One read runs at a time. The caller that
// starts it waits for it; the others get the last list. The read does not end
// with the request of a caller, and a failed read keeps the last list.
func (s *originSet) projectOrigins(ctx context.Context) map[string]bool {
	for {
		s.mu.Lock()
		if s.now().Before(s.checkAt) {
			defer s.mu.Unlock()
			return s.projects
		}
		wait := s.dropped || s.projects == nil
		if s.loading == nil {
			wait = true
			s.loading = make(chan struct{})
			go s.reload(context.WithoutCancel(ctx), s.drops)
		}
		loading, last := s.loading, s.projects
		s.mu.Unlock()
		if !wait {
			return last
		}
		select {
		case <-loading:
		case <-ctx.Done():
			return last
		}
		if list, ok := s.lastList(); ok {
			return list
		}
	}
}

// lastList returns the list, or false when a drop came during the read.
func (s *originSet) lastList() (map[string]bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.projects, !s.dropped
}

func (s *originSet) reload(ctx context.Context, drops uint64) {
	ctx, cancel := context.WithTimeout(ctx, originLoadTimeout)
	defer cancel()
	list, err := s.load(ctx)

	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.loading)
	s.loading = nil
	if err != nil {
		slog.WarnContext(ctx, "cors: load project origins", "err", err)
	} else {
		s.projects = make(map[string]bool, len(list))
		for _, o := range list {
			s.projects[o] = true
		}
	}
	if drops != s.drops {
		return // the list can be older than the change
	}
	s.dropped = false
	s.checkAt = s.now().Add(s.ttl)
	if err != nil {
		s.checkAt = s.now().Add(min(originRetry, s.ttl))
	}
}

// drop makes the next origin check read the project origins again and wait
// for them. A write path calls it after it commits an origin list, so the
// change takes effect at once on this host.
func (s *originSet) drop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drops++
	s.dropped = true
	s.checkAt = time.Time{}
}
