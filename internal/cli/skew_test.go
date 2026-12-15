package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethan-kane-ops/cellcast/internal/refusal"
	"github.com/ethan-kane-ops/cellcast/internal/version"
)

func TestSkewed(t *testing.T) {
	tests := []struct {
		client, hub string
		want        bool
	}{
		{"v0.5.0", "v0.5.0", false},
		{"v0.5.1", "v0.5.0", false},
		{"v0.5.0-3-gabc1234-dirty", "v0.5.2", false},
		{"v0.6.0", "v0.5.0", true},
		{"v0.5.0", "v0.6.0-rc.1", true},
		{"v1.0.0", "v0.10.0", true},
		{"dev", "v0.5.0", false},
		{"v0.5.0", "dev", false},
		{"v0.6.0", "", false},
		{"abc1234", "v0.5.0", false},
		{"v0.5", "v0.6.0", false},
		{"0.6.0", "v0.5.0", false},
	}

	for _, tt := range tests {
		if got := skewed(tt.client, tt.hub); got != tt.want {
			t.Errorf("skewed(%q, %q) = %v, want %v", tt.client, tt.hub, got, tt.want)
		}
	}
}

// versionedHub answers every request with status and body, naming hubVersion
// the way the hub does.
func versionedHub(t *testing.T, hubVersion string, status int, body any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(version.Header, hubVersion)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("encoding stub response: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestSkewWarnsAndStillPlaces is the ticket's done condition: a client a minor
// release ahead of its hub says so, naming both, and a request the hub
// understands still succeeds. Skew alone must never fail a deploy.
func TestSkewWarnsAndStillPlaces(t *testing.T) {
	tests := []struct {
		name       string
		client     string
		hub        string
		wantWarned bool
	}{
		{"one minor ahead", "v0.6.0", "v0.5.0", true},
		{"one major behind", "v0.5.0", "v1.0.0", true},
		{"patch apart", "v0.5.1", "v0.5.0", false},
		{"dev client", "dev", "v0.5.0", false},
		{"hub that names no version", "v0.6.0", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := versionedHub(t, tt.hub, http.StatusOK, successBody("prod-euw1"))
			var warn bytes.Buffer
			c := &Client{hub: srv.URL, token: "caller-token", http: srv.Client(), version: tt.client, warn: &warn}

			// Twice, because a warning per request would bury a build log.
			for range 2 {
				got, err := c.Place(t.Context(), placeRequest{Workload: "checkout-api"})
				if err != nil {
					t.Fatalf("Place() = %v, want a placement despite the skew", err)
				}
				if got.Cell != "prod-euw1" {
					t.Errorf("Cell = %q, want prod-euw1", got.Cell)
				}
			}

			out := warn.String()
			if !tt.wantWarned {
				if out != "" {
					t.Errorf("warning = %q, want none", out)
				}
				return
			}
			if n := strings.Count(out, "warning:"); n != 1 {
				t.Errorf("warned %d times, want once: %q", n, out)
			}
			for _, v := range []string{tt.client, tt.hub} {
				if !strings.Contains(out, v) {
					t.Errorf("warning = %q, want it to name %q", out, v)
				}
			}
			if strings.Contains(out, "caller-token") || strings.Contains(out, theToken) {
				t.Errorf("warning = %q, carries token material", out)
			}
		})
	}
}

// TestSkewWarnsOnARefusal covers the case the warning exists for: an older hub
// refusing a field it does not know. The refusal still surfaces unchanged; the
// warning is the explanation beside it.
func TestSkewWarnsOnARefusal(t *testing.T) {
	srv := versionedHub(t, "v0.5.0", http.StatusBadRequest, map[string]string{
		"reason": string(refusal.InvalidRequest),
		"error":  `request has a field this hub does not know: "explain"`,
	})
	var warn bytes.Buffer
	c := &Client{hub: srv.URL, token: "caller-token", http: srv.Client(), version: "v0.6.0", warn: &warn}

	_, err := c.Place(t.Context(), placeRequest{Workload: "checkout-api"})
	var ref *Refusal
	if !errors.As(err, &ref) || ref.Reason != refusal.InvalidRequest {
		t.Fatalf("Place() = %v, want an InvalidRequest refusal", err)
	}
	if out := warn.String(); !strings.Contains(out, "v0.6.0") || !strings.Contains(out, "v0.5.0") {
		t.Errorf("warning = %q, want it to name both versions", out)
	}
}

// TestSkewWarnsOnAFleetRead holds the read verbs to the same rule as place:
// they share the hub, so they share the warning.
func TestSkewWarnsOnAFleetRead(t *testing.T) {
	srv := versionedHub(t, "v0.5.0", http.StatusOK, map[string]any{"cells": []any{}})
	var warn bytes.Buffer
	c := &Client{hub: srv.URL, token: "caller-token", http: srv.Client(), version: "v0.6.0", warn: &warn}

	if _, err := c.Cells(t.Context(), "", ""); err != nil {
		t.Fatalf("Cells() = %v, want success despite the skew", err)
	}
	if out := warn.String(); !strings.Contains(out, "v0.6.0") || !strings.Contains(out, "v0.5.0") {
		t.Errorf("warning = %q, want it to name both versions", out)
	}
}
