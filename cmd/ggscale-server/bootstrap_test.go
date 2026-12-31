package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/controlpanel"
)

// waitForEnd blocks until the step context ends, like a lock wait.
func waitForEnd(ctx context.Context) (*controlpanel.Bootstrap, error) {
	<-ctx.Done()
	return nil, fmt.Errorf("control panel bootstrap: lock: %w", ctx.Err())
}

func TestLoadBootstrapWithin_should_name_the_setting_when_the_step_runs_out_of_time(t *testing.T) {
	_, err := loadBootstrapWithin(context.Background(), 10*time.Millisecond, waitForEnd)

	assert.ErrorContains(t, err, "did not end within DB_STATEMENT_TIMEOUT (10ms)")
}

func TestLoadBootstrapWithin_should_keep_the_cause_when_the_step_runs_out_of_time(t *testing.T) {
	_, err := loadBootstrapWithin(context.Background(), 10*time.Millisecond, waitForEnd)

	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestLoadBootstrapWithin_should_return_other_errors_unchanged(t *testing.T) {
	cause := errors.New("write the token file")

	_, err := loadBootstrapWithin(context.Background(), time.Minute, func(context.Context) (*controlpanel.Bootstrap, error) {
		return nil, cause
	})

	assert.Equal(t, cause, err)
}

func TestLoadBootstrapWithin_should_not_name_the_setting_when_the_start_is_cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := loadBootstrapWithin(ctx, time.Minute, waitForEnd)

	assert.NotContains(t, err.Error(), "DB_STATEMENT_TIMEOUT")
}

func TestLoadBootstrapWithin_should_return_the_bootstrap_of_the_step(t *testing.T) {
	want := controlpanel.DisabledBootstrap()

	got, _ := loadBootstrapWithin(context.Background(), time.Minute, func(context.Context) (*controlpanel.Bootstrap, error) {
		return want, nil
	})

	assert.Same(t, want, got)
}
