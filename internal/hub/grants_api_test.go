package hub

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/audit"
	"github.com/ethan-kane-ops/cellcast/internal/hub/grants"
	"github.com/ethan-kane-ops/cellcast/internal/refusal"
)

const grantReadBody = `{"cell":"prod-eu-1","namespace":"payments","rules":[{"apiGroups":[""],"resources":["pods"],"verbs":["get"]}]}`

func grantServer(t *testing.T, trail io.Writer, opts ...Option) *Server {
	t.Helper()
	k8s := newFakeClient(t)
	noCell := func(context.Context, *cellcastv1beta1.Cluster, *cellcastv1beta1.TrustConfig) (kubernetes.Interface, error) {
		return nil, errors.New("no cell in this test")
	}
	svc := grants.New(k8s, k8s, noCell, nil, grants.Config{Namespace: "cellcast-system", TokenCeiling: time.Hour},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	id := testAgent
	return testServer(t, append([]Option{
		WithAuditor(audit.New(slog.New(slog.NewJSONHandler(trail, nil)), nil)),
		WithAuthenticator(stubAuthenticator{id: &id}),
		WithClusterClient(k8s),
		WithGrants(svc, 100, 100),
	}, opts...)...)
}

func refusalOf(t *testing.T, rec *httptest.ResponseRecorder) refusal.Reason {
	t.Helper()
	var body struct {
		Reason refusal.Reason `json:"reason"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not a refusal: %s", rec.Body)
	}
	return body.Reason
}

func TestGrantRoutesAreAbsentUntilConfigured(t *testing.T) {
	id := testAgent
	srv := testServer(t, WithAuthenticator(stubAuthenticator{id: &id}), WithClusterClient(newFakeClient(t)))
	if rec := do(t, srv, http.MethodPost, "/api/v1/grants", grantReadBody); rec.Code != http.StatusNotFound {
		t.Fatalf("POST grants on a hub without grants = %d, want 404", rec.Code)
	}
}

func TestGrantRoutesNeedAuthentication(t *testing.T) {
	srv := grantServer(t, io.Discard, WithAuthenticator(stubAuthenticator{}))
	for _, path := range []string{"/api/v1/grants", "/api/v1/grants/g-abcdefghijklmnopqrst/approve"} {
		if rec := do(t, srv, http.MethodPost, path, grantReadBody); rec.Code != http.StatusUnauthorized {
			t.Errorf("POST %s unauthenticated = %d, want 401", path, rec.Code)
		}
	}
}

func TestGrantRequestWithNoPolicyIsRefused(t *testing.T) {
	srv := grantServer(t, io.Discard)
	rec := do(t, srv, http.MethodPost, "/api/v1/grants", grantReadBody)
	if rec.Code != http.StatusForbidden || refusalOf(t, rec) != refusal.GrantNotPermitted {
		t.Fatalf("POST grants = %d %s, want 403 GrantNotPermitted", rec.Code, rec.Body)
	}
}

func TestAForbiddenRuleIsRefusedAndAudited(t *testing.T) {
	var trail bytes.Buffer
	srv := grantServer(t, &trail)
	body := strings.Replace(grantReadBody, `"get"`, `"escalate"`, 1)
	rec := do(t, srv, http.MethodPost, "/api/v1/grants", body)
	if rec.Code != http.StatusForbidden || refusalOf(t, rec) != refusal.GrantForbiddenRule {
		t.Fatalf("POST grants = %d %s, want 403 GrantForbiddenRule", rec.Code, rec.Body)
	}
	if !strings.Contains(trail.String(), `"event":"grant-request"`) || !strings.Contains(trail.String(), `"reason":"GrantForbiddenRule"`) {
		t.Errorf("refusal not in the trail: %s", trail.String())
	}
}

func TestAMalformedGrantRequestIsInvalid(t *testing.T) {
	srv := grantServer(t, io.Discard)
	rec := do(t, srv, http.MethodPost, "/api/v1/grants", `{"cell":"x","serviceAccount":"admin"}`)
	if rec.Code != http.StatusBadRequest || refusalOf(t, rec) != refusal.InvalidRequest {
		t.Fatalf("POST grants = %d %s, want 400 InvalidRequest", rec.Code, rec.Body)
	}
}

func TestGrantRequestsAreRateLimitedPerCaller(t *testing.T) {
	k8s := newFakeClient(t)
	svc := grants.New(k8s, k8s, nil, nil, grants.Config{Namespace: "cellcast-system"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	id := testAgent
	srv := testServer(t, WithAuthenticator(stubAuthenticator{id: &id}), WithClusterClient(k8s), WithGrants(svc, 0.001, 2))
	for range 2 {
		do(t, srv, http.MethodPost, "/api/v1/grants", grantReadBody)
	}
	rec := do(t, srv, http.MethodPost, "/api/v1/grants", grantReadBody)
	if rec.Code != http.StatusTooManyRequests || refusalOf(t, rec) != refusal.RateLimited || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("third request = %d %s, want 429 RateLimited with Retry-After", rec.Code, rec.Body)
	}
}

func TestAnUnknownGrantIsNotFound(t *testing.T) {
	srv := grantServer(t, io.Discard)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/grants/g-abcdefghijklmnopqrst"},
		{http.MethodPost, "/api/v1/grants/g-abcdefghijklmnopqrst/approve"},
		{http.MethodPost, "/api/v1/grants/g-abcdefghijklmnopqrst/credential"},
		{http.MethodGet, "/api/v1/grants/not-a-grant"},
	} {
		rec := do(t, srv, tc.method, tc.path, "")
		if rec.Code != http.StatusNotFound || refusalOf(t, rec) != refusal.GrantNotFound {
			t.Errorf("%s %s = %d %s, want 404 GrantNotFound", tc.method, tc.path, rec.Code, rec.Body)
		}
	}
}

func slackRequest(secret []byte, body string, at time.Time) *http.Request {
	ts := strconv.FormatInt(at.Unix(), 10)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("v0:" + ts + ":" + body))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/approvals/slack", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	return req
}

func TestTheSlackCallbackIsMountedOnlyWithASecret(t *testing.T) {
	srv := grantServer(t, io.Discard, WithAuthenticator(stubAuthenticator{}))
	rec := httptest.NewRecorder()
	srv.apiHandler().ServeHTTP(rec, slackRequest([]byte("s"), "payload=%7B%7D", time.Now()))
	// Behind the OIDC middleware, with no identity: refused as unauthenticated.
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("slack callback without a secret = %d, want 401 from the API auth", rec.Code)
	}
}

func TestTheSlackCallbackVerifiesBeforeReading(t *testing.T) {
	secret := []byte("signing-secret")
	// No OIDC identity at all: Slack's signature is the only authenticator.
	srv := grantServer(t, io.Discard, WithAuthenticator(stubAuthenticator{}), WithSlackCallbacks(secret))
	payload := `payload=%7B%22type%22%3A%22block_actions%22%2C%22team%22%3A%7B%22id%22%3A%22T1%22%7D%2C%22user%22%3A%7B%22id%22%3A%22U1%22%7D%2C` +
		`%22actions%22%3A%5B%7B%22action_id%22%3A%22cellcast_approve%22%2C%22value%22%3A%22g-abcdefghijklmnopqrst%22%7D%5D%7D`

	for name, req := range map[string]*http.Request{
		"wrong secret": slackRequest([]byte("other"), payload, time.Now()),
		"stale":        slackRequest(secret, payload, time.Now().Add(-10*time.Minute)),
	} {
		rec := httptest.NewRecorder()
		srv.apiHandler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 401", name, rec.Code)
		}
	}

	rec := httptest.NewRecorder()
	srv.apiHandler().ServeHTTP(rec, slackRequest(secret, payload, time.Now()))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "cellcast refused") {
		t.Fatalf("verified callback for an unknown grant = %d %s, want a 200 refusal", rec.Code, rec.Body)
	}
}
