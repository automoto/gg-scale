package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"

	"github.com/automoto/gg-scale/internal/fleet"
)

// noopBackend is the reference fleet.Backend implementation. It allocates
// nothing — every call resolves instantly to a hard-coded address — so it
// doubles as the third-party plugin author template and as the
// integration-test fixture. It also serves project connections (see
// connection.go).
type noopBackend struct {
	counter atomic.Uint64
	// callLog is the file that gets one line for each call, or "" for none.
	callLog string
	logMu   sync.Mutex
	// optionalSecret adds the optional secret field region_key.
	optionalSecret bool
}

func newNoopBackend(callLog string) *noopBackend { return &noopBackend{callLog: callLog} }

const (
	noopBackendName    = "example"
	noopBackendAddress = "127.0.0.1:7777"
)

func (b *noopBackend) Name() string { return noopBackendName }

func (b *noopBackend) Allocate(_ context.Context, conn *fleet.Connection, req fleet.AllocationRequest) (*fleet.Allocation, error) {
	if err := b.callWithConfig("allocate", conn, req.Config); err != nil {
		return nil, err
	}
	ref := fmt.Sprintf("noop-%d", b.counter.Add(1))
	return &fleet.Allocation{
		TenantID:   req.TenantID,
		ProjectID:  req.ProjectID,
		Backend:    noopBackendName,
		BackendRef: ref,
		Region:     req.Region,
		Address:    noopBackendAddress,
		Status:     fleet.StatusReady,
	}, nil
}

func (b *noopBackend) Deallocate(_ context.Context, conn *fleet.Connection, _ fleet.AllocationID, _ string) error {
	return b.call("deallocate", conn)
}

func (b *noopBackend) Status(_ context.Context, conn *fleet.Connection, _ fleet.AllocationID, _ string) (fleet.Status, error) {
	if err := b.call("status", conn); err != nil {
		return fleet.StatusFailed, err
	}
	return fleet.StatusReady, nil
}

func (b *noopBackend) Watch(_ context.Context, conn *fleet.Connection, _ fleet.AllocationID, _ string) (<-chan fleet.StatusUpdate, error) {
	if err := b.call("watch", conn); err != nil {
		return nil, err
	}
	ch := make(chan fleet.StatusUpdate, 1)
	ch <- fleet.StatusUpdate{Status: fleet.StatusReady, Address: noopBackendAddress}
	close(ch)
	return ch, nil
}

func (b *noopBackend) HealthCheck(_ context.Context, conn *fleet.Connection) error {
	return b.call("health", conn)
}

// Ping satisfies the optional pinger contract used by the host's supervisor.
// GGSCALE_EXAMPLE_FAIL_PING=1 makes every probe fail — used by the
// supervisor's exhaust-budget integration test. It also writes the failure to
// stderr, where the host keeps the last lines.
func (b *noopBackend) Ping(_ context.Context) error {
	if os.Getenv("GGSCALE_EXAMPLE_FAIL_PING") == "1" {
		fmt.Fprintln(os.Stderr, "example: ping intentionally failing")
		return errors.New("example: ping intentionally failing")
	}
	return nil
}

// CleanupResolution is idempotent. A real backend deletes resources with the
// ggscale.dev/resolution-id label; this example owns no external resources.
func (b *noopBackend) CleanupResolution(_ context.Context, conn *fleet.Connection, _ int64, _ string, _ map[string]string) error {
	return b.call("cleanup", conn)
}
