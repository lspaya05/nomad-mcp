package join

import (
	"context"
	"strings"

	"github.com/lspaya05/nomad-mcp/internal/system"
)

// The user's Path is read without expanding %VARIABLES% and written back as an
// expandable string, so that the person's own entries stay as they wrote them.
// Deleting a variable that does not exist tells running programs to read the
// environment again. The key and the directory arrive in variables, so no
// character of theirs is read as code.
const (
	readPath = `$ErrorActionPreference='Stop'; ` +
		`$k=[Microsoft.Win32.Registry]::CurrentUser.OpenSubKey($env:PANE_CLUSTER_KEY,$true); ` +
		`$p=[string]$k.GetValue('Path','',[Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames); ` +
		`$d=$env:PANE_CLUSTER_BIN; $e=@($p -split ';' | Where-Object {$_}); `
	writePath = `$k.SetValue('Path',($n -join ';'),[Microsoft.Win32.RegistryValueKind]::ExpandString); ` +
		`[Environment]::SetEnvironmentVariable('PANE_CLUSTER_UNSET',$null,'User')`

	// The check prints "there" when the directory is on the Path already.
	checkScript  = readPath + `if($e -contains $d){'there'}`
	addScript    = readPath + `if($e -notcontains $d){$n=$e+$d; ` + writePath + `}`
	removeScript = readPath + `if($e -contains $d){$n=@($e | Where-Object {$_ -ne $d}); ` + writePath + `}`
)

func (c *Client) path(ctx context.Context, script, dir string) (string, error) {
	key := c.PathKey
	if key == "" {
		key = "Environment"
	}
	out, err := c.M.Cmd(ctx, system.Cmd{Name: "powershell", Args: []string{"-NoProfile", "-NonInteractive", "-Command", script},
		Env: []string{"PANE_CLUSTER_KEY=" + key, "PANE_CLUSTER_BIN=" + dir}})
	return strings.TrimSpace(string(out)), err
}

// addToPath records the entry before it adds it, and only one that was not
// there, so that uninstall takes away no entry of the person's.
func (c *Client) addToPath(ctx context.Context, st *state, dir string) error {
	found, err := c.path(ctx, checkScript, dir)
	if err != nil || found == "there" {
		return err
	}
	st.Path = dir
	if err := c.writeState(*st); err != nil {
		return err
	}
	_, err = c.path(ctx, addScript, dir)
	return err
}
