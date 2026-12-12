package hub

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/audit"
	"github.com/ethan-kane-ops/cellcast/internal/hub/identity"
)

const registrationBody = `{"name":"c2","endpoint":"https://c2.example.test","provider":"generic","trustConfigRef":"t1"}`

var (
	operator = RegistryAdmin{Issuer: "https://token.actions.githubusercontent.com", Subject: "repo:acme/platform:environment:fleet"}
	deployer = &identity.Identity{Issuer: "https://token.actions.githubusercontent.com", Subject: "repo:acme/checkout:ref:refs/heads/main"}
)

// adminServer returns a server whose only registry admin is operator, called by
// caller, with the audit trail captured.
func adminServer(t *testing.T, k8s client.Client, caller *identity.Identity, admins ...RegistryAdmin) (*Server, *trail) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.RegistryAdmins = admins
	tr := &trail{}
	srv, err := NewServer(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)),
		WithAuditor(tr.auditor()),
		WithAuthenticator(stubAuthenticator{id: caller}),
		WithClusterClient(k8s),
	)
	if err != nil {
		t.Fatalf("NewServer() = %v, want nil", err)
	}
	return srv, tr
}

// TestRegistryWritesRefuseACallerWhoMayOnlyPlace is the T-04 control at the
// HTTP route. The hub writes with its own ServiceAccount, so without this check
// any caller a trusted issuer vouches for could register a cell that attracts
// real deploys, or drain one that is serving them.
func TestRegistryWritesRefuseACallerWhoMayOnlyPlace(t *testing.T) {
	tests := []struct {
		name   string
		admins []RegistryAdmin
		caller *identity.Identity
	}{
		{name: "caller is not an admin", admins: []RegistryAdmin{operator}, caller: deployer},
		{name: "no admins configured", admins: nil, caller: &identity.Identity{Issuer: operator.Issuer, Subject: operator.Subject}},
		{name: "subject matches under another issuer", admins: []RegistryAdmin{operator},
			caller: &identity.Identity{Issuer: "https://gitlab.example.test", Subject: operator.Subject}},
		{name: "subject is a prefix of an admin's", admins: []RegistryAdmin{operator},
			caller: &identity.Identity{Issuer: operator.Issuer, Subject: "repo:acme/platform"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k8s := newFakeClient(t, clusterFixture("c1", 1, cellcastv1beta1.ClusterStateLive))
			srv, tr := adminServer(t, k8s, tt.caller, tt.admins...)

			if rec := do(t, srv, http.MethodPost, "/api/v1/clusters", registrationBody); rec.Code != http.StatusForbidden {
				t.Errorf("POST /api/v1/clusters = %d, want %d (body %s)", rec.Code, http.StatusForbidden, rec.Body)
			}
			if rec := do(t, srv, http.MethodPatch, "/api/v1/clusters/c1/state", `{"state":"DRAINING"}`); rec.Code != http.StatusForbidden {
				t.Errorf("PATCH /api/v1/clusters/c1/state = %d, want %d (body %s)", rec.Code, http.StatusForbidden, rec.Body)
			}

			var list cellcastv1beta1.ClusterList
			if err := k8s.List(t.Context(), &list); err != nil {
				t.Fatalf("List() = %v, want nil", err)
			}
			if len(list.Items) != 1 {
				t.Errorf("registry holds %d clusters after a refused registration, want 1", len(list.Items))
			}
			if got := list.Items[0].Spec.State; got != cellcastv1beta1.ClusterStateLive {
				t.Errorf("c1 spec.state = %q after a refused state change, want LIVE", got)
			}

			records := tr.records(t)
			for _, event := range []string{string(audit.EventRegister), string(audit.EventStateChange)} {
				rec := only(t, records, event)
				if rec["outcome"] != string(audit.OutcomeRefused) {
					t.Errorf("%s outcome = %v, want refused", event, rec["outcome"])
				}
				if rec["issuer"] != tt.caller.Issuer || rec["subject"] != tt.caller.Subject {
					t.Errorf("%s names %v/%v, want the caller %s/%s", event, rec["issuer"], rec["subject"], tt.caller.Issuer, tt.caller.Subject)
				}
			}
			if cell := only(t, records, string(audit.EventStateChange))["cell"]; cell != "c1" {
				t.Errorf("state-change cell = %v, want c1", cell)
			}
		})
	}
}

