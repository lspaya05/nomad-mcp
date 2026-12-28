package hub_test

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

func TestOwnership(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.submit("req").RunID
	bob := e.addClient("bob")
	missing := contract.NewRunID([16]byte{1})

	calls := func(id string) map[string][2]string {
		return map[string][2]string{
			"status": {"GET", contract.StatusPath(contract.StatusRequest{RunID: id, WaitMS: 30000})},
			"result": {"GET", contract.ResultPath(contract.ResultRequest{RunID: id})},
			"page":   {"GET", contract.ResultPath(contract.ResultRequest{RunID: id, Cursor: "log:0"})},
			"cancel": {"POST", contract.CancelPath(contract.CancelRequest{RunID: id})},
		}
	}
	for who, as := range map[string][2]string{"another client": {bob, scope}, "another scope": {e.token, otherScope}} {
		for name, call := range calls(id) {
			absent := calls(missing)[name]
			want := e.do(absent[0], absent[1], as[0], as[1], nil)
			got := e.do(call[0], call[1], as[0], as[1], nil)
			wantCode(t, got, contract.CodeNotFound)
			if got.Body.String() != want.Body.String() {
				t.Errorf("%s %s: %q differs from a missing run's %q", who, name, got.Body, want.Body)
			}
		}
	}
	e.wantState(id, contract.StateRunning)

	// The same request ID under another scope is another run.
	other := decode[contract.RunResponse](t, e.trySubmit(e.token, otherScope, "req"), http.StatusOK)
	if other.Existing || other.RunID == id {
		t.Errorf("other scope = %+v", other)
	}
}

func TestSnapshotsBelongToTheirClient(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	bob := e.addClient("bob")
	e.upload(bob, archive)
	wantCode(t, e.trySubmit(e.token, scope, "req"), contract.CodeSnapshotMissing)
}

func TestCredentials(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.submit("req").RunID
	path := contract.StatusPath(contract.StatusRequest{RunID: id})
	revoked := e.addClient("bob")
	if err := e.store.RevokeClient(t.Context(), "bob"); err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{"none": "", "wrong": e.token + "x", "revoked": revoked} {
		t.Run(name, func(t *testing.T) {
			wantCode(t, e.do("GET", path, token, scope, nil), contract.CodeUnauthorized)
			wantCode(t, e.do("PUT", contract.UploadSnapshotPath(digestOf("x")), token, scope, []byte("x")), contract.CodeUnauthorized)
		})
	}
	wantCode(t, e.do("GET", path, e.token, "", nil), contract.CodeInvalidArgument)

	// A name is never given out again, revoked or not.
	if _, err := e.store.AddClient(t.Context(), "alice"); err == nil {
		t.Error("added an existing client")
	}
	if _, err := e.store.AddClient(t.Context(), "bob"); err == nil {
		t.Error("added a revoked client")
	}
	if err := e.store.RevokeClient(t.Context(), "bob"); err == nil {
		t.Error("revoked twice")
	}
	e.wantState(id, contract.StateRunning)
}

func TestClientNames(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for _, name := range []string{"", "Bob", "../x", "a/b", "nul", "com1"} {
		if _, err := e.store.AddClient(t.Context(), name); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
}

func TestCredentialIsNotStored(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	files, err := filepath.Glob(filepath.Join(e.dir, "hub.db*"))
	if err != nil || len(files) == 0 {
		t.Fatal("no database files", err)
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte(e.token)) {
			t.Errorf("%s holds the credential", filepath.Base(f))
		}
	}
}

