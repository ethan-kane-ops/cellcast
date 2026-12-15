package hub

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethan-kane-ops/cellcast/internal/hub/identity"
	"github.com/ethan-kane-ops/cellcast/internal/refusal"
	"github.com/ethan-kane-ops/cellcast/internal/version"
)

// TestEveryAPIResponseNamesTheHubVersion covers the header a client reads to
// notice skew. Refusals matter most: an InvalidRequest from a newer client is
// the response the header exists to explain.
//
// A 401 carries no version, the same as GET /api/v1/version, so an anonymous
// caller learns nothing about the build it could not learn before.
func TestEveryAPIResponseNamesTheHubVersion(t *testing.T) {
	caller := &identity.Identity{Issuer: "https://issuer.test", Subject: "repo:example/app"}
	tests := []struct {
		name     string
		authn    Authenticator
		method   string
		path     string
		body     string
		wantCode int
		want     string
	}{
		{"version", stubAuthenticator{id: caller}, http.MethodGet, "/api/v1/version", "", http.StatusOK, version.Get().Version},
		{"a refused placement", stubAuthenticator{id: caller}, http.MethodPost, "/api/v1/placement", `{`, http.StatusServiceUnavailable, version.Get().Version},
		{"an unknown route", stubAuthenticator{id: caller}, http.MethodGet, "/api/v1/nothing", "", http.StatusNotFound, version.Get().Version},
		{"unauthenticated", denyAll{}, http.MethodGet, "/api/v1/version", "", http.StatusUnauthorized, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := testServer(t, WithAuthenticator(tt.authn))
			rec := httptest.NewRecorder()
			srv.apiHandler().ServeHTTP(rec, httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body)))

			if rec.Code != tt.wantCode {
				t.Fatalf("%s %s = %d, want %d", tt.method, tt.path, rec.Code, tt.wantCode)
			}
			if got := rec.Header().Get(version.Header); got != tt.want {
				t.Errorf("%s = %q, want %q", version.Header, got, tt.want)
			}
		})
	}
}

// TestUnknownFieldNamesTheSkew covers the refusal a newer client gets from an
// older hub. "Not valid JSON" about a body that is valid JSON sends the reader
// to the wrong place; naming the field and the hub's version does not.
//
// It is also the guard on unknownField, which reads encoding/json's message:
// if the standard library rewords it, the first case fails here.
func TestUnknownFieldNamesTheSkew(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		want     []string
		wantNone string
	}{
		{"top-level field", `{"workload":"w","cell":"prod-euw1"}`,
			[]string{`"cell"`, "does not know", version.Get().Version}, ""},
		{"nested field", `{"workload":"w","resources":{"cpu":"1","gpu":"1"}}`,
			[]string{`"gpu"`, "does not know"}, ""},
		{"not json", `{`, []string{"not valid placement JSON"}, "does not know"},
		{"wrong type", `{"workload":7}`, []string{"not valid placement JSON"}, "does not know"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := placementServer(t, &stubPlacer{decision: testDecision()}, &stubMinter{}, registeredCell("prod-euw1"))
			rec := post(t, h, tt.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}

			got := decodeRefusal(t, rec.Body.Bytes())
			if got.Reason != string(refusal.InvalidRequest) {
				t.Errorf("reason = %q, want %q", got.Reason, refusal.InvalidRequest)
			}
			for _, want := range tt.want {
				if !strings.Contains(got.Error, want) {
					t.Errorf("error = %q, want it to contain %q", got.Error, want)
				}
			}
			if tt.wantNone != "" && strings.Contains(got.Error, tt.wantNone) {
				t.Errorf("error = %q, want no mention of %q", got.Error, tt.wantNone)
			}
		})
	}
}
