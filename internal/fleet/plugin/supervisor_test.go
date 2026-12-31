package plugin

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

// levelHandler counts the log records of each level.
type levelHandler struct {
	mu     sync.Mutex
	levels map[slog.Level]int
}

func (h *levelHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *levelHandler) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *levelHandler) WithGroup(string) slog.Handler            { return h }
func (h *levelHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.levels[r.Level]++
	return nil
}

func (h *levelHandler) count(level slog.Level) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.levels[level]
}

// stoppingSupervisor returns a supervisor whose plugin cannot start again, so
// a restart attempt shows in TotalRestartCount.
func stoppingSupervisor(t *testing.T, logs *levelHandler) *Supervisor {
	t.Helper()
	return &Supervisor{
		cfg: SupervisorConfig{
			Launch:      LaunchConfig{Dir: t.TempDir(), Name: "example"},
			MaxRestarts: 3,
			Logger:      slog.New(logs),
		},
		done: make(chan struct{}),
	}
}

func TestHandleExit_should_do_nothing_when_the_supervisor_is_closing(t *testing.T) {
	cases := map[string]func(s *Supervisor){
		"should_skip_after_close":    func(s *Supervisor) { s.closed = true },
		"should_skip_after_shutdown": func(s *Supervisor) { s.shutdown() },
	}
	for name, stop := range cases {
		t.Run(name, func(t *testing.T) {
			logs := &levelHandler{levels: map[slog.Level]int{}}
			s := stoppingSupervisor(t, logs)
			stop(s)

			s.handleExit(&Plugin{})

			assert.Equal(t, []int{0, 0}, []int{logs.count(slog.LevelError), s.TotalRestartCount()})
		})
	}
}
