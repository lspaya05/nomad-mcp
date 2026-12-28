package nomad

// Nomad signs workload identities with RS256. Verifying one signature with a
// fixed algorithm needs only crypto/rsa, so no JWT library is used.

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/nomad/api"

	"github.com/lspaya05/nomad-mcp/internal/clock"
	"github.com/lspaya05/nomad-mcp/internal/hub"
)

const (
	algorithm = "RS256"
	audience  = "pane-cluster-hub" // as in jobs/go.nomad.hcl

	jwksPath      = "/.well-known/jwks.json"
	maxTokenBytes = 8 << 10
	minKeyBits    = 2048
	leeway        = 30 * time.Second // between the clocks of the hosts

	// keysMaxAge bounds how long a rotated-out key is still accepted.
	// refreshInterval bounds how often tokens with unknown keys reach Nomad.
	keysMaxAge      = time.Hour
	refreshInterval = 30 * time.Second
	fetchTimeout    = 10 * time.Second
)

// keySet caches Nomad's public keys.
type keySet struct {
	client    *api.Client
	namespace string // a token from any other is refused
	clock     clock.Clock
	// timeout bounds one fetch, during which other verifications wait.
	timeout time.Duration

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey // by key ID
	fetched time.Time                 // of the keys
	tried   time.Time                 // of the last fetch, failed or not
	lastErr error
}

func newKeySet(client *api.Client, namespace string, c clock.Clock) *keySet {
	return &keySet{client: client, namespace: namespace, clock: c, timeout: fetchTimeout}
}

// key returns the public key with this ID, nil if Nomad has no such key.
func (s *keySet) key(ctx context.Context, id string) (*rsa.PublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock.Now()
	_, known := s.keys[id]
	if (!known || now.Sub(s.fetched) >= keysMaxAge) && (s.tried.IsZero() || now.Sub(s.tried) >= refreshInterval) {
		// The fetch serves every caller, so one that gives up neither ends it
		// nor escapes the refresh limit.
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.timeout)
		keys, err := s.fetch(fetchCtx)
		cancel()
		s.tried, s.lastErr = now, err
		if err == nil {
			s.keys, s.fetched = keys, now
		}
	}
	if k := s.keys[id]; k != nil {
		return k, nil // also when a refresh failed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Without the keys the answer is unknown, not "invalid".
	return nil, s.lastErr
}

func (s *keySet) fetch(ctx context.Context) (map[string]*rsa.PublicKey, error) {
	var set struct {
		Keys []struct {
			Kty, Kid, Alg, Use, N, E string
		}
	}
	if _, err := s.client.Raw().Query(jwksPath, &set, query(ctx)); err != nil {
		return nil, fmt.Errorf("nomad: read public keys: %w", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || k.Kid == "" || (k.Alg != "" && k.Alg != algorithm) || (k.Use != "" && k.Use != "sig") {
			continue
		}
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		e, errE := base64.RawURLEncoding.DecodeString(k.E)
		exponent := new(big.Int).SetBytes(e)
		if errN != nil || errE != nil || !exponent.IsInt64() || exponent.Int64() < 3 || exponent.Int64() > 1<<31-1 {
			continue
		}
		key := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(exponent.Int64())}
		if key.N.BitLen() >= minKeyBits {
			keys[k.Kid] = key
		}
	}
	return keys, nil
}

// audiences accepts both forms of the "aud" claim.
type audiences []string

func (a *audiences) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = audiences{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(a))
}

type claims struct {
	Audience     audiences `json:"aud"`
	Expires      *float64  `json:"exp"`
	NotBefore    float64   `json:"nbf"`
	IssuedAt     float64   `json:"iat"`
	Namespace    string    `json:"nomad_namespace"`
	AllocationID string    `json:"nomad_allocation_id"`
}

func segment(s string, v any) bool {
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	return err == nil && json.Unmarshal(b, v) == nil
}

// verify returns the allocation a token was issued to. Every rejection is
// hub.ErrTokenInvalid with no detail, and the token is never echoed.
func (s *keySet) verify(ctx context.Context, token string) (string, error) {
	invalid := hub.ErrTokenInvalid
	parts := strings.Split(token, ".")
	if len(token) > maxTokenBytes || len(parts) != 3 {
		return "", invalid
	}
	var header struct {
		Alg  string   `json:"alg"`
		Kid  string   `json:"kid"`
		Crit []string `json:"crit"`
	}
	// The algorithm is checked before any key is looked up: the token does not
	// choose how it is verified.
	if !segment(parts[0], &header) || header.Alg != algorithm || header.Kid == "" || header.Crit != nil {
		return "", invalid
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil {
		return "", invalid
	}
	key, err := s.key(ctx, header.Kid)
	if err != nil {
		return "", err
	}
	if key == nil {
		return "", invalid
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature) != nil {
		return "", invalid
	}

	var c claims
	if !segment(parts[1], &c) {
		return "", invalid
	}
	now := s.clock.Now()
	early := float64(now.Add(leeway).Unix())
	if c.Expires == nil || *c.Expires <= float64(now.Add(-leeway).Unix()) ||
		c.NotBefore > early || c.IssuedAt > early ||
		!slices.Contains(c.Audience, audience) || c.Namespace != s.namespace || c.AllocationID == "" {
		return "", invalid
	}
	return c.AllocationID, nil
}
