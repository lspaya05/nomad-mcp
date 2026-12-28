package nomad

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/clock"
)

// A Nomad that never answers must not hold every verification forever.
func TestKeyFetchHasItsOwnTimeout(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)

	s, err := New(Config{Address: server.URL, HubURL: "https://hub.example", Clock: clock.System{}})
	if err != nil {
		t.Fatal(err)
	}
	s.keys.timeout = 20 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		_, err := s.keys.key(context.Background(), "k1")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("no error")
		}
	case <-time.After(30 * time.Second): // only a failing run waits for this
		t.Error("the fetch did not time out")
	}
}
