package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/abishekprabakar/tidepool/internal/api"
)

// serverReplying returns a client for a test server that answers every
// request with the given status and body.
func serverReplying(t *testing.T, status int, body string) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return New(server.URL)
}

func TestClaimDecodesALease(t *testing.T) {
	c := serverReplying(t, http.StatusOK,
		`{"job_id": 7, "test": "rand_mix", "seed": 42, "token": "abc", "attempt": 2, "lease_seconds": 15, "heartbeat_seconds": 5}`)
	lease, err := c.Claim(context.Background(), "worker-a")
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if lease == nil || lease.JobID != 7 || lease.Test != "rand_mix" || lease.Seed != 42 || lease.Token != "abc" ||
		lease.Attempt != 2 || lease.HeartbeatSeconds != 5 {
		t.Errorf("lease decoded wrongly: %+v", lease)
	}
}

// 204 No Content is how the coordinator says the queue is empty.
func TestClaimOnEmptyQueueIsNotAnError(t *testing.T) {
	c := serverReplying(t, http.StatusNoContent, "")
	lease, err := c.Claim(context.Background(), "worker-a")
	if err != nil || lease != nil {
		t.Errorf("got lease=%+v err=%v, want nil, nil", lease, err)
	}
}

func TestLeaseLostReplyMatchesErrLeaseLost(t *testing.T) {
	c := serverReplying(t, http.StatusConflict, `{"code": "lease_lost", "error": "the lease is no longer valid"}`)

	err := c.Heartbeat(context.Background(), 1, "token")
	if !errors.Is(err, api.ErrLeaseLost) {
		t.Errorf("Heartbeat: got %v, want an error matching ErrLeaseLost", err)
	}
	err = c.Report(context.Background(), 1, api.ResultReport{LeaseToken: "token"})
	if !errors.Is(err, api.ErrLeaseLost) {
		t.Errorf("Report: got %v, want an error matching ErrLeaseLost", err)
	}
	if errors.Is(err, api.ErrNotFound) {
		t.Error("a lease-lost reply also matches ErrNotFound")
	}
}

func TestNotFoundReplyMatchesErrNotFound(t *testing.T) {
	c := serverReplying(t, http.StatusNotFound, `{"code": "not_found", "error": "regression 9: not found"}`)
	_, err := c.RegressionStatus(context.Background(), 9)
	if !errors.Is(err, api.ErrNotFound) {
		t.Errorf("got %v, want an error matching ErrNotFound", err)
	}
}

func TestErrorReplyCarriesStatusAndMessage(t *testing.T) {
	c := serverReplying(t, http.StatusBadRequest, `{"error": "invalid regression: tests is empty"}`)
	_, err := c.Submit(context.Background(), &api.RegressionSpec{})

	var statusErr *StatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("got %v, want a *StatusError", err)
	}
	if statusErr.StatusCode != http.StatusBadRequest || statusErr.Message != "invalid regression: tests is empty" {
		t.Errorf("status error: %+v", statusErr)
	}
	if statusErr.Temporary() {
		t.Error("a 400 reply is reported as temporary; the worker would retry it forever")
	}
}

// A reply that is not in the coordinator's error format, such as a proxy's
// error page, must still give a usable error.
func TestErrorReplyThatIsNotJSON(t *testing.T) {
	c := serverReplying(t, http.StatusBadGateway, "<html>bad gateway</html>")
	err := c.Ping(context.Background())

	var statusErr *StatusError
	if !errors.As(err, &statusErr) {
		t.Fatalf("got %v, want a *StatusError", err)
	}
	if statusErr.StatusCode != http.StatusBadGateway || statusErr.Message != "<html>bad gateway</html>" {
		t.Errorf("status error: %+v", statusErr)
	}
	if !statusErr.Temporary() {
		t.Error("a 502 reply is not reported as temporary; the worker would drop its result")
	}
}

func TestUnreachableCoordinatorIsNotAStatusError(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close() // nothing listens on this address any more

	err := New(url).Ping(context.Background())
	if err == nil {
		t.Fatal("Ping of a closed server succeeded")
	}
	var statusErr *StatusError
	if errors.As(err, &statusErr) {
		t.Errorf("a connection failure was reported as an HTTP reply: %v", err)
	}
}

func TestBaseURLMayEndWithASlash(t *testing.T) {
	var requestedPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedPath = r.URL.Path
		_, _ = w.Write([]byte(`{"status": "ok"}`))
	}))
	defer server.Close()

	if err := New(server.URL + "/").Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if requestedPath != "/healthz" {
		t.Errorf("requested path %q, want /healthz", requestedPath)
	}
}

func TestCacheLookupDecodesTheAnswer(t *testing.T) {
	c := serverReplying(t, http.StatusOK, `{"outcome": "hit", "cache_key": "abc"}`)
	response, err := c.CacheLookup(context.Background(), 7, "token", api.CacheEnvironment{})
	if err != nil {
		t.Fatalf("CacheLookup: %v", err)
	}
	if response.Outcome != api.CacheHit || response.CacheKey != "abc" {
		t.Errorf("response decoded wrongly: %+v", response)
	}
}

// A lookup the coordinator refuses must be recognisable, so that the worker
// runs the job without the cache instead of retrying.
func TestRejectedCacheLookupMatchesErrInvalidRequest(t *testing.T) {
	c := serverReplying(t, http.StatusBadRequest, `{"code": "invalid_request", "error": "invalid request: image digest is empty"}`)
	_, err := c.CacheLookup(context.Background(), 7, "token", api.CacheEnvironment{})
	if !errors.Is(err, api.ErrInvalidRequest) {
		t.Errorf("got %v, want an error matching ErrInvalidRequest", err)
	}
	if errors.Is(err, api.ErrLeaseLost) {
		t.Error("a rejected lookup also matches ErrLeaseLost; the worker would drop the job")
	}
}
