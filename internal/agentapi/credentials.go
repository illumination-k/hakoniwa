package agentapi

import (
	"crypto/subtle"
	"net/http"
	"strconv"
)

const (
	sessionKeyHeader = "X-Hakoniwa-Session-Key"
	epochHeader      = "X-Hakoniwa-Epoch"
)

// Credentials authenticate requests to the agent of one Pod. The session and
// epoch catch requests that reach the wrong Pod, as after Pod IP reuse.
type Credentials struct {
	// Token is hakoniwa.PodToken for SessionKey and Epoch.
	Token      string
	SessionKey string
	Epoch      int64
}

// Sign adds the credentials to a request.
func (c Credentials) Sign(headers http.Header) {
	headers.Set("Authorization", "Bearer "+c.Token)
	headers.Set(sessionKeyHeader, c.SessionKey)
	headers.Set(epochHeader, strconv.FormatInt(c.Epoch, 10))
}

// Verify tells whether headers were signed with the same credentials. The
// agent cannot derive its token, as it must not know the coordinator's secret.
func (c Credentials) Verify(headers http.Header) bool {
	if c.Token == "" {
		return false
	}
	want := http.Header{}
	c.Sign(want)
	ok := 1
	for name := range want {
		ok &= subtle.ConstantTimeCompare([]byte(headers.Get(name)), []byte(want.Get(name)))
	}
	return ok == 1
}
