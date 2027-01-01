package agentapi_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/illumination-k/hakoniwa"
	"github.com/illumination-k/hakoniwa/internal/agentapi"
)

func credentials() agentapi.Credentials {
	return agentapi.Credentials{Token: hakoniwa.PodToken([]byte("secret"), "key", 3), SessionKey: "key", Epoch: 3}
}

func TestCredentials(t *testing.T) {
	signed := func(change func(*agentapi.Credentials)) http.Header {
		c := credentials()
		change(&c)
		headers := http.Header{}
		c.Sign(headers)
		return headers
	}
	if !credentials().Verify(signed(func(*agentapi.Credentials) {})) {
		t.Error("rejected its own signature")
	}
	for name, headers := range map[string]http.Header{
		"unsigned":      {},
		"other secret":  signed(func(c *agentapi.Credentials) { c.Token = hakoniwa.PodToken([]byte("other"), "key", 3) }),
		"empty token":   signed(func(c *agentapi.Credentials) { c.Token = "" }),
		"other session": signed(func(c *agentapi.Credentials) { c.SessionKey = "other" }),
		"other epoch":   signed(func(c *agentapi.Credentials) { c.Epoch = 4 }),
	} {
		if credentials().Verify(headers) {
			t.Errorf("%s: accepted", name)
		}
	}
	unset := agentapi.Credentials{SessionKey: "key", Epoch: 3}
	headers := http.Header{}
	unset.Sign(headers)
	if unset.Verify(headers) {
		t.Error("an agent without a token accepted a request")
	}
}

func newClient(t *testing.T, handler http.HandlerFunc) *agentapi.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return agentapi.NewClient(server.Client(), server.URL, credentials())
}

func TestClientSignsRequests(t *testing.T) {
	client := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if !credentials().Verify(r.Header) {
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	if err := client.Health(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestClientReturnsAgentErrors(t *testing.T) {
	client := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"busy","message":"exec e1 is running"}`))
	})
	err := client.FinishCheckpoint(t.Context(), "op")
	failure, ok := errors.AsType[*agentapi.Error](err)
	if !ok || failure.Code != agentapi.CodeBusy || failure.Status != http.StatusConflict {
		t.Errorf("error = %#v, want busy with status 409", err)
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	followed := false
	client := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/elsewhere" {
			followed = true
			return
		}
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})
	if err := client.Health(t.Context()); err == nil || followed {
		t.Errorf("error = %v, followed = %v, want an error and no second request", err, followed)
	}
}

func TestClientLimitsResponses(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		client := newClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write(make([]byte, agentapi.MaxBodyBytes+1))
		})
		if _, err := client.GetExec(t.Context(), "e1"); !errors.Is(err, agentapi.ErrResponseTooLarge) {
			t.Errorf("status %d: error = %v, want ErrResponseTooLarge", status, err)
		}
	}
}
