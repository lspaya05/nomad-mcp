package version

import (
	"strings"
	"testing"
)

func TestVersionCommand(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args   []string
		code   int
		stdout string
	}{
		{[]string{"version"}, 0, "hub dev\n"}, {nil, 2, ""}, {[]string{"serve"}, 2, ""},
	} {
		var out, errOut strings.Builder
		if code := Main("hub", c.args, &out, &errOut); code != c.code || out.String() != c.stdout {
			t.Errorf("%v: exit %d, stdout %q", c.args, code, out.String())
		}
	}
}