// TestRegistryAdminMayWrite pins the other half: the configured identity gets
// through, and what it did is on the trail with its name on it.
func TestRegistryAdminMayWrite(t *testing.T) {
	k8s := newFakeClient(t, clusterFixture("c1", 1, cellcastv1beta1.ClusterStateLive))
	caller := &identity.Identity{Issuer: operator.Issuer, Subject: operator.Subject}
	srv, tr := adminServer(t, k8s, caller, RegistryAdmin{Issuer: "https://other.example.test", Subject: "x"}, operator)

	if rec := do(t, srv, http.MethodPost, "/api/v1/clusters", registrationBody); rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/clusters = %d, want %d (body %s)", rec.Code, http.StatusCreated, rec.Body)
	}
	if rec := do(t, srv, http.MethodPatch, "/api/v1/clusters/c1/state", `{"state":"DRAINING"}`); rec.Code != http.StatusOK {
		t.Fatalf("PATCH state = %d, want %d (body %s)", rec.Code, http.StatusOK, rec.Body)
	}

	records := tr.records(t)
	for event, cell := range map[audit.Event]string{audit.EventRegister: "c2", audit.EventStateChange: "c1"} {
		rec := only(t, records, string(event))
		if rec["outcome"] != string(audit.OutcomeGranted) {
			t.Errorf("%s outcome = %v, want granted", event, rec["outcome"])
		}
		if rec["subject"] != operator.Subject || rec["cell"] != cell {
			t.Errorf("%s = %v, want subject %s and cell %s", event, rec, operator.Subject, cell)
		}
	}
}

// TestRegistryReadsNeedNoAdmin pins the read routes as they were: any
// authenticated caller may list the fleet (docs/threat-model.md, accepted
// risks).
func TestRegistryReadsNeedNoAdmin(t *testing.T) {
	k8s := newFakeClient(t, clusterFixture("c1", 1, cellcastv1beta1.ClusterStateLive))
	srv, _ := adminServer(t, k8s, deployer, operator)

	for _, target := range []string{"/api/v1/clusters", "/api/v1/clusters/c1"} {
		if rec := do(t, srv, http.MethodGet, target, ""); rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want %d", target, rec.Code, http.StatusOK)
		}
	}
}

func TestParseRegistryAdmin(t *testing.T) {
	tests := []struct {
		raw     string
		want    RegistryAdmin
		wantErr string
	}{
		{
			raw:  "https://token.actions.githubusercontent.com=repo:acme/platform:environment:fleet",
			want: RegistryAdmin{Issuer: "https://token.actions.githubusercontent.com", Subject: "repo:acme/platform:environment:fleet"},
		},
		// An issuer URL carries no '=' (OIDC forbids a query), so the first one
		// is the separator and a subject may contain more.
		{raw: "https://issuer.test=a=b", want: RegistryAdmin{Issuer: "https://issuer.test", Subject: "a=b"}},
		{raw: "https://issuer.test", wantErr: "issuer=subject"},
		{raw: "=repo:acme/platform", wantErr: "issuer=subject"},
		{raw: "https://issuer.test=", wantErr: "issuer=subject"},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := ParseRegistryAdmin(tt.raw)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ParseRegistryAdmin(%q) error = %v, want one mentioning %q", tt.raw, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseRegistryAdmin(%q) = %v, want nil", tt.raw, err)
			}
			if got != tt.want {
				t.Errorf("ParseRegistryAdmin(%q) = %+v, want %+v", tt.raw, got, tt.want)
			}
		})
	}
}

// TestConfigRejectsHalfARegistryAdmin: an entry with an empty half would match
// a caller whose token lacks that claim, so it is refused at startup.
func TestConfigRejectsHalfARegistryAdmin(t *testing.T) {
	for _, admin := range []RegistryAdmin{{Issuer: operator.Issuer}, {Subject: operator.Subject}} {
		cfg := DefaultConfig()
		cfg.RegistryAdmins = []RegistryAdmin{admin}
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate() with registry admin %+v = nil, want an error", admin)
		}
	}
}
