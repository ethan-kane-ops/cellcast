package grants

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/audit"
	"github.com/ethan-kane-ops/cellcast/internal/hub/identity"
	"github.com/ethan-kane-ops/cellcast/internal/refusal"
)

const (
	testNS    = "cellcast-system"
	grantNS   = "cellcast-grants"
	agentIss  = "https://agents.example.test"
	agentSub  = "system:serviceaccount:agents:incident-bot"
	humanIss  = "https://idp.example.test"
	testCell  = "prod-eu-1"
	targetNS  = "payments"
	readBody  = `{"cell":"prod-eu-1","namespace":"payments","rules":[{"apiGroups":[""],"resources":["pods","pods/log"],"verbs":["get","list"]}],"reason":"OOM loop"}`
	scaleBody = `{"cell":"prod-eu-1","namespace":"payments","rules":[{"apiGroups":["apps"],"resources":["deployments/scale"],"verbs":["patch"]}],"ttl":"10m","reason":"scale checkout"}`
	writeBody = `{"cell":"prod-eu-1","namespace":"payments","rules":[{"apiGroups":["apps"],"resources":["deployments"],"verbs":["patch"]}],"ttl":"10m","reason":"restart checkout"}`
)

var (
	agent = &identity.Identity{Issuer: agentIss, Subject: agentSub}
	alice = &identity.Identity{Issuer: humanIss, Subject: "alice"}
	bob   = &identity.Identity{Issuer: humanIss, Subject: "bob"}
	eve   = &identity.Identity{Issuer: humanIss, Subject: "eve"}
)

type env struct {
	svc   *Service
	hub   client.Client
	spoke *k8sfake.Clientset
	trail *trail
	now   time.Time
	mu    sync.Mutex
}

func (e *env) clock() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.now
}

func (e *env) advance(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = e.now.Add(d)
}

type trail struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (t *trail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.Write(p)
}

func (t *trail) raw() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}

func (t *trail) records(tb testing.TB) []map[string]any {
	tb.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(t.raw()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			tb.Fatalf("audit line is not JSON: %v\n%s", err, line)
		}
		out = append(out, m)
	}
	return out
}

func (t *trail) last(tb testing.TB, event string) map[string]any {
	tb.Helper()
	recs := t.records(tb)
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i]["event"] == event {
			return recs[i]
		}
	}
	tb.Fatalf("no %s record in the trail:\n%s", event, t.raw())
	return nil
}

