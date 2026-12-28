package release

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func TestOpen(t *testing.T) {
	t.Parallel()
	public, private, _ := ed25519.GenerateKey(nil)
	other, otherPrivate, _ := ed25519.GenerateKey(nil)
	digest := strings.Repeat("a", 64)
	good := Manifest{Version: "v1.2.3", Protocol: 2, Files: []File{{Name: "pane-cluster_linux_arm64",
		Program: Bridge, OS: "linux", Arch: "arm64", Size: 3, SHA256: digest}}}
	for name, tc := range map[string]struct {
		keys   Keys
		signer ed25519.PrivateKey
		change func(*Manifest)
		err    string
	}{
		"good":            {keys: Keys{public}, signer: private},
		"rotated key":     {keys: Keys{other, public}, signer: private},
		"unknown key":     {keys: Keys{public}, signer: otherPrivate, err: "signature is not valid"},
		"no key":          {signer: private, err: "no release public key"},
		"bad version":     {keys: Keys{public}, signer: private, change: func(m *Manifest) { m.Version = "1.2" }, err: "version"},
		"path in a name":  {keys: Keys{public}, signer: private, change: func(m *Manifest) { m.Files[0].Name = "../x" }, err: "not usable"},
		"huge file":       {keys: Keys{public}, signer: private, change: func(m *Manifest) { m.Files[0].Size = MaxBinaryBytes + 1 }, err: "not usable"},
		"no file digest":  {keys: Keys{public}, signer: private, change: func(m *Manifest) { m.Files[0].SHA256 = "" }, err: "not usable"},
		"negative length": {keys: Keys{public}, signer: private, change: func(m *Manifest) { m.Files[0].Size = -1 }, err: "not usable"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := good
			m.Files = []File{good.Files[0]}
			if tc.change != nil {
				tc.change(&m)
			}
			data, err := m.Encode()
			if err != nil {
				t.Fatal(err)
			}
			got, err := tc.keys.Open(data, Sign(tc.signer, data))
			if tc.err == "" {
				if err != nil || got.Version != "v1.2.3" {
					t.Fatalf("%+v %v", got, err)
				}
				if _, err := got.Find(Bridge, "windows", "arm64"); err == nil {
					t.Error("found a file for another platform")
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("error %v, want %q", err, tc.err)
			}
		})
	}
}

// Until a person makes a key, a build verifies nothing.
func TestCompiledKeys(t *testing.T) {
	t.Parallel()
	keys, err := CompiledKeys()
	if err != nil {
		t.Fatal(err)
	}
	if publicKeys == "" {
		if _, err := keys.Open(nil, nil); !errors.Is(err, ErrNoKey) {
			t.Errorf("error %v", err)
		}
	}
	if _, err := ParseKeys(base64.StdEncoding.EncodeToString([]byte("short"))); err == nil {
		t.Error("accepted a short key")
	}
}

func TestTargets(t *testing.T) {
	t.Parallel()
	got := map[string]bool{}
	for _, target := range Targets {
		got[target.Name()] = true
		args, env := target.Command("v1.0.0", "out")
		line := strings.Join(args, " ") + " " + strings.Join(env, " ")
		for _, want := range []string{"-trimpath", "-buildvcs=false", "-buildid=", "version.Version=v1.0.0", "CGO_ENABLED=0", "GOFLAGS= "} {
			if !strings.Contains(line+" ", want) {
				t.Errorf("%s: no %s in %q", target.Name(), want, line)
			}
		}
	}
	for _, name := range []string{
		"pane-cluster_linux_arm64", "pane-cluster_linux_amd64", "pane-cluster_windows_amd64.exe",
		"pane-cluster_windows_arm64.exe", "pane-cluster-hub_linux_arm64", "pane-cluster-hub_linux_amd64",
	} {
		if !got[name] {
			t.Errorf("no target %s", name)
		}
	}
	if len(got) != 6 {
		t.Errorf("targets %v", got)
	}
}
