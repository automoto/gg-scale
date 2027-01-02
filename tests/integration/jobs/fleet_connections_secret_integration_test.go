//go:build integration

package jobs_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
	"github.com/automoto/gg-scale/internal/jobs"
)

// lockedBuffer is a log sink that the lanes can write at the same time.
type lockedBuffer struct {
	mu  chan struct{}
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu <- struct{}{}
	defer func() { <-b.mu }()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu <- struct{}{}
	defer func() { <-b.mu }()
	return b.buf.String()
}

// A plugin error text can hold what a tenant cluster answered. It must not
// reach the job log or the error that the job returns to River.
func TestSweepConnections_should_not_log_or_return_a_plugin_error_text(t *testing.T) {
	const marker = "tok-PLUGINTEXTMARKER-5e1a"
	w := newConnWorld(t)
	c := w.connection(t, "own")
	w.row(t, c, "ready", "ref-a", false)
	w.row(t, c, "failed", "ref-b", false)
	w.revoke(t)
	w.cluster.stopErr = errors.New("cluster said: " + marker)
	w.cluster.listErr = fmt.Errorf("list: %s", marker)
	logs := &lockedBuffer{mu: make(chan struct{}, 1)}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	err := w.sweep(t, jobs.FleetConnectionOptions{Budget: 6 * time.Second, CallTimeout: time.Second, Workers: 2})

	assert.Equal(t, []bool{true, false, false, true},
		[]bool{err != nil, strings.Contains(fmt.Sprint(err), marker), strings.Contains(logs.String(), marker), strings.Contains(fmt.Sprint(err), fleet.ErrConnectionPlugin.Error())},
		"%v\n%s", err, logs.String())
}
