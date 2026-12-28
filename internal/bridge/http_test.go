package bridge

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/contract"
)

var (
	runID  = contract.NewRunID([16]byte{1})
	digest = strings.Repeat("a", 64)
)

func client(t *testing.T, h http.HandlerFunc) *HTTPClient {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	c, err := NewHTTPClient(srv.URL, "tok", "session:s1", srv.Client().Transport)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestHTTPRequests(t *testing.T) {
	t.Parallel()
	submit := contract.SubmitRequest{RunRequest: contract.RunRequest{RequestID: "q", Template: "go", Profile: "small"}, SnapshotDigest: digest}
	run := `{"run_id":"` + runID + `","state":"pending","added_later":1}`
	for name, tc := range map[string]struct {
		call               func(context.Context, *HTTPClient) error
		method, uri, body  string
		contentType, reply string
		status             int
	}{
		"upload": {
			call: func(ctx context.Context, c *HTTPClient) error {
				return c.UploadSnapshot(ctx, digest, 5, strings.NewReader("bytes"))
			},
			method: "PUT", uri: "/v1/snapshots/" + digest, body: "bytes", contentType: contract.ContentTypeSnapshot, status: 204,
		},
		"submit": {
			call:   func(ctx context.Context, c *HTTPClient) error { _, err := c.Submit(ctx, submit); return err },
			method: "POST", uri: "/v1/runs", contentType: contract.ContentTypeJSON, reply: run,
			body: `{"request_id":"q","template":"go","profile":"small","snapshot_digest":"` + digest + `"}`,
		},
		"status": {
			call: func(ctx context.Context, c *HTTPClient) error {
				_, err := c.Status(ctx, contract.StatusRequest{RunID: runID, WaitMS: 30000})
				return err
			},
			method: "GET", uri: "/v1/runs/" + runID + "?wait_ms=30000", reply: run,
		},
		"result": {
			call: func(ctx context.Context, c *HTTPClient) error {
				_, err := c.Result(ctx, contract.ResultRequest{RunID: runID, Cursor: "log:5"})
				return err
			},
			method: "GET", uri: "/v1/runs/" + runID + "/result?cursor=log%3A5", reply: run,
		},
		"cancel": {
			call: func(ctx context.Context, c *HTTPClient) error {
				_, err := c.Cancel(ctx, contract.CancelRequest{RunID: runID})
				return err
			},
			method: "POST", uri: "/v1/runs/" + runID + "/cancel", reply: run,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			c := client(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, _ := io.ReadAll(r.Body)
				if r.Method != tc.method || r.URL.RequestURI() != tc.uri || string(body) != tc.body || r.ContentLength != int64(len(tc.body)) {
					t.Errorf("got %s %s, length %d, body %s", r.Method, r.URL.RequestURI(), r.ContentLength, body)
				}
				if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get(contract.HeaderScope) != "session:s1" ||
					r.Header.Get("Content-Type") != tc.contentType {
					t.Errorf("headers = %v", r.Header)
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = io.WriteString(w, tc.reply)
			})
			if err := tc.call(t.Context(), c); err != nil || calls.Load() != 1 {
				t.Errorf("err = %v after %d calls", err, calls.Load())
			}
		})
	}
}

func TestHTTPErrors(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		body   string
		code   contract.Code
	}{
		"hub error":          {404, `{"error":{"code":"NOT_FOUND","message":"run not found"}}`, contract.CodeNotFound},
		"plain unauthorized": {401, "no", contract.CodeUnauthorized},
		"proxy failure":      {502, "<html>bad gateway</html>", contract.CodeHubUnavailable},
		"other status":       {418, "", contract.CodeInternal},
		"not JSON":           {200, "<html>", contract.CodeInternal},
		"bad state":          {200, `{"run_id":"` + runID + `","state":"lost"}`, contract.CodeInternal},
		"bad run id":         {200, `{"run_id":"x","state":"pending"}`, contract.CodeInternal},
		"too large":          {200, strings.Repeat(" ", contract.MaxJSONBytes) + `{}`, contract.CodeInternal},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := client(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			_, err := c.Status(t.Context(), contract.StatusRequest{RunID: runID})
			if contract.CodeOf(err) != tc.code {
				t.Errorf("err = %v, want %s", err, tc.code)
			}
		})
	}
}

func TestHTTPDoesNotFollowRedirects(t *testing.T) {
	t.Parallel()
	var followed atomic.Bool
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	t.Cleanup(target.Close)
	for _, status := range []int{301, 302, 307, 308} {
		c := client(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, status)
		})
		if err := c.UploadSnapshot(t.Context(), digest, 1, strings.NewReader("x")); err == nil {
			t.Errorf("%d was treated as success", status)
		}
	}
	if followed.Load() {
		t.Error("a redirect was followed")
	}
}

func TestHTTPCancelAndUnreachable(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	c := client(t, func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-started
		cancel()
	}()
	if _, err := c.Status(ctx, contract.StatusRequest{RunID: runID, WaitMS: 30000}); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want canceled", err)
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	dead, err := NewHTTPClient(srv.URL, "tok", "pane:p", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = dead.Cancel(t.Context(), contract.CancelRequest{RunID: runID})
	if contract.CodeOf(err) != contract.CodeHubUnavailable || strings.Contains(err.Error(), "tok") {
		t.Errorf("err = %v", err)
	}
	if strings.Contains(contract.RenderError(err), "127.0.0.1") {
		t.Error("the reply names the address")
	}
}

func TestHubURL(t *testing.T) {
	t.Parallel()
	for url, ok := range map[string]bool{
		"https://hub.example:8444": true,
		"http://127.0.0.1:1":       true,
		"http://[::1]:1":           true,
		"http://localhost:1":       true,
		"http://hub.example":       false,
		"http://10.0.0.1":          false,
		"http://localhost.example": false,
		"ftp://127.0.0.1":          false,
		"https://user@hub.example": false,
		"https://hub.example?x=1":  false,
		"hub.example:8444":         false,
		"":                         false,
	} {
		if _, err := NewHTTPClient(url, "t", "pane:p", nil); (err == nil) != ok {
			t.Errorf("%q: err = %v, want accepted %v", url, err, ok)
		}
	}
}
