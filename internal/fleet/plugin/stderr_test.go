package plugin

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStderrTail_should_keep_only_the_last_bytes(t *testing.T) {
	var tail stderrTail
	_, _ = tail.Write([]byte(strings.Repeat("a", stderrTailSize)))
	_, _ = tail.Write([]byte("\nlast line\n"))

	assert.Len(t, tail.bytes(), stderrTailSize)
}

func TestStderrTail_should_return_the_last_line(t *testing.T) {
	var tail stderrTail
	_, _ = tail.Write([]byte("first\nAGONES_PROJECT_ISOLATION must be set\n"))

	assert.Equal(t, "AGONES_PROJECT_ISOLATION must be set", tail.LastLine())
}

func TestStderrTail_should_return_the_last_lines_without_a_cut_first_line(t *testing.T) {
	var tail stderrTail
	_, _ = tail.Write([]byte(strings.Repeat("x", stderrTailSize) + "\npanic: boom\ngoroutine 1\n"))

	assert.Equal(t, "panic: boom\ngoroutine 1", tail.Lines())
}

func TestStderrTail_should_be_empty_on_a_nil_tail(t *testing.T) {
	var tail *stderrTail

	assert.Equal(t, []string{"", ""}, []string{tail.LastLine(), tail.Lines()})
}
