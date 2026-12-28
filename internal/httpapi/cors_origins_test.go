package httpapi

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/projectadmin"
)

func fixedOrigins(origins ...string) func(context.Context) ([]string, error) {
	return func(context.Context) ([]string, error) { return origins, nil }
}

func TestOriginSet_should_accept_origin_in_a_project_list(t *testing.T) {
	s := newOriginSet([]string{"https://app.ggscale.com"}, fixedOrigins("https://html-classic.itch.zone"), projectadmin.DefaultOriginCacheTTL)

	assert.True(t, s.allowed(context.Background(), "https://html-classic.itch.zone"))
}

func TestOriginSet_should_refuse_unknown_origin(t *testing.T) {
	s := newOriginSet([]string{"https://app.ggscale.com"}, fixedOrigins("https://html-classic.itch.zone"), projectadmin.DefaultOriginCacheTTL)

	assert.False(t, s.allowed(context.Background(), "https://evil.example"))
}

func TestOriginSet_should_accept_env_origin(t *testing.T) {
	s := newOriginSet([]string{"https://app.ggscale.com"}, fixedOrigins(), projectadmin.DefaultOriginCacheTTL)

	assert.True(t, s.allowed(context.Background(), "https://app.ggscale.com"))
}

func TestOriginSet_should_accept_all_with_env_wildcard(t *testing.T) {
	s := newOriginSet([]string{"*"}, fixedOrigins(), projectadmin.DefaultOriginCacheTTL)

	assert.True(t, s.allowed(context.Background(), "https://anything.example"))
}

func TestOriginSet_should_reload_after_ttl(t *testing.T) {
	list := []string{}
	s := newOriginSet(nil, func(context.Context) ([]string, error) { return list, nil }, 5*time.Second)
	now := time.Unix(0, 0)
	s.now = func() time.Time { return now }
	s.allowed(context.Background(), "https://new.example")

	list = []string{"https://new.example"}
	now = now.Add(6 * time.Second)

	assert.True(t, s.allowed(context.Background(), "https://new.example"))
}

func TestOriginSet_should_reload_at_once_after_drop(t *testing.T) {
	list := []string{}
	s := newOriginSet(nil, func(context.Context) ([]string, error) { return list, nil }, time.Hour)
	s.allowed(context.Background(), "https://new.example")
	list = []string{"https://new.example"}

	s.drop()

	assert.True(t, s.allowed(context.Background(), "https://new.example"))
}

func TestOriginSet_drop_should_do_nothing_on_a_nil_set(t *testing.T) {
	var s *originSet

	assert.NotPanics(t, s.drop)
}

func TestOriginSet_should_keep_last_list_when_reload_fails(t *testing.T) {
	fail := false
	s := newOriginSet(nil, func(context.Context) ([]string, error) {
		if fail {
			return nil, errors.New("db down")
		}
		return []string{"https://kept.example"}, nil
	}, projectadmin.DefaultOriginCacheTTL)
	now := time.Unix(0, 0)
	s.now = func() time.Time { return now }
	s.allowed(context.Background(), "https://kept.example")

	fail = true
	now = now.Add(projectadmin.DefaultOriginCacheTTL + time.Second)

	assert.True(t, s.allowed(context.Background(), "https://kept.example"))
}

func TestOriginSet_should_not_query_again_at_once_after_a_failure(t *testing.T) {
	calls := 0
	s := newOriginSet(nil, func(context.Context) ([]string, error) {
		calls++
		return nil, errors.New("db down")
	}, projectadmin.DefaultOriginCacheTTL)

	s.allowed(context.Background(), "https://a.example")
	s.allowed(context.Background(), "https://a.example")

	assert.Equal(t, 1, calls)
}

func TestDeps_should_use_the_default_leaderboard_cache_time_when_unset(t *testing.T) {
	assert.Equal(t, defaultLeaderboardTopTTL, Deps{}.leaderboardTopTTL())
}

