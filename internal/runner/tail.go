package runner

import (
	"bytes"
	"sync"
)

// lineStart is how far end looks for the start of a line. More would drop a long line that holds the error.
const lineStart = 256

// tail keeps the last max bytes that were written to it, and counts the rest.
type tail struct {
	mu       sync.Mutex
	max      int
	buf      []byte
	bytes    int64
	lines    int64
	previous byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	// A cut at each write would copy the whole tail for each line of the check.
	if len(t.buf) > 2*t.max {
		t.drop(len(t.buf) - t.max)
	}
	return len(p), nil
}

func (t *tail) drop(n int) {
	t.previous = t.buf[n-1]
	t.bytes += int64(n)
	t.lines += int64(bytes.Count(t.buf[:n], []byte("\n")))
	t.buf = append([]byte(nil), t.buf[n:]...)
}

// end returns at most the last n bytes, and the bytes and the line feeds before them. When it leaves some out, it skips the
// rest of a cut line, because a cut terminal sequence is no longer one.
func (t *tail) end(n int) (text []byte, omittedBytes, omittedLines int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	from := max(0, len(t.buf)-min(n, t.max))
	previous := t.previous
	if from > 0 {
		previous = t.buf[from-1]
	}
	boundary := previous == '\n' || previous == '\r' && !bytes.HasPrefix(t.buf[from:], []byte("\n"))
	if !boundary && (from > 0 || t.bytes > 0) {
		rest := t.buf[from:]
		if i := bytes.IndexAny(rest[:min(len(rest), lineStart)], "\r\n"); i >= 0 {
			if bytes.HasPrefix(rest[i:], []byte("\r\n")) {
				i++
			}
			if i+1 < len(rest) {
				from += i + 1
			}
		}
	}
	return bytes.Clone(t.buf[from:]), t.bytes + int64(from), t.lines + int64(bytes.Count(t.buf[:from], []byte("\n")))
}

func (t *tail) String() string {
	text, _, _ := t.end(logTail)
	return string(text)
}
