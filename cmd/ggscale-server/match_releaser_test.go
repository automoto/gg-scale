package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// An interface that holds a nil *fleet.Manager is not nil, and the cleanup
// job would call it.
func TestMatchReleaser_should_be_nil_when_fleets_are_off(t *testing.T) {
	assert.True(t, matchReleaser(nil) == nil)
}
