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

func TestGuessingIsLimited(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.invite("c-new", idA)
	for i := range 10 {
		if code, _ := e.join(idB); code != 404 {
			t.Fatalf("guess %d: %d", i, code)
		}
	}
	// Now even the right one has to wait, and the answer says nothing about it.
	right, rightBody := e.join(idA)
	wrong, wrongBody := e.join(idB)
	if right != 429 || wrong != 429 || rightBody != wrongBody {
		t.Fatalf("limited: %d %s / %d %s", right, rightBody, wrong, wrongBody)
	}
	e.clock.Advance(time.Minute)
	if code, body := e.join(idA); code != 200 {
		t.Fatalf("after the window: %d %s", code, body)
	}
}
