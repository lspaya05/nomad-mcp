package secretfile

import (
	"os/exec"
	"testing"
)

func setAccess(t *testing.T, path string, share bool) {
	t.Helper()
	me, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{path, "/inheritance:r", "/grant:r", "*" + me + ":F"}
	if share {
		args = append(args, "*S-1-1-0:R") // Everyone
	}
	if out, err := exec.CommandContext(t.Context(), "icacls", args...).CombinedOutput(); err != nil {
		t.Fatalf("icacls: %v\n%s", err, out)
	}
}
