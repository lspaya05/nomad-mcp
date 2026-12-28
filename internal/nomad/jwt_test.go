package nomad_test

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lspaya05/nomad-mcp/internal/fakes"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

const jwksKey = "GET /.well-known/jwks.json"

var (
	signingKey = sync.OnceValue(newKey)
	otherKey   = sync.OnceValue(newKey)
)

func newKey() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func jwks(keys map[string]*rsa.PrivateKey) m {
	list := []m{}
	for _, kid := range slices.Sorted(maps.Keys(keys)) {
		k := keys[kid]
		list = append(list, m{"kty": "RSA", "kid": kid, "alg": "RS256", "use": "sig",
			"n": b64(k.N.Bytes()), "e": b64(big.NewInt(int64(k.E)).Bytes())})
	}
	return m{"keys": list}
}

func sign(key *rsa.PrivateKey, header, claims m) string {
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	signed := b64(h) + "." + b64(c)
	digest := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		panic(err)
	}
	return signed + "." + b64(sig)
}

func goodHeader() m { return m{"alg": "RS256", "kid": "k1", "typ": "JWT"} }

func goodClaims(now time.Time) m {
	return m{"aud": []string{"pane-cluster-hub"}, "exp": now.Add(15 * time.Minute).Unix(),
		"nbf": now.Unix(), "iat": now.Unix(), "nomad_namespace": "pane-cluster", "nomad_allocation_id": "alloc-1"}
}

func TestVerifyRunner(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.json(jwksKey, jwks(map[string]*rsa.PrivateKey{"k1": signingKey()}))
	clock := fakes.NewClock()
	s := f.scheduler(t, clock)
	now := clock.Now()

	claim := func(key string, value any) string {
		c := goodClaims(now)
		if value == nil {
			delete(c, key)
		} else {
			c[key] = value
		}
		return sign(signingKey(), goodHeader(), c)
	}
	header := func(key string, value any) string {
		h := goodHeader()
		h[key] = value
		return sign(signingKey(), h, goodClaims(now))
	}
	good := sign(signingKey(), goodHeader(), goodClaims(now))
	parts := strings.Split(good, ".")
	forged := func(alg string, signature func(signed string) string) string {
		h, _ := json.Marshal(m{"alg": alg, "kid": "k1"})
		signed := b64(h) + "." + parts[1]
		return signed + "." + signature(signed)
	}
	mac := func(signed string) string { // the public key used as an HMAC secret
		h := hmac.New(sha256.New, signingKey().N.Bytes())
		h.Write([]byte(signed))
		return b64(h.Sum(nil))
	}
	other := goodClaims(now)
	other["nomad_allocation_id"] = "alloc-2"
	otherPayload, _ := json.Marshal(other)

	for name, c := range map[string]struct {
		token string
		ok    bool
	}{
		"good":                  {good, true},
		"audience as a string":  {claim("aud", "pane-cluster-hub"), true},
		"just expired":          {claim("exp", now.Add(-10*time.Second).Unix()), true}, // within leeway
		"expired":               {claim("exp", now.Add(-time.Minute).Unix()), false},
		"no expiry":             {claim("exp", nil), false},
		"not yet valid":         {claim("nbf", now.Add(time.Minute).Unix()), false},
		"issued in the future":  {claim("iat", now.Add(time.Minute).Unix()), false},
		"wrong audience":        {claim("aud", []string{"vault"}), false},
		"no audience":           {claim("aud", nil), false},
		"wrong namespace":       {claim("nomad_namespace", "default"), false},
		"no namespace":          {claim("nomad_namespace", nil), false},
		"no allocation":         {claim("nomad_allocation_id", nil), false},
		"signed by another key": {sign(otherKey(), goodHeader(), goodClaims(now)), false},
		"changed payload":       {parts[0] + "." + b64(otherPayload) + "." + parts[2], false},
		"no signature":          {parts[0] + "." + parts[1] + ".", false},
		"alg none":              {forged("none", func(string) string { return "" }), false},
		"alg HS256":             {forged("HS256", mac), false},
		"alg EdDSA header":      {header("alg", "EdDSA"), false},
		"alg RS512 header":      {header("alg", "RS512"), false},
		"no key ID":             {header("kid", ""), false},
		"unknown key ID":        {header("kid", "k9"), false},
		"critical extension":    {header("crit", []string{"x"}), false},
		"two parts":             {parts[0] + "." + parts[1], false},
		"not base64":            {"!." + parts[1] + "." + parts[2], false},
		"empty":                 {"", false},
		"oversized":             {claim("padding", strings.Repeat("x", 9000)), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := s.VerifyRunner(t.Context(), c.token)
			if c.ok {
				if got != "alloc-1" || err != nil {
					t.Errorf("got %q, %v", got, err)
				}
			} else if got != "" || !errors.Is(err, hub.ErrTokenInvalid) {
				t.Errorf("got %q, %v", got, err)
			}
		})
	}
}