func policy() *cellcastv1beta1.AgentPolicy {
	return &cellcastv1beta1.AgentPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "incident", Namespace: testNS},
		Spec: cellcastv1beta1.AgentPolicySpec{
			Subjects:       []cellcastv1beta1.SubjectSelector{{Issuer: agentIss, Subject: agentSub}},
			PermittedCells: metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
			Namespaces:     []string{targetNS},
			Rules: []cellcastv1beta1.AgentRule{
				{ResourceRule: rule(",apps", "pods,pods/log,events,deployments", "get,list,watch"), Approval: cellcastv1beta1.GrantApprovalAuto},
				{ResourceRule: rule("apps", "deployments", "patch"), Approval: cellcastv1beta1.GrantApprovalRequired},
				{ResourceRule: rule("apps", "deployments/scale", "patch"), Approval: cellcastv1beta1.GrantApprovalRequired},
				{ResourceRule: rule("", "secrets", "get"), Approval: cellcastv1beta1.GrantApprovalRequired},
			},
			AllowSensitive: true,
			Approvers: []cellcastv1beta1.ApproverIdentity{
				{Issuer: humanIss, Subject: "alice"}, {Issuer: humanIss, Subject: "bob"},
			},
		},
	}
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := cellcastv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if len(objs) == 0 {
		objs = []client.Object{policy()}
	}
	trust := &cellcastv1beta1.TrustConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cell-trust", Namespace: testNS},
		Spec: cellcastv1beta1.TrustConfigSpec{
			Provider:         cellcastv1beta1.TrustProviderKubernetes,
			CredentialSource: cellcastv1beta1.CredentialSource{InCluster: true},
			Kubernetes: &cellcastv1beta1.KubernetesTrust{
				ServiceAccountName: "deployer", Namespace: "apps",
				Grants: &cellcastv1beta1.GrantTrust{Namespace: grantNS},
			},
		},
	}
	cell := &cellcastv1beta1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: testCell, Namespace: testNS, Labels: map[string]string{"env": "prod"}},
		Spec: cellcastv1beta1.ClusterSpec{
			Endpoint: "https://prod.example.test", Provider: cellcastv1beta1.ProviderGeneric,
			TrustConfigRef: cellcastv1beta1.TrustConfigReference{Name: "cell-trust"},
		},
	}
	hub := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(append([]client.Object{trust, cell}, objs...)...).
		WithStatusSubresource(&cellcastv1beta1.CredentialGrant{}).Build()

	e := &env{hub: hub, spoke: k8sfake.NewClientset(), trail: &trail{}, now: time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)}
	e.spoke.PrependReactor("create", "serviceaccounts", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "token" {
			return false, nil, nil
		}
		ca := a.(k8stesting.CreateActionImpl)
		if _, err := e.spoke.Tracker().Get(corev1.SchemeGroupVersion.WithResource("serviceaccounts"), a.GetNamespace(), ca.Name); err != nil {
			return true, nil, err
		}
		req := ca.Object.(*authenticationv1.TokenRequest)
		return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{
			Token:               "token-for-" + ca.Name,
			ExpirationTimestamp: metav1.NewTime(e.clock().Add(time.Duration(*req.Spec.ExpirationSeconds) * time.Second)),
		}}, nil
	})

	connect := func(context.Context, *cellcastv1beta1.Cluster, *cellcastv1beta1.TrustConfig) (kubernetes.Interface, error) {
		return e.spoke, nil
	}
	a := audit.New(slog.New(slog.NewJSONHandler(e.trail, nil)))
	e.svc = New(hub, hub, connect, a, Config{Namespace: testNS, TokenCeiling: time.Hour, Retention: time.Hour},
		slog.New(slog.NewTextHandler(io.Discard, nil)), WithClock(e.clock))
	return e
}

func (e *env) request(t *testing.T, id *identity.Identity, body string) (*cellcastv1beta1.CredentialGrant, error) {
	t.Helper()
	p, err := ParseRequest(strings.NewReader(body))
	if err != nil {
		t.Fatalf("ParseRequest() = %v", err)
	}
	return e.svc.Request(t.Context(), Caller{ID: id, RequestID: "req"}, p)
}

func reasonOf(t *testing.T, err error) refusal.Reason {
	t.Helper()
	var ge *Error
	if !errors.As(err, &ge) {
		t.Fatalf("error %v is not a refusal", err)
	}
	return ge.Reason
}

func (e *env) role(t *testing.T, g string) *rbacv1.Role {
	t.Helper()
	r, err := e.spoke.RbacV1().Roles(targetNS).Get(t.Context(), accountName(g), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("role for %s: %v", g, err)
	}
	return r
}

