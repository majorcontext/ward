package runner

import (
	"bytes"
	"sync"
)

// lineStart is how far String looks for the start of a line. More would drop a long line that holds the error.
const lineStart = 256

// tail keeps the last max bytes that were written to it. When it dropped some, String skips the rest of a cut line, because a
// cut terminal sequence is no longer one.
type tail struct {
	mu  sync.Mutex
	max int
	cut bool
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.cut = true
		t.buf = append([]byte(nil), t.buf[len(t.buf)-t.max:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if i := bytes.IndexAny(t.buf[:min(len(t.buf), lineStart)], "\r\n"); t.cut && i >= 0 && i+1 < len(t.buf) {
		return string(t.buf[i+1:])
	}
	return string(t.buf)
}
