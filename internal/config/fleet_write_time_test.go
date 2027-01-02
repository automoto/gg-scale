package config

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/automoto/gg-scale/internal/fleet"
)

// The budget check of the config counts the result writes of the cleanup
// job with its own copy of their time limit: it must be the limit that the
// job uses.
func TestFleetResultWriteTime_should_be_the_write_time_of_the_job(t *testing.T) {
	assert.Equal(t, fleet.ResultWriteTimeout, fleetResultWriteTime)
}