func (e *env) accountExists(t *testing.T, g string) bool {
	t.Helper()
	_, err := e.spoke.CoreV1().ServiceAccounts(grantNS).Get(t.Context(), accountName(g), metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestDenyByDefault(t *testing.T) {
	e := newEnv(t, &cellcastv1beta1.AgentPolicy{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: testNS},
		Spec: cellcastv1beta1.AgentPolicySpec{
			Subjects:       []cellcastv1beta1.SubjectSelector{{Issuer: agentIss, Subject: "someone-else"}},
			PermittedCells: metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
			Namespaces:     []string{targetNS},
			Rules:          []cellcastv1beta1.AgentRule{{ResourceRule: rule("", "pods", "get"), Approval: cellcastv1beta1.GrantApprovalAuto}},
		}})
	_, err := e.request(t, agent, readBody)
	if got := reasonOf(t, err); got != refusal.GrantNotPermitted {
		t.Fatalf("reason = %s, want GrantNotPermitted", got)
	}
	if rec := e.trail.last(t, "grant-request"); rec["outcome"] != "refused" {
		t.Errorf("refusal not audited: %v", rec)
	}
	if acts := e.spoke.Actions(); len(acts) != 0 {
		t.Errorf("a refused request reached the cell: %v", acts)
	}
}

func TestOutsideThePolicyIsRefused(t *testing.T) {
	for name, body := range map[string]string{
		"namespace":    strings.Replace(readBody, `"payments"`, `"kube-system"`, 1),
		"unregistered": strings.Replace(readBody, testCell, "nowhere", 1),
		"verb":         strings.Replace(readBody, `"list"`, `"delete"`, 1),
		"resource":     strings.Replace(readBody, `"pods/log"`, `"configmaps"`, 1),
		"group":        strings.Replace(readBody, `[""]`, `["batch"]`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			_, err := e.request(t, agent, body)
			if got := reasonOf(t, err); got != refusal.GrantNotPermitted {
				t.Fatalf("reason = %s, want GrantNotPermitted", got)
			}
		})
	}
}

func TestACellThatHasNotOptedInIsRefused(t *testing.T) {
	e := newEnv(t)
	var trust cellcastv1beta1.TrustConfig
	if err := e.hub.Get(t.Context(), client.ObjectKey{Namespace: testNS, Name: "cell-trust"}, &trust); err != nil {
		t.Fatal(err)
	}
	trust.Spec.Kubernetes.Grants = nil
	if err := e.hub.Update(t.Context(), &trust); err != nil {
		t.Fatal(err)
	}
	_, err := e.request(t, agent, readBody)
	if got := reasonOf(t, err); got != refusal.GrantNotPermitted {
		t.Fatalf("reason = %s, want GrantNotPermitted", got)
	}
}

func TestAReadIsIssuedAtOnceWithExactlyItsRules(t *testing.T) {
	e := newEnv(t)
	g, err := e.request(t, agent, readBody)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status.Phase != cellcastv1beta1.GrantIssued {
		t.Fatalf("phase = %s, want Issued", g.Status.Phase)
	}
	if got := g.Status.ExpiresAt.Sub(e.clock()); got != 30*time.Minute {
		t.Errorf("lifetime = %s, want the policy default 30m", got)
	}
	r := e.role(t, g.Name)
	if len(r.Rules) != 1 || strings.Join(r.Rules[0].Verbs, ",") != "get,list" ||
		strings.Join(r.Rules[0].Resources, ",") != "pods,pods/log" {
		t.Errorf("role rules = %+v, want exactly the request", r.Rules)
	}
	b, err := e.spoke.RbacV1().RoleBindings(targetNS).Get(t.Context(), accountName(g.Name), metav1.GetOptions{})
	if err != nil || b.Subjects[0].Namespace != grantNS || b.RoleRef.Name != accountName(g.Name) {
		t.Fatalf("binding = %+v, %v", b, err)
	}
	if !e.accountExists(t, g.Name) {
		t.Fatal("no account was created")
	}
	if rec := e.trail.last(t, "grant-request"); rec["outcome"] != "granted" {
		t.Errorf("request record = %v", rec)
	}
}

