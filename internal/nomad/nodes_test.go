package nomad

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/nomad/api"

	"github.com/lspaya05/nomad-mcp/internal/clock"
)

func TestNodes(t *testing.T) {
	t.Parallel()
	excluded := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	node := func(eligibility string, drain bool, drained time.Time) *api.Node {
		n := &api.Node{ID: "n1", SchedulingEligibility: eligibility, Drain: drain}
		if !drained.IsZero() {
			n.LastDrain = &api.DrainMetadata{UpdatedAt: drained}
		}
		return n
	}
	for name, c := range map[string]struct {
		node     *api.Node // nil is unknown to Nomad
		eligible bool
		restores bool
	}{
		"eligible":            {node("eligible", false, time.Time{}), true, true},
		"ineligible":          {node("ineligible", false, time.Time{}), false, true},
		"draining":            {node("ineligible", true, time.Time{}), false, false},
		"drained since":       {node("ineligible", false, excluded.Add(time.Minute)), false, false},
		"drained long before": {node("ineligible", false, excluded.Add(-time.Hour)), false, true},
		"gone":                {nil, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var writes []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Nomad-Token") != "node-token" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				switch {
				case r.Method == http.MethodGet && c.node == nil:
					http.Error(w, "node lookup failed", http.StatusNotFound)
				case r.Method == http.MethodGet:
					_ = json.NewEncoder(w).Encode(c.node)
				default:
					body, _ := io.ReadAll(r.Body)
					mu.Lock()
					writes = append(writes, r.URL.Path+" "+string(body))
					mu.Unlock()
					_, _ = w.Write([]byte("{}"))
				}
			}))
			t.Cleanup(server.Close)
			n, err := NewNodes(Config{Address: server.URL, Token: "node-token", HubURL: server.URL, Clock: clock.System{}})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if got, err := n.Eligible(ctx, "n1"); err != nil || got != c.eligible {
				t.Errorf("Eligible = %v, %v", got, err)
			}
			if err := n.Restore(ctx, "n1", excluded); err != nil {
				t.Fatal(err)
			}
			restored := len(writes) == 1 && strings.HasPrefix(writes[0], "/v1/node/n1/eligibility ") &&
				strings.Contains(writes[0], `"Eligibility":"eligible"`)
			if restored != c.restores || len(writes) > 1 {
				t.Errorf("writes = %q", writes)
			}
			writes = nil
			if err := n.Exclude(ctx, "n1"); err != nil {
				t.Fatal(err)
			}
			if len(writes) != 1 || !strings.Contains(writes[0], `"Eligibility":"ineligible"`) {
				t.Errorf("writes = %q", writes)
			}
		})
	}
}
