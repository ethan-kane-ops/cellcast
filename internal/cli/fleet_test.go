package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fleetHub serves canned answers for the read endpoints and records the
// request it was sent.
type fleetHub struct {
	status int
	body   any
	raw    string
	got    *http.Request
}

func (h *fleetHub) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.got = r
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET; these commands only read", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+theToken {
			t.Errorf("Authorization = %q, want the caller's bearer token", got)
		}
		if h.raw != "" {
			w.WriteHeader(h.status)
			_, _ = w.Write([]byte(h.raw))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(h.status)
		if err := json.NewEncoder(w).Encode(h.body); err != nil {
			t.Errorf("encoding stub response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runFleetCmd runs a client command with the sentinel token, so any leak of it
// into output or an error is unmistakable.
func runFleetCmd(t *testing.T, args ...string) (string, error) {
	t.Helper()
	t.Setenv(tokenEnv, theToken)

	cmd := NewRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func cellBody(name, state, observed string, labels map[string]string) map[string]any {
	return map[string]any{
		"name":           name,
		"endpoint":       "https://" + name + ".example.test",
		"provider":       "eks",
		"trustConfigRef": name,
		"labels":         labels,
		"state":          state,
		"observedState":  observed,
		"createdAt":      "2026-12-01T10:00:00Z",
	}
}

func TestCellsAsksTheHubTheRightQuestion(t *testing.T) {
	list := map[string]any{"clusters": []any{cellBody("prod-euw1", "LIVE", "LIVE", nil)}}

	tests := []struct {
		name      string
		args      []string
		body      any
		wantPath  string
		wantQuery string
	}{
		{name: "the whole fleet", args: nil, body: list, wantPath: "/api/v1/clusters"},
		{
			name:      "a selector goes through as kubectl would write it",
			args:      []string{"-l", "env=prod,region in (euw1,euw2)"},
			body:      list,
			wantPath:  "/api/v1/clusters",
			wantQuery: "env=prod,region in (euw1,euw2)",
		},
		{
			name:     "one cell by name",
			args:     []string{"prod-euw1"},
			body:     cellBody("prod-euw1", "LIVE", "LIVE", nil),
			wantPath: "/api/v1/clusters/prod-euw1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := &fleetHub{status: http.StatusOK, body: tt.body}
			srv := hub.serve(t)

			out, err := runFleetCmd(t, append([]string{"cells", "--hub", srv.URL}, tt.args...)...)
			if err != nil {
				t.Fatalf("cells = %v, want nil\n%s", err, out)
			}
			if hub.got.URL.Path != tt.wantPath {
				t.Errorf("path = %q, want %q", hub.got.URL.Path, tt.wantPath)
			}
			if got := hub.got.URL.Query().Get("labelSelector"); got != tt.wantQuery {
				t.Errorf("labelSelector = %q, want %q", got, tt.wantQuery)
			}
			if !strings.Contains(out, "prod-euw1") {
				t.Errorf("output does not name the cell:\n%s", out)
			}
		})
	}
}

func TestCellsTable(t *testing.T) {
	hub := &fleetHub{status: http.StatusOK, body: map[string]any{"clusters": []any{
		cellBody("prod-euw1", "LIVE", "LIVE", map[string]string{"region": "euw1", "env": "prod"}),
		// Set to DRAINING, still acting on LIVE while the drain delay runs.
		cellBody("prod-euw2", "DRAINING", "LIVE", nil),
		// Registered and not yet reconciled.
		cellBody("dev-euw1", "DARK", "", nil),
	}}}
	srv := hub.serve(t)

	out, err := runFleetCmd(t, "cells", "--hub", srv.URL)
	if err != nil {
		t.Fatalf("cells = %v, want nil", err)
	}

	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 4 {
		t.Fatalf("want a header and three rows, got:\n%s", out)
	}
	for _, want := range [][]string{
		{"NAME", "STATE", "OBSERVED", "PROVIDER", "ENDPOINT", "LABELS"},
		// Labels sorted, so two runs diff cleanly.
		{"prod-euw1", "LIVE", "LIVE", "eks", "https://prod-euw1.example.test", "env=prod,region=euw1"},
		{"prod-euw2", "DRAINING", "LIVE", "eks", "https://prod-euw2.example.test", "-"},
		{"dev-euw1", "DARK", "-", "eks", "https://dev-euw1.example.test", "-"},
	} {
		if !hasRow(lines, want) {
			t.Errorf("no row %v in:\n%s", want, out)
		}
	}
}

func TestCellsJSONIsOneShapeForOneOrMany(t *testing.T) {
	// A script should not have to know whether it asked for one cell to know
	// how to read the answer.
	tests := []struct {
		name string
		args []string
		body any
	}{
		{name: "list", body: map[string]any{"clusters": []any{cellBody("prod-euw1", "LIVE", "LIVE", nil)}}},
		{name: "one", args: []string{"prod-euw1"}, body: cellBody("prod-euw1", "LIVE", "LIVE", nil)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub := &fleetHub{status: http.StatusOK, body: tt.body}
			srv := hub.serve(t)

			out, err := runFleetCmd(t, append([]string{"cells", "--hub", srv.URL, "--json"}, tt.args...)...)
			if err != nil {
				t.Fatalf("cells --json = %v, want nil", err)
			}
			var got struct {
				Cells []Cell `json:"cells"`
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("output is not JSON: %v\n%s", err, out)
			}
			if len(got.Cells) != 1 || got.Cells[0].Name != "prod-euw1" || got.Cells[0].Endpoint == "" {
				t.Errorf("cells = %+v, want prod-euw1 with its endpoint", got.Cells)
			}
		})
	}
}

func TestCapacityTable(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	capacity := &Capacity{
		StalenessWindow: "1m30s",
		Cells: []CellCapacity{
			{
				Cell: "prod-euw1", Health: "Fresh", Utilisation: 0.42, ObservedAt: now.Add(-12 * time.Second),
				Nodes: 3, CPUMilliAllocatable: 12000, CPUMilliCommitted: 5040,
				MemoryBytesAllocatable: 48 << 30, MemoryBytesCommitted: 20 << 30,
				Pods: 41, PodCapacity: 330,
			},
			{
				// The hub kept the numbers of a cell that went quiet. Its
				// utilisation is not current and must not read as if it were.
				Cell: "prod-euw2", Health: "Unknown", Utilisation: 0.05, ObservedAt: now.Add(-5 * time.Minute),
				Nodes: 2, CPUMilliAllocatable: 8000, CPUMilliCommitted: 400,
				MemoryBytesAllocatable: 32 << 30, MemoryBytesCommitted: 1 << 30,
				Pods: 9, PodCapacity: 220,
			},
		},
	}

	var out bytes.Buffer
	if err := writeCapacityTable(&out, capacity, now); err != nil {
		t.Fatalf("writeCapacityTable = %v", err)
	}
	lines := strings.Split(out.String(), "\n")

	for _, want := range [][]string{
		{"CELL", "HEALTH", "UTILISATION", "CPU", "MEMORY", "PODS", "NODES", "REPORTED"},
		{"prod-euw1", "Fresh", "42%", "5.0/12.0", "20.0Gi/48.0Gi", "41/330", "3", "12s", "ago"},
		{"prod-euw2", "Unknown", "-", "0.4/8.0", "1.0Gi/32.0Gi", "9/220", "2", "5m0s", "ago"},
	} {
		if !hasRow(lines, want) {
			t.Errorf("no row %v in:\n%s", want, out.String())
		}
	}
	if !strings.Contains(out.String(), "within 1m30s is Unknown") {
		t.Errorf("output does not name the staleness window:\n%s", out.String())
	}
}

func TestCapacityAsksTheHub(t *testing.T) {
	hub := &fleetHub{status: http.StatusOK, body: map[string]any{
		"stalenessWindow": "1m30s",
		"cells": []any{map[string]any{
			"cell": "prod-euw1", "health": "Fresh", "utilisation": 0.5,
			"observedAt": time.Now().Format(time.RFC3339),
		}},
	}}
	srv := hub.serve(t)

	out, err := runFleetCmd(t, "capacity", "--hub", srv.URL, "--json")
	if err != nil {
		t.Fatalf("capacity = %v, want nil", err)
	}
	if hub.got.URL.Path != "/api/v1/capacity" {
		t.Errorf("path = %q, want /api/v1/capacity", hub.got.URL.Path)
	}
	var got Capacity
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out)
	}
	if got.StalenessWindow != "1m30s" || len(got.Cells) != 1 || got.Cells[0].Utilisation != 0.5 {
		t.Errorf("capacity = %+v, want the hub's answer back", got)
	}
}

