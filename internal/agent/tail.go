package agent

import "sync"

// tail keeps the last max bytes written to it.
type tail struct {
	max int

	mu        sync.Mutex // guards the fields below
	buf       []byte
	truncated bool
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	if n > t.max {
		p = p[n-t.max:]
		t.truncated = true
	}
	// Let the buffer grow to twice the size so that bytes are moved rarely.
	if len(t.buf)+len(p) > 2*t.max {
		t.trim(t.max - len(p))
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

// trim requires t.mu.
func (t *tail) trim(keep int) {
	if excess := len(t.buf) - keep; excess > 0 {
		t.buf = t.buf[:copy(t.buf, t.buf[excess:])]
		t.truncated = true
	}
}

// result returns the bytes kept so far, without spare capacity as results are kept
// for a long time.
func (t *tail) result() (kept []byte, truncated bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.trim(t.max)
	return append([]byte(nil), t.buf...), t.truncated
}
