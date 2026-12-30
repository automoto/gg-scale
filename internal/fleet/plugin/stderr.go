package plugin

import (
	"bytes"
	"strings"
	"sync"
)

// stderrTailSize is how many of the last stderr bytes of a plugin the host
// keeps, to show why the plugin stopped.
const stderrTailSize = 4096

// stderrTail keeps the last stderrTailSize bytes that a plugin wrote to its
// stderr. go-plugin writes each stderr line to it.
type stderrTail struct {
	mu  sync.Mutex
	buf []byte
	cut bool // the first bytes of buf are not the start of a line
}

func (t *stderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - stderrTailSize; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
		t.cut = true
	}
	return len(p), nil
}

func (t *stderrTail) bytes() []byte {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return bytes.Clone(t.buf)
}

// Lines returns the kept lines, without a first line that was cut.
func (t *stderrTail) Lines() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	text, cut := string(t.buf), t.cut
	t.mu.Unlock()
	if cut {
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
	}
	return strings.TrimSpace(text)
}

// LastLine returns the last line that is not empty.
func (t *stderrTail) LastLine() string {
	lines := t.Lines()
	return lines[strings.LastIndexByte(lines, '\n')+1:]
}