func TestAWriteWaitsAndOnlyAnotherApproverCanIssueIt(t *testing.T) {
	e := newEnv(t)
	g, err := e.request(t, agent, writeBody)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status.Phase != cellcastv1beta1.GrantPending || !g.Spec.NeedsApproval {
		t.Fatalf("phase = %s, want Pending", g.Status.Phase)
	}
	if e.accountExists(t, g.Name) {
		t.Fatal("a pending grant created an account")
	}
	if _, err := e.svc.Credential(t.Context(), Caller{ID: agent}, g.Name); reasonOf(t, err) != refusal.GrantNotIssued {
		t.Fatal("a pending grant yielded a credential")
	}

	_, err = e.svc.Decide(t.Context(), Caller{ID: agent}, g.Name, cellcastv1beta1.GrantApprove, "api")
	if got := reasonOf(t, err); got != refusal.SelfApproval {
		t.Fatalf("self-approval reason = %s, want SelfApproval", got)
	}
	_, err = e.svc.Decide(t.Context(), Caller{ID: eve}, g.Name, cellcastv1beta1.GrantApprove, "api")
	if got := reasonOf(t, err); got != refusal.NotAnApprover {
		t.Fatalf("stranger reason = %s, want NotAnApprover", got)
	}

	e.advance(time.Minute)
	g, err = e.svc.Decide(t.Context(), Caller{ID: alice}, g.Name, cellcastv1beta1.GrantApprove, "api")
	if err != nil {
		t.Fatal(err)
	}
	if g.Status.Phase != cellcastv1beta1.GrantIssued || len(g.Status.Decisions) != 1 || g.Status.Decisions[0].Approver.Subject != "alice" {
		t.Fatalf("after approval = %+v", g.Status)
	}
	if got := g.Status.ExpiresAt.Sub(e.clock()); got != 10*time.Minute {
		t.Errorf("lifetime = %s, want the 10m asked for, counted from issue", got)
	}
	if !e.accountExists(t, g.Name) {
		t.Fatal("approval created no account")
	}

	_, err = e.svc.Decide(t.Context(), Caller{ID: bob}, g.Name, cellcastv1beta1.GrantDeny, "api")
	if got := reasonOf(t, err); got != refusal.GrantAlreadyDecided {
		t.Fatalf("second decision reason = %s, want GrantAlreadyDecided", got)
	}
	if rec := e.trail.last(t, "grant-decision"); rec["reason"] != "GrantAlreadyDecided" {
		t.Errorf("last decision record = %v", rec)
	}
}