func TestSubmitRejects(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.upload(e.token, archive)
	digest := digestOf(archive)
	for name, tc := range map[string]struct {
		body string
		code contract.Code
	}{
		"not JSON": {"{", contract.CodeInvalidArgument},
		"too large": {`{"request_id":"` + string(bytes.Repeat([]byte("a"), contract.MaxJSONBytes)) + `"}`,
			contract.CodeInvalidArgument},
		"invalid":  {`{"request_id":"r","template":"go","profile":"small"}`, contract.CodeInvalidArgument},
		"template": {`{"request_id":"r","template":"other","profile":"small","snapshot_digest":"` + digest + `"}`, contract.CodePolicyDenied},
		"profile":  {`{"request_id":"r","template":"go","profile":"huge","snapshot_digest":"` + digest + `"}`, contract.CodePolicyDenied},
	} {
		t.Run(name, func(t *testing.T) {
			wantCode(t, e.do("POST", contract.SubmitPath(), e.token, scope, []byte(tc.body)), tc.code)
		})
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestSnapshotUploadRejects(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	digest := digestOf(archive)
	for name, tc := range map[string]struct {
		body     io.Reader
		declared int64 // Content-Length, -1 if unknown
		code     contract.Code
	}{
		"declared too large": {bytes.NewReader([]byte(archive)), contract.MaxSnapshotBytes + 1, contract.CodeSnapshotTooLarge},
		"streamed too large": {io.LimitReader(zeros{}, contract.MaxSnapshotBytes+1), -1, contract.CodeSnapshotTooLarge},
		"wrong digest":       {bytes.NewReader([]byte("other")), 5, contract.CodeSnapshotMismatch},
		"shorter than declared": {bytes.NewReader([]byte(archive)), int64(len(archive)) + 1,
			contract.CodeInvalidArgument},
		"broken off": {io.MultiReader(bytes.NewReader([]byte(archive)), errReader{}), -1, contract.CodeInvalidArgument},
	} {
		t.Run(name, func(t *testing.T) {
			r := e.request("PUT", contract.UploadSnapshotPath(digest), e.token, scope, tc.body)
			r.ContentLength = tc.declared
			wantCode(t, e.serve(r), tc.code)
		})
	}
	wantCode(t, e.trySubmit(e.token, scope, "req"), contract.CodeSnapshotMissing)
	for _, dir := range []string{"tmp", "snapshots"} {
		if files, err := os.ReadDir(filepath.Join(e.dir, dir)); err != nil || len(files) != 0 {
			t.Errorf("%s holds %d files (%v)", dir, len(files), err)
		}
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestParsePolicy(t *testing.T) {
	t.Parallel()
	const ok = `"templates":["go"],"profiles":["small"],"max_concurrent_per_client":1,"max_queued":0`
	p, err := hub.ParsePolicy([]byte(`{` + ok + `}`))
	if err != nil || p.Retention != 7*24*time.Hour || p.MaxQueued != 0 ||
		p.MaxSnapshotsPerClient != 50 || p.MaxSnapshotBytesPerClient != 1<<30 {
		t.Fatalf("policy = %+v, %v", p, err)
	}
	for name, text := range map[string]string{
		"unknown key":    `{` + ok + `,"max_queue":1}`,
		"trailing data":  `{` + ok + `}{}`,
		"no templates":   `{"profiles":["small"],"max_concurrent_per_client":1,"max_queued":0}`,
		"no profiles":    `{"templates":["go"],"max_concurrent_per_client":1,"max_queued":0}`,
		"no concurrency": `{"templates":["go"],"profiles":["small"],"max_queued":0}`,
		"no queue limit": `{"templates":["go"],"profiles":["small"],"max_concurrent_per_client":1}`,
		"bad retention":  `{` + ok + `,"retention":"-1h"}`,
		"no snapshots":   `{` + ok + `,"max_snapshots_per_client":0}`,
		"no bytes":       `{` + ok + `,"max_snapshot_bytes_per_client":0}`,
	} {
		if _, err := hub.ParsePolicy([]byte(text)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNewerDatabaseIsRefused(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := hub.OpenStore(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetSchemaVersion(t.Context(), 99); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s, err := hub.OpenStore(t.Context(), dir); err == nil {
		s.Close()
		t.Fatal("opened a newer database")
	}
}

func TestServerTimeouts(t *testing.T) {
	t.Parallel()
	s := hub.NewServer("", http.NotFoundHandler())
	wait := contract.MaxWaitMS * time.Millisecond
	if s.ReadHeaderTimeout <= 0 || s.ReadTimeout <= wait || s.WriteTimeout <= wait || s.IdleTimeout <= 0 {
		t.Errorf("timeouts: %+v", s)
	}
}
