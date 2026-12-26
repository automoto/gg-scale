package matchmaker_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/matchmaker"
	"github.com/automoto/gg-scale/internal/realtime"
)

// stuckNotifier does not return for one player until release closes. It
// reports the other players in sent.
type stuckNotifier struct {
	stuckPlayer int64
	release     chan struct{}
	sent        chan int64
}

func (n stuckNotifier) Send(_ context.Context, _, playerID int64, _ realtime.Message) error {
	if playerID == n.stuckPlayer {
		<-n.release
		return nil
	}
	n.sent <- playerID
	return nil
}

func TestWorker_should_notify_other_players_and_matches_while_one_socket_is_stuck(t *testing.T) {
	q := matchmaker.NewMemQueue()
	hub := stuckNotifier{stuckPlayer: 1, release: make(chan struct{}), sent: make(chan int64, 3)}
	w := matchmaker.NewWorker(q, nil, hub, matchmaker.WorkerConfig{WorkerCount: 1, Interval: 20 * time.Millisecond})
	for player := int64(1); player <= 4; player++ {
		mode := "first"
		if player > 2 {
			mode = "second"
		}
		enqueue(t, q, matchmaker.EnqueueRequest{TenantID: 1, ProjectID: 2, PlayerID: player,
			Mode: matchmaker.ModeMatchOnly, GameMode: mode, MinCount: 2, MaxCount: 2})
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	defer func() { cancel(); close(hub.release); <-done }()

	var got []int64
	timeout := time.After(3 * time.Second)
	for len(got) < 3 {
		select {
		case id := <-hub.sent:
			got = append(got, id)
		case <-timeout:
			assert.Fail(t, "not all players got the event", "got %v", got)
			return
		}
	}

	assert.ElementsMatch(t, []int64{2, 3, 4}, got)
}
