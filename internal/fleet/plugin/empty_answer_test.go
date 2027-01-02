package plugin

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

func TestClient_Allocate_should_return_an_error_for_an_empty_answer(t *testing.T) {
	impl := &fakeBackend{allocate: func(fleet.AllocationRequest) (*fleet.Allocation, error) { return nil, nil }}
	c, cleanup := dialBufconn(t, impl)
	defer cleanup()

	_, err := c.Allocate(context.Background(), nil, fleet.AllocationRequest{TenantID: 1})

	assert.Error(t, err)
}
