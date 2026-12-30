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

func TestStderrTail_should_keep_the_last_bytes_of_one_long_write(t *testing.T) {
	var tail stderrTail
	long := strings.Repeat("a", 3*stderrTailSize) + strings.Repeat("z", stderrTailSize)

	_, _ = tail.Write([]byte(long))

	assert.Equal(t, strings.Repeat("z", stderrTailSize), string(tail.bytes()))
}

func TestStderrTail_should_not_keep_a_large_buffer_after_one_long_write(t *testing.T) {
	var tail stderrTail

	_, _ = tail.Write(make([]byte, 64*stderrTailSize))

	assert.LessOrEqual(t, cap(tail.buf), 2*stderrTailSize)
}
