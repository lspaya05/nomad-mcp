// Package invite is the one-time code that lets a machine join: its text form,
// and the sealing of what the inviter leaves on the hub for it.
package invite

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

// TTL is how long a code can be redeemed.
const TTL = 15 * time.Minute

const secretBytes = 16 // 128 bits

// Code is "w-SECRET.HOST" for a worker and "c-SECRET.HOST" for a client. HOST is
// the hub's tailnet name. It holds nothing a shell or PowerShell treats
// specially.
type Code struct {
	Worker bool
	Host   string
	secret [secretBytes]byte
}

var (
	encoding = base32.StdEncoding.WithPadding(base32.NoPadding)
	codeForm = regexp.MustCompile(`^([wc])-([a-z2-7]{26})\.([a-z0-9-]+(?:\.[a-z0-9-]+)*\.ts\.net)$`)
)

// New makes a code for the hub at host.
func New(host string, worker bool) (Code, error) {
	c := Code{Worker: worker, Host: host}
	rand.Read(c.secret[:])
	_, err := Parse(c.String())
	return c, err
}

// Parse reads the text form. The error never repeats the input.
func Parse(s string) (Code, error) {
	invalid := errors.New("that is not a join code; copy the whole line that the hub printed")
	m := codeForm.FindStringSubmatch(s)
	if m == nil {
		return Code{}, invalid
	}
	secret, err := encoding.DecodeString(strings.ToUpper(m[2]))
	if err != nil || len(secret) != secretBytes {
		return Code{}, invalid
	}
	c := Code{Worker: m[1] == "w", Host: m[3]}
	copy(c.secret[:], secret)
	return c, nil
}

func (c Code) String() string {
	kind := "c"
	if c.Worker {
		kind = "w"
	}
	return kind + "-" + strings.ToLower(encoding.EncodeToString(c.secret[:])) + "." + c.Host
}

func (c Code) derive(purpose string) []byte {
	key, err := hkdf.Key(sha256.New, c.secret[:], nil, "pane-cluster invite v1 "+purpose, 32)
	if err != nil {
		panic(err) // only for an unusable length
	}
	return key
}

// ID is what names the invite on the hub. It reveals neither the code nor the
// key that opens the bundle.
func (c Code) ID() string { return hex.EncodeToString(c.derive("id")) }

// Bundle is what a joining machine receives.
type Bundle struct {
	Client string `json:"client"` // its name on the hub
	Token  string `json:"token"`
	Hub    string `json:"hub"` // https://HOST:8444

	// Only for a worker: the Nomad server and its own certificate.
	Server string `json:"server,omitempty"` // IP:4647
	CA     string `json:"ca,omitempty"`
	Cert   string `json:"cert,omitempty"`
	Key    string `json:"key,omitempty"`
}

// Worker reports whether the bundle holds what a worker needs.
func (b Bundle) Worker() bool { return b.Key != "" }

func (c Code) aead() (cipher.AEAD, error) {
	block, err := aes.NewCipher(c.derive("seal"))
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Seal encrypts a bundle under the code.
func (c Code) Seal(b Bundle) ([]byte, error) {
	data, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	aead, err := c.aead()
	if err != nil {
		return nil, err
	}
	return aead.Seal(nil, nil, data, []byte(c.ID())), nil
}

// Open decrypts what Seal made.
func (c Code) Open(sealed []byte) (Bundle, error) {
	var b Bundle
	aead, err := c.aead()
	if err != nil {
		return b, err
	}
	data, err := aead.Open(nil, nil, sealed, []byte(c.ID()))
	if err != nil {
		return b, errors.New("the hub's answer does not open with this code")
	}
	return b, json.Unmarshal(data, &b)
}