func TestDeps_should_use_the_configured_leaderboard_cache_time(t *testing.T) {
	d := Deps{LeaderboardTopCacheTTL: 3 * time.Second}

	assert.Equal(t, 3*time.Second, d.leaderboardTopTTL())
}

const gameOrigin = "https://game.example"

// loadLikePostgres fails when the context of the request has ended, as a
// query does.
func loadLikePostgres(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return []string{gameOrigin}, nil
}

func TestOriginSet_should_accept_a_project_origin_after_a_client_left_during_the_load(t *testing.T) {
	cases := map[string]bool{"the first client left": true, "control: the first client stayed": false}
	for name, left := range cases {
		t.Run(name, func(t *testing.T) {
			s := newOriginSet(nil, loadLikePostgres, time.Minute)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if left {
				cancel()
			}
			s.allowed(ctx, gameOrigin)

			assert.True(t, s.allowed(context.Background(), gameOrigin))
		})
	}
}

func TestOriginSet_should_answer_from_the_last_list_while_a_reload_is_open(t *testing.T) {
	cases := map[string]bool{"a reload is open": true, "control: no reload is open": false}
	for name, slow := range cases {
		t.Run(name, func(t *testing.T) {
			var loads atomic.Int32
			release := make(chan struct{})
			defer close(release)
			s := newOriginSet(nil, func(context.Context) ([]string, error) {
				if loads.Add(1) > 1 {
					<-release
				}
				return []string{gameOrigin}, nil
			}, time.Minute)
			start := time.Now()
			var offset atomic.Int64
			s.now = func() time.Time { return start.Add(time.Duration(offset.Load())) }
			s.allowed(context.Background(), gameOrigin)
			if slow {
				offset.Store(int64(2 * time.Minute))
				go s.allowed(context.Background(), gameOrigin)
				assert.Eventually(t, func() bool { return loads.Load() == 2 }, time.Second, time.Millisecond)
			}
			done := make(chan bool, 1)
			go func() { done <- s.allowed(context.Background(), gameOrigin) }()

			select {
			case ok := <-done:
				assert.True(t, ok)
			case <-time.After(500 * time.Millisecond):
				assert.Fail(t, "the request waits for the query of another request")
			}
		})
	}
}

// A write that commits while an older read is open: the next check must not
// use the list of that read as fresh.
func TestOriginSet_should_load_again_when_a_drop_came_during_a_load(t *testing.T) {
	var loads atomic.Int32
	open, release := make(chan struct{}), make(chan struct{})
	s := newOriginSet(nil, func(context.Context) ([]string, error) {
		if loads.Add(1) == 1 {
			close(open)
			<-release
			return nil, nil
		}
		return []string{gameOrigin}, nil
	}, time.Hour)
	first := make(chan bool, 1)
	go func() { first <- s.allowed(context.Background(), gameOrigin) }()
	<-open
	s.drop()
	close(release)
	<-first

	assert.True(t, s.allowed(context.Background(), gameOrigin))
}

func TestOriginSet_should_try_again_soon_after_a_failed_load(t *testing.T) {
	fail := true
	s := newOriginSet(nil, func(context.Context) ([]string, error) {
		if fail {
			return nil, errors.New("db down")
		}
		return []string{gameOrigin}, nil
	}, time.Hour)
	now := time.Unix(0, 0)
	s.now = func() time.Time { return now }
	s.allowed(context.Background(), gameOrigin)

	fail = false
	now = now.Add(originRetry)

	assert.True(t, s.allowed(context.Background(), gameOrigin))
}

func TestOriginSet_should_stop_a_load_that_does_not_end(t *testing.T) {
	limited := false
	s := newOriginSet(nil, func(ctx context.Context) ([]string, error) {
		_, limited = ctx.Deadline()
		return nil, nil
	}, time.Hour)

	s.allowed(context.Background(), gameOrigin)

	assert.True(t, limited)
}