func TestEmptyFleetSaysSo(t *testing.T) {
	// An empty table is a header and nothing else, which reads like a
	// rendering bug rather than an answer.
	tests := []struct {
		args []string
		body any
		want string
	}{
		{args: []string{"cells"}, body: map[string]any{"clusters": []any{}}, want: "no cells are registered"},
		{args: []string{"capacity"}, body: map[string]any{"cells": []any{}, "stalenessWindow": "1m30s"}, want: "no cell has reported"},
	}

	for _, tt := range tests {
		t.Run(tt.args[0], func(t *testing.T) {
			srv := (&fleetHub{status: http.StatusOK, body: tt.body}).serve(t)
			out, err := runFleetCmd(t, append(tt.args, "--hub", srv.URL)...)
			if err != nil {
				t.Fatalf("%s = %v, want nil", tt.args[0], err)
			}
			if !strings.Contains(out, tt.want) {
				t.Errorf("output = %q, want it to contain %q", out, tt.want)
			}
		})
	}
}

func TestFleetReadsFailLoudly(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		hub     *fleetHub
		noToken bool
		want    string
	}{
		{
			name: "unauthenticated",
			args: []string{"cells"},
			hub:  &fleetHub{status: http.StatusUnauthorized, body: map[string]string{"error": "unauthenticated"}},
			want: "hub returned 401 Unauthorized: unauthenticated",
		},
		{
			name: "no such cell",
			args: []string{"cells", "prod-nowhere"},
			hub:  &fleetHub{status: http.StatusNotFound, body: map[string]string{"error": "no such cluster"}},
			want: "hub returned 404 Not Found: no such cluster",
		},
		{
			name: "a proxy answering in HTML",
			args: []string{"capacity"},
			hub:  &fleetHub{status: http.StatusBadGateway, raw: "<html>bad gateway</html>"},
			want: "hub returned 502 Bad Gateway",
		},
		{
			name: "a 200 that is not JSON",
			args: []string{"capacity"},
			hub:  &fleetHub{status: http.StatusOK, raw: "<html>login</html>"},
			want: "decoding response",
		},
		{
			name: "a name and a selector",
			args: []string{"cells", "prod-euw1", "-l", "env=prod"},
			want: "cannot be combined",
		},
		{
			name:    "no token",
			args:    []string{"capacity"},
			noToken: true,
			want:    ErrNoToken.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hubURL := "http://127.0.0.1:1"
			if tt.hub != nil {
				hubURL = tt.hub.serve(t).URL
			}

			var (
				out string
				err error
			)
			if tt.noToken {
				t.Setenv(tokenEnv, "")
				cmd := NewRootCmd()
				var buf bytes.Buffer
				cmd.SetOut(&buf)
				cmd.SetErr(&buf)
				cmd.SetArgs(append(tt.args, "--hub", hubURL))
				err = cmd.Execute()
				out = buf.String()
				if !errors.Is(err, ErrNoToken) {
					t.Errorf("err = %v, want ErrNoToken", err)
				}
			} else {
				out, err = runFleetCmd(t, append(tt.args, "--hub", hubURL)...)
			}

			if err == nil {
				t.Fatalf("%v exited zero, want an error", tt.args)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %q, want it to contain %q", err, tt.want)
			}
			if strings.Contains(out+err.Error(), theToken[:10]) {
				t.Errorf("output or error carries the token:\n%s\n%v", out, err)
			}
		})
	}
}

// hasRow reports whether any line holds exactly these whitespace-separated
// fields, in order.
func hasRow(lines []string, fields []string) bool {
	want := strings.Join(fields, " ")
	for _, line := range lines {
		if strings.Join(strings.Fields(line), " ") == want {
			return true
		}
	}
	return false
}
