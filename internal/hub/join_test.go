package hub_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/contract"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

func (e *env) invite(name, id string) string {
	e.t.Helper()
	token := "token-of-" + name
	err := e.store.AddInvite(e.t.Context(), hub.Invite{
		Client: name, TokenHash: hub.TokenHash(token), ID: id,
		Sealed: []byte("sealed for " + name), Expires: e.clock.Now().Add(15 * time.Minute),
	}, e.clock.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

func (e *env) join(id string) (int, string) {
	body, _ := json.Marshal(contract.JoinRequest{ID: id})
	w := e.serve(e.request(http.MethodPost, contract.JoinPath(), "", "", bytes.NewReader(body)))
	return w.Code, w.Body.String()
}

var (
	idA = strings.Repeat("a", 64)
	idB = strings.Repeat("b", 64)
)

func TestInviteWorksOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	token := e.invite("c-new", idA)
	code, body := e.join(idA)
	var got contract.JoinResponse
	if code != 200 || json.Unmarshal([]byte(body), &got) != nil || string(got.Sealed) != "sealed for c-new" {
		t.Fatalf("join: %d %s", code, body)
	}
	// The credential it carries works.
	r := e.serve(e.request(http.MethodGet, contract.PinPath(), token, "", nil))
	if r.Code != 200 {
		t.Fatalf("pin with the new token: %d %s", r.Code, r.Body)
	}
	usedCode, used := e.join(idA)
	wrongCode, wrong := e.join(idB)
	if usedCode != 404 || used != wrong || wrongCode != usedCode {
		t.Fatalf("a used and a wrong code differ: %d %s / %d %s", usedCode, used, wrongCode, wrong)
	}
}

func TestInviteExpires(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		after time.Duration
		want  int
	}{"just before": {15*time.Minute - time.Second, 200}, "at the limit": {15 * time.Minute, 404}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.invite("c-new", idA)
			e.clock.Advance(c.after)
			if code, body := e.join(idA); code != c.want {
				t.Fatalf("%d %s", code, body)
			}
		})
	}
}

// The next invite revokes the client of one that expired unused: nobody can have
// its credential.
func TestExpiredInviteRevokesItsClient(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	expired := e.invite("c-old", idA)
	redeemed := e.invite("c-used", idB)
	e.join(idB)
	e.clock.Advance(time.Hour)
	e.invite("c-next", strings.Repeat("c", 64))
	for token, want := range map[string]int{expired: 401, redeemed: 200} {
		if r := e.serve(e.request(http.MethodGet, contract.PinPath(), token, "", nil)); r.Code != want {
			t.Errorf("%s: %d, want %d", token, r.Code, want)
		}
	}
}

func TestTwoJoinsAtOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.invite("c-new", idA)
	codes := make([]int, 8)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i], _ = e.join(idA) })
	}
	wg.Wait()
	won := 0
	for _, c := range codes {
		if c == 200 {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("%d joins got the invite: %v", won, codes)
	}
}

// Guesses are limited, and no number of them keeps the right code out.
func TestGuessingIsLimited(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.invite("c-new", idA)
	for i := range 10 {
		if code, _ := e.join(idB); code != 404 {
			t.Fatalf("guess %d: %d", i, code)
		}
	}
	for _, guess := range []string{idB, "not hex"} {
		if code, body := e.join(guess); code != 429 {
			t.Fatalf("over the limit: %d %s", code, body)
		}
	}
	if code, body := e.join(idA); code != 200 {
		t.Fatalf("the right code: %d %s", code, body)
	}
	e.clock.Advance(time.Minute)
	if code, body := e.join(idB); code != 404 {
		t.Fatalf("after the window: %d %s", code, body)
	}
}

func (e *env) inviteWorker(name, id string, certExpires time.Time) string {
	e.t.Helper()
	token := "token-of-" + name
	err := e.store.AddInvite(e.t.Context(), hub.Invite{Client: name, TokenHash: hub.TokenHash(token), ID: id,
		Sealed: []byte("sealed"), Expires: e.clock.Now().Add(15 * time.Minute), CertExpires: certExpires}, e.clock.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	return token
}

func (e *env) redeem(id string) {
	e.t.Helper()
	if code, body := e.join(id); code != 200 {
		e.t.Fatalf("join: %d %s", code, body)
	}
}

// installed is what a worker sends once it runs with its certificate.
func (e *env) installed(token, host string) {
	e.t.Helper()
	body, _ := json.Marshal(contract.WorkerInstalledRequest{Host: host})
	if w := e.serve(e.request(http.MethodPost, contract.WorkerInstalledPath(), token, "", bytes.NewReader(body))); w.Code != 204 {
		e.t.Fatalf("installed: %d %s", w.Code, w.Body)
	}
}

func TestCertificateWarning(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	e := newEnv(t)
	now := e.clock.Now()
	first := e.inviteWorker("w-first", idA, now.Add(40*day))
	days := func() *int {
		t.Helper()
		var pin contract.PinResponse
		w := e.serve(e.request(http.MethodGet, contract.PinPath(), first, "", nil))
		if err := json.Unmarshal(w.Body.Bytes(), &pin); err != nil || w.Code != 200 {
			t.Fatalf("pin: %d %s", w.Code, w.Body)
		}
		return pin.CertDays
	}
	list := func() []hub.Cert {
		t.Helper()
		certs, err := e.store.Certificates(t.Context(), e.clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		return certs
	}
	if len(list()) != 0 {
		t.Fatal("a certificate that nobody redeemed counts")
	}
	e.redeem(idA)
	e.installed(first, "box.example.ts.net")
	if got := list(); len(got) != 1 || got[0].Host != "box.example.ts.net" || days() != nil {
		t.Fatalf("40 days ahead: %+v", got)
	}
	e.clock.Advance(15 * day)
	if d := days(); d == nil || *d != 25 {
		t.Fatalf("25 days ahead: %v", d)
	}
	// A redeemed line replaces nothing: the worker may never install it.
	second := e.inviteWorker("w-second", idB, e.clock.Now().Add(365*day))
	e.redeem(idB)
	if got := list(); len(got) != 2 || days() == nil {
		t.Fatalf("redeemed only: %+v", got)
	}
	e.installed(second, "box.example.ts.net")
	if got := list(); len(got) != 1 || got[0].Client != "w-second" || days() != nil {
		t.Fatalf("renewed: %+v", got)
	}
	// A machine that joined as a client only drops its own record, not another.
	third := e.inviteWorker("w-third", strings.Repeat("c", 64), e.clock.Now().Add(365*day))
	e.redeem(strings.Repeat("c", 64))
	e.installed(third, "")
	if got := list(); len(got) != 1 || got[0].Client != "w-second" {
		t.Fatalf("client only: %+v", got)
	}
	// The hub's own certificate counts too.
	e.hub.ServerCertExpiry = e.clock.Now().Add(3 * day)
	if d := days(); d == nil || *d != 3 {
		t.Fatalf("server: %v", d)
	}
}