func TestADeniedGrantNeverIssues(t *testing.T) {
	e := newEnv(t)
	g, _ := e.request(t, agent, writeBody)
	if _, err := e.svc.Decide(t.Context(), Caller{ID: bob}, g.Name, cellcastv1beta1.GrantDeny, "api"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Decide(t.Context(), Caller{ID: alice}, g.Name, cellcastv1beta1.GrantApprove, "api"); reasonOf(t, err) != refusal.GrantAlreadyDecided {
		t.Fatal("a denied grant was approved")
	}
	if e.accountExists(t, g.Name) {
		t.Fatal("a denied grant has an account")
	}
}

func TestACredentialIsTheRequestersAndIsCapped(t *testing.T) {
	e := newEnv(t)
	g, _ := e.request(t, agent, readBody)

	if _, err := e.svc.Credential(t.Context(), Caller{ID: alice}, g.Name); reasonOf(t, err) != refusal.GrantNotFound {
		t.Fatal("an approver fetched the agent's credential")
	}

	cred, err := e.svc.Credential(t.Context(), Caller{ID: agent}, g.Name)
	if err != nil {
		t.Fatal(err)
	}
	if cred.Token != "token-for-"+accountName(g.Name) || cred.Namespace != targetNS {
		t.Errorf("credential = %v", cred)
	}
	if !cred.ExpiresAt.Equal(g.Status.ExpiresAt.Time) {
		t.Errorf("credential expires %s, want the grant's %s", cred.ExpiresAt, g.Status.ExpiresAt.Time)
	}
	rec := e.trail.last(t, "grant-credential")
	if rec["token_sha256"] != audit.HashToken(cred.Token) {
		t.Errorf("credential record = %v", rec)
	}
	if strings.Contains(e.trail.raw(), cred.Token) {
		t.Fatal("the audit trail holds the token")
	}

	for range defaultMaxFetches - 1 {
		if _, err := e.svc.Credential(t.Context(), Caller{ID: agent}, g.Name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.svc.Credential(t.Context(), Caller{ID: agent}, g.Name); reasonOf(t, err) != refusal.GrantNotIssued {
		t.Fatal("fetched past the cap")
	}
}

func TestAPolicyNarrowedAfterIssueStopsFetches(t *testing.T) {
	e := newEnv(t)
	g, _ := e.request(t, agent, readBody)
	var p cellcastv1beta1.AgentPolicy
	if err := e.hub.Get(t.Context(), client.ObjectKey{Namespace: testNS, Name: "incident"}, &p); err != nil {
		t.Fatal(err)
	}
	p.Spec.Namespaces = []string{"other"}
	if err := e.hub.Update(t.Context(), &p); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Credential(t.Context(), Caller{ID: agent}, g.Name); reasonOf(t, err) != refusal.GrantNotIssued {
		t.Fatal("a grant the policy no longer admits was fetched")
	}
}

func TestSensitiveRulesNeedThePolicyAndAHuman(t *testing.T) {
	secretBody := strings.Replace(readBody, `"pods","pods/log"],"verbs":["get","list"]`, `"secrets"],"verbs":["get"]`, 1)

	e := newEnv(t)
	g, err := e.request(t, agent, secretBody)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status.Phase != cellcastv1beta1.GrantPending || !g.Spec.Sensitive {
		t.Fatalf("a secret read was not held for approval: %+v", g.Status)
	}

	p := policy()
	p.Spec.AllowSensitive = false
	e = newEnv(t, p)
	_, err = e.request(t, agent, secretBody)
	if got := reasonOf(t, err); got != refusal.GrantForbiddenRule {
		t.Fatalf("reason = %s, want GrantForbiddenRule", got)
	}
}

func TestThePendingCapHolds(t *testing.T) {
	e := newEnv(t)
	for range defaultMaxPending {
		if _, err := e.request(t, agent, writeBody); err != nil {
			t.Fatal(err)
		}
	}
	_, err := e.request(t, agent, writeBody)
	if got := reasonOf(t, err); got != refusal.GrantPendingLimit {
		t.Fatalf("reason = %s, want GrantPendingLimit", got)
	}
	// Reads are not pending, so they are not capped by it.
	if _, err := e.request(t, agent, readBody); err != nil {
		t.Fatal(err)
	}
}

func TestAnApprovalIsCheckedAgainstThePolicyAsItIsNow(t *testing.T) {
	e := newEnv(t)
	g, _ := e.request(t, agent, writeBody)
	var p cellcastv1beta1.AgentPolicy
	if err := e.hub.Get(t.Context(), client.ObjectKey{Namespace: testNS, Name: "incident"}, &p); err != nil {
		t.Fatal(err)
	}
	p.Spec.Rules = p.Spec.Rules[:1]
	if err := e.hub.Update(t.Context(), &p); err != nil {
		t.Fatal(err)
	}
	_, err := e.svc.Decide(t.Context(), Caller{ID: alice}, g.Name, cellcastv1beta1.GrantApprove, "api")
	if got := reasonOf(t, err); got != refusal.GrantNotPermitted {
		t.Fatalf("reason = %s, want GrantNotPermitted", got)
	}
}

func TestAnAgentListedAsItsOwnApproverMakesThePolicyAdmitNothing(t *testing.T) {
	p := policy()
	p.Spec.Approvers = append(p.Spec.Approvers, cellcastv1beta1.ApproverIdentity{Issuer: agentIss, Subject: agentSub})
	e := newEnv(t, p)
	_, err := e.request(t, agent, readBody)
	if got := reasonOf(t, err); got != refusal.GrantNotPermitted {
		t.Fatalf("reason = %s, want GrantNotPermitted", got)
	}
}

func TestTheReaperEndsAGrantAtItsExpiry(t *testing.T) {
	e := newEnv(t)
	g, _ := e.request(t, agent, readBody)

	e.svc.Reap(t.Context())
	if !e.accountExists(t, g.Name) {
		t.Fatal("reaped before expiry")
	}

	e.advance(31 * time.Minute)
	e.svc.Reap(t.Context())
	if e.accountExists(t, g.Name) {
		t.Fatal("account outlived the grant")
	}
	if _, err := e.spoke.RbacV1().RoleBindings(targetNS).Get(t.Context(), accountName(g.Name), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("binding outlived the grant")
	}
	var got cellcastv1beta1.CredentialGrant
	if err := e.hub.Get(t.Context(), client.ObjectKeyFromObject(g), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != cellcastv1beta1.GrantExpired || hasFinalizer(&got) {
		t.Fatalf("after reaping: phase %s, finalizers %v", got.Status.Phase, got.Finalizers)
	}
	e.trail.last(t, "grant-expire")
	if rec := e.trail.last(t, "grant-cleanup"); rec["outcome"] != "granted" {
		t.Errorf("cleanup record = %v", rec)
	}
}

func TestAnUndecidedGrantExpires(t *testing.T) {
	e := newEnv(t)
	g, _ := e.request(t, agent, writeBody)
	e.advance(16 * time.Minute)
	if _, err := e.svc.Decide(t.Context(), Caller{ID: alice}, g.Name, cellcastv1beta1.GrantApprove, "api"); reasonOf(t, err) != refusal.GrantAlreadyDecided {
		t.Fatal("approved after the pending window")
	}
	e.svc.Reap(t.Context())
	var got cellcastv1beta1.CredentialGrant
	if err := e.hub.Get(t.Context(), client.ObjectKeyFromObject(g), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != cellcastv1beta1.GrantExpired {
		t.Fatalf("phase = %s, want Expired", got.Status.Phase)
	}
}

func TestRevokeIsImmediate(t *testing.T) {
	e := newEnv(t)
	g, _ := e.request(t, agent, readBody)
	if _, err := e.svc.Revoke(t.Context(), Caller{ID: eve}, g.Name); reasonOf(t, err) != refusal.GrantNotFound {
		t.Fatal("a stranger revoked a grant")
	}
	if _, err := e.svc.Revoke(t.Context(), Caller{ID: bob}, g.Name); err != nil {
		t.Fatal(err)
	}
	if e.accountExists(t, g.Name) {
		t.Fatal("revoke left the account")
	}
	if _, err := e.svc.Credential(t.Context(), Caller{ID: agent}, g.Name); reasonOf(t, err) != refusal.GrantNotIssued {
		t.Fatal("a revoked grant was fetched")
	}
}

func TestTheSweepRemovesWhatNoRecordNames(t *testing.T) {
	e := newEnv(t)
	g, _ := e.request(t, agent, readBody)
	// The record is lost, finalizer and all, as if deleted by force.
	var got cellcastv1beta1.CredentialGrant
	if err := e.hub.Get(t.Context(), client.ObjectKeyFromObject(g), &got); err != nil {
		t.Fatal(err)
	}
	got.Finalizers = nil
	if err := e.hub.Update(t.Context(), &got); err != nil {
		t.Fatal(err)
	}
	if err := e.hub.Delete(t.Context(), &got); err != nil {
		t.Fatal(err)
	}

	stale := -1
	e.svc.onSweep = func(n int) { stale = n }
	e.svc.Sweep(t.Context())
	if stale != 0 || !e.accountExists(t, g.Name) {
		t.Fatalf("swept a live grant: stale=%d", stale)
	}
	e.advance(31 * time.Minute)
	e.svc.Sweep(t.Context())
	if stale != 1 || e.accountExists(t, g.Name) {
		t.Fatalf("sweep left an expired account: stale=%d", stale)
	}
	if _, err := e.spoke.RbacV1().Roles(targetNS).Get(t.Context(), accountName(g.Name), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatal("sweep left the role")
	}
}

func TestOnlyTheRequesterAndApproversCanSeeAGrant(t *testing.T) {
	e := newEnv(t)
	g, _ := e.request(t, agent, readBody)
	for _, id := range []*identity.Identity{agent, alice} {
		if _, err := e.svc.Get(t.Context(), Caller{ID: id}, g.Name); err != nil {
			t.Errorf("%s cannot see the grant: %v", id.Subject, err)
		}
	}
	if _, err := e.svc.Get(t.Context(), Caller{ID: eve}, g.Name); reasonOf(t, err) != refusal.GrantNotFound {
		t.Error("a stranger can see the grant")
	}
	list, err := e.svc.List(t.Context(), Caller{ID: eve}, "")
	if err != nil || len(list) != 0 {
		t.Errorf("a stranger lists %d grants", len(list))
	}
	if _, err := e.svc.Get(t.Context(), Caller{ID: agent}, "../../etc"); reasonOf(t, err) != refusal.GrantNotFound {
		t.Error("a malformed id was looked up")
	}
}

func TestTokenTTL(t *testing.T) {
	for _, tc := range []struct {
		remaining, ceiling, want time.Duration
	}{
		{2 * time.Minute, time.Hour, 10 * time.Minute},
		{25 * time.Minute, time.Hour, 25 * time.Minute},
		{90 * time.Minute, time.Hour, time.Hour},
		{2 * time.Minute, 0, 10 * time.Minute},
	} {
		got, err := tokenTTL(tc.remaining, tc.ceiling)
		if err != nil || got != tc.want {
			t.Errorf("tokenTTL(%s, %s) = %s, %v; want %s", tc.remaining, tc.ceiling, got, err, tc.want)
		}
	}
	if _, err := tokenTTL(time.Minute, 5*time.Minute); err == nil {
		t.Error("a ceiling below the TokenRequest floor was accepted")
	}
}

func TestConcurrentDecisionsLandExactlyOnce(t *testing.T) {
	for range 20 {
		e := newEnv(t)
		g, _ := e.request(t, agent, writeBody)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, d := range []struct {
			id   *identity.Identity
			kind cellcastv1beta1.GrantDecisionKind
		}{{alice, cellcastv1beta1.GrantApprove}, {bob, cellcastv1beta1.GrantDeny}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = e.svc.Decide(t.Context(), Caller{ID: d.id}, g.Name, d.kind, "api")
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			if err == nil {
				won++
			} else if r := reasonOf(t, err); r != refusal.GrantAlreadyDecided {
				t.Fatalf("loser reason = %s", r)
			}
		}
		var got cellcastv1beta1.CredentialGrant
		if err := e.hub.Get(t.Context(), client.ObjectKeyFromObject(g), &got); err != nil {
			t.Fatal(err)
		}
		if won != 1 || len(got.Status.Decisions) != 1 {
			t.Fatalf("won = %d, decisions = %d", won, len(got.Status.Decisions))
		}
		if (got.Status.Phase == cellcastv1beta1.GrantDenied) == e.accountExists(t, g.Name) {
			t.Fatalf("phase %s disagrees with the cell", got.Status.Phase)
		}
	}
}

func TestTwoApprovalsLeaveTheWinnersObjects(t *testing.T) {
	for range 20 {
		e := newEnv(t)
		g, _ := e.request(t, agent, writeBody)
		var wg sync.WaitGroup
		for _, id := range []*identity.Identity{alice, bob} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = e.svc.Decide(t.Context(), Caller{ID: id}, g.Name, cellcastv1beta1.GrantApprove, "api")
			}()
		}
		wg.Wait()
		if !e.accountExists(t, g.Name) {
			t.Fatal("the losing approval removed the issued grant's account")
		}
		e.role(t, g.Name)
	}
}
