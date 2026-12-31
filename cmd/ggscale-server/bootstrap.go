package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/automoto/gg-scale/internal/controlpanel"
)

// loadBootstrapWithin runs the bootstrap step of the control panel with a
// time limit. The step holds the first-admin lock from its count of the
// users to its commit, so DB_STATEMENT_TIMEOUT bounds it. When the limit ends
// the error names the setting and its value, and keeps the cause.
func loadBootstrapWithin(ctx context.Context, timeout time.Duration, load func(context.Context) (*controlpanel.Bootstrap, error)) (*controlpanel.Bootstrap, error) {
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	bootstrap, err := load(stepCtx)
	if err == nil {
		return bootstrap, nil
	}
	if errors.Is(stepCtx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("control panel bootstrap did not end within DB_STATEMENT_TIMEOUT (%s): %w", timeout, err)
	}
	return nil, err
}
