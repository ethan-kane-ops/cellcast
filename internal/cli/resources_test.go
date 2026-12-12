package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// rawBodyHub answers every placement with success and keeps the raw body it
// was sent.
func rawBodyHub(t *testing.T) (*httptest.Server, *map[string]any) {
	t.Helper()
	got := map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading the request: %v", err)
		}
		got = map[string]any{}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("decoding the request %s: %v", raw, err)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(successBody("euw1")); err != nil {
			t.Errorf("encoding stub response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

// TestResourceFlagsReachTheHub covers both commands that ask for a placement.
// The quantities are passed through as written: the hub parses them, so the
// client links no quantity parser.
func TestResourceFlagsReachTheHub(t *testing.T) {
	tests := []struct {
		name string
		args []string
		// want is the resources object the hub receives, nil for none at all.
		want map[string]any
	}{
		{"no flags send no resources", nil, nil},
		{"cpu alone", []string{"--cpu", "500m"}, map[string]any{"cpu": "500m"}},
		{"all three", []string{"--cpu", "250m", "--memory", "512Mi", "--replicas", "3"},
			map[string]any{"cpu": "250m", "memory": "512Mi", "replicas": float64(3)}},
		// Sent so the hub can refuse it. Dropping it here would hide a fit
		// check that is not happening.
		{"replicas alone", []string{"--replicas", "3"}, map[string]any{"replicas": float64(3)}},
	}

	commands := map[string]func(t *testing.T, hub string, args ...string) (string, error){
		"place": func(t *testing.T, hub string, args ...string) (string, error) {
			kubeconfig := filepath.Join(t.TempDir(), "cellcast.kubeconfig")
			return run(t, hub, append([]string{"--workload", "checkout-api", "--kubeconfig", kubeconfig}, args...)...)
		},
		"policy test": runPolicyTestCmd,
	}

	for cmdName, runCmd := range commands {
		for _, tt := range tests {
			t.Run(cmdName+"/"+tt.name, func(t *testing.T) {
				srv, got := rawBodyHub(t)
				if out, err := runCmd(t, srv.URL, tt.args...); err != nil {
					t.Fatalf("%s = %v, want nil\n%s", cmdName, err, out)
				}

				res, present := (*got)["resources"]
				if tt.want == nil {
					if present {
						t.Fatalf("sent resources %v with no resource flags; the request must be what it was before", res)
					}
					return
				}
				m, ok := res.(map[string]any)
				if !ok {
					t.Fatalf("resources = %#v, want an object", res)
				}
				if len(m) != len(tt.want) {
					t.Errorf("resources = %v, want %v", m, tt.want)
				}
				for k, v := range tt.want {
					if m[k] != v {
						t.Errorf("resources.%s = %#v, want %#v", k, m[k], v)
					}
				}
			})
		}
	}
}
