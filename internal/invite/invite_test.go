package invite

import (
	"encoding/hex"
	"strings"
	"testing"
)

func TestCodeText(t *testing.T) {
	t.Parallel()
	for _, worker := range []bool{true, false} {
		c, err := New("pi.example-net.ts.net", worker)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Parse(c.String())
		if err != nil || got != c {
			t.Fatalf("parsed %+v, %v; want %+v", got, err, c)
		}
		// Nothing a shell or PowerShell reads as more than a word.
		if strings.Trim(c.String(), "abcdefghijklmnopqrstuvwxyz0123456789.-") != "" {
			t.Errorf("unsafe characters in %s", c)
		}
		// 26 base32 characters carry the 128 random bits.
		if secret, _, _ := strings.Cut(c.String()[2:], "."); len(secret) != 26 {
			t.Errorf("secret %q", secret)
		}
		if other, _ := New(c.Host, worker); other.ID() == c.ID() {
			t.Error("two codes are alike")
		}
	}
}

func TestParseRefuses(t *testing.T) {
	t.Parallel()
	good, _ := New("pi.net.ts.net", false)
	secret := good.String()[2:28]
	for name, s := range map[string]string{
		"empty":        "",
		"no kind":      secret + ".pi.net.ts.net",
		"other kind":   "x-" + secret + ".pi.net.ts.net",
		"short secret": "c-" + secret[:25] + ".pi.net.ts.net",
		"not tailnet":  "c-" + secret + ".example.com",
		"port":         "c-" + secret + ".pi.net.ts.net:1",
		"path":         "c-" + secret + ".pi.net.ts.net/x",
		"userinfo":     "c-" + secret + ".a@b.ts.net",
		"suffix trick": "c-" + secret + ".pi.ts.net.example.com",
		"space":        good.String() + " ",
	} {
		if _, err := Parse(s); err == nil {
			t.Errorf("%s: accepted", name)
		} else if s != "" && strings.Contains(err.Error(), s) {
			t.Errorf("%s: the error repeats the code", name)
		}
	}
}

func TestSealOpensOnlyWithTheCode(t *testing.T) {
	t.Parallel()
	c, _ := New("pi.net.ts.net", true)
	want := Bundle{Client: "w-1", Token: "secret-token", Hub: "https://pi.net.ts.net:8444", Server: "100.64.0.1:4647", CA: "ca", Cert: "cert", Key: "key"}
	sealed, err := c.Seal(want)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(sealed), "secret-token") {
		t.Fatal("the bundle is readable")
	}
	if got, err := c.Open(sealed); err != nil || got != want || !got.Worker() {
		t.Fatalf("got %+v, %v", got, err)
	}
	other, _ := New("pi.net.ts.net", true)
	if _, err := other.Open(sealed); err == nil {
		t.Error("another code opened it")
	}
	// The name the hub stores does not give the key.
	if id := c.ID(); len(id) != 64 || id == hex.EncodeToString(c.derive("seal")) {
		t.Errorf("id %s", id)
	}
}
