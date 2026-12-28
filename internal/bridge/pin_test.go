package bridge_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lspaya05/nomad-mcp/internal/bridge"
	"github.com/lspaya05/nomad-mcp/internal/contract"
)

func TestPin(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		status int
		body   string
		code   contract.Code
	}{
		"pinned":         {200, `{"version":"v1.0.0","manifest_digest":"d","protocol":2,"min_protocol":1}`, ""},
		"hub too old":    {404, "404 page not found", contract.CodeProtocol},
		"bad credential": {401, `{"error":{"code":"UNAUTHORIZED","message":"no"}}`, contract.CodeUnauthorized},
		"not the hub":    {200, `{}`, contract.CodeInternal},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != contract.PinPath() || r.Header.Get(contract.HeaderProtocol) != "2" ||
					r.Header.Get(contract.HeaderVersion) != "v0.9.0" ||
					r.Header.Get(contract.HeaderAuthorization) != contract.BearerPrefix+"tok" {
					t.Errorf("request %s %v", r.URL.Path, r.Header)
				}
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			client, err := bridge.NewHTTPClient(server.URL, "tok", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			pin, err := client.Pin(t.Context(), "v0.9.0")
			if contract.CodeOf(err) != tc.code || (err == nil && pin.Version != "v1.0.0") {
				t.Errorf("%+v, %v", pin, err)
			}
		})
	}
}