// A caller that gives up must not reset the limit on requests to Nomad.
func TestCanceledVerificationsAreLimited(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	f.json(jwksKey, jwks(map[string]*rsa.PrivateKey{"k1": signingKey()}))
	s := f.scheduler(t, fakes.NewClock())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	header := goodHeader()
	header["kid"] = "unknown"
	token := sign(signingKey(), header, goodClaims(time.Now()))
	for range 5 {
		if _, err := s.VerifyRunner(ctx, token); err == nil {
			t.Fatal("accepted")
		}
	}
	if got := f.seen(); len(got) != 1 {
		t.Errorf("requests %v", got)
	}
}

func TestKeyCache(t *testing.T) {
	t.Parallel()
	f := newFake(t)
	clock := fakes.NewClock()
	s := f.scheduler(t, clock)
	token := func(kid string, key *rsa.PrivateKey) string {
		h := goodHeader()
		h["kid"] = kid
		c := goodClaims(clock.Now())
		c["exp"] = clock.Now().Add(24 * time.Hour).Unix()
		return sign(key, h, c)
	}
	k1, k2 := token("k1", signingKey()), token("k2", otherKey())
	fetches := func() int {
		n := 0
		for _, r := range f.seen() {
			if r == jwksKey {
				n++
			}
		}
		return n
	}
	verify := func(step, tok string, ok, unknown bool, wantFetches int) {
		t.Helper()
		_, err := s.VerifyRunner(t.Context(), tok)
		if (err == nil) != ok || (err != nil && errors.Is(err, hub.ErrTokenInvalid) == unknown) {
			t.Errorf("%s: %v", step, err)
		}
		if got := fetches(); got != wantFetches {
			t.Errorf("%s: %d fetches, want %d", step, got, wantFetches)
		}
	}

	f.fail(jwksKey, 500, "down")
	verify("no keys yet is not an invalid token", k1, false, true, 1)
	verify("and is not retried at once", k1, false, true, 1)

	f.json(jwksKey, jwks(map[string]*rsa.PrivateKey{"k1": signingKey()}))
	clock.Advance(30 * time.Second)
	verify("fetched", k1, true, false, 2)
	verify("cached", k1, true, false, 2)
	verify("unknown key, too soon to ask", k2, false, false, 2)

	f.json(jwksKey, jwks(map[string]*rsa.PrivateKey{"k1": signingKey(), "k2": otherKey()}))
	clock.Advance(30 * time.Second)
	verify("rotated in", k2, true, false, 3)

	f.fail(jwksKey, 500, "down")
	clock.Advance(time.Hour)
	verify("a cached key outlives an outage", k1, true, false, 4)

	f.json(jwksKey, jwks(map[string]*rsa.PrivateKey{"k2": otherKey()}))
	clock.Advance(30 * time.Second)
	verify("a removed key is dropped", k1, false, false, 5)
}
