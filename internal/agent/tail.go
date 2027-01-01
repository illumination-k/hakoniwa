package agent

// tail keeps the last max bytes written to it.
type tail struct {
	max       int
	buf       []byte
	truncated bool
}

func (t *tail) Write(p []byte) (int, error) {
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

func (t *tail) trim(keep int) {
	if excess := len(t.buf) - keep; excess > 0 {
		t.buf = t.buf[:copy(t.buf, t.buf[excess:])]
		t.truncated = true
	}
}

// result returns the kept bytes, without spare capacity as results are kept
// for a long time.
func (t *tail) result() (kept []byte, truncated bool) {
	t.trim(t.max)
	return append([]byte(nil), t.buf...), t.truncated
}
