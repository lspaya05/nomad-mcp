package bridge

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestSanitize(t *testing.T) {
	t.Parallel()
	in := `{"ok":true,"sessionId":"sess-1","paneId":"pane-9","generation":7,"state":"ready",
		"machine":"box","worktreePath":"C:\\Users\\someone\\repo","type":"has space","status":"host.tail1234.ts.net",
		"items":[{"code":"ERR_X","message":"/home/someone failed"}],"byPath":{"/home/someone":"x"},"newField":"user@example.com",
		"panes":[{"paneId":"pane-9","report":{"data":{"raspberrypi":{"status":"someones-laptop"}}}},{"paneId":"other","name":"private"}],
		"activity":[{"paneId":"other"},{"kind":"report"}]}`
	want := `{"ok":true,"sessionId":"<session-id>","paneId":"<pane-id>","generation":7,"state":"ready",
		"machine":"<string>","worktreePath":"<string>","type":"<string>","status":"<string>",
		"items":[{"code":"ERR_X","message":"<string>"}],"byPath":{"<key>":"<string>"},"newField":"<string>",
		"panes":[{"paneId":"<pane-id>","report":{"data":"<data>"}}],"activity":[{"kind":"report"}]}`
	var got, expected any
	if err := json.Unmarshal(sanitize([]byte(in), map[string]string{"sess-1": "<session-id>", "pane-9": "<pane-id>"}, "pane-9"), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, expected) {
		t.Errorf("got %v, want %v", got, expected)
	}
	if got := string(sanitize([]byte("error at /home/someone"), nil, "")); got != "\"<not JSON>\"\n" {
		t.Errorf("not JSON became %q", got)
	}
}
