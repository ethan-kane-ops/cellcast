package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/broker"
	"github.com/ethan-kane-ops/cellcast/internal/hub/grants"
	"github.com/ethan-kane-ops/cellcast/internal/hub/oidc"
	"github.com/ethan-kane-ops/cellcast/internal/refusal"
)

// liveGrants is what `just verify-grants` hands the test: two kind clusters,
// one hosting the hub's registry and issuing the agent's and approver's
// tokens, the other the cell grants are issued in.
type liveGrants struct {
	Issuer          string `json:"issuer"`
	HubKubeconfig   string `json:"hubKubeconfig"`
	HubCA           string `json:"hubCA"`
	AgentToken      string `json:"agentToken"`
	ApproverToken   string `json:"approverToken"`
	SpokeKubeconfig string `json:"spokeKubeconfig"`
	SpokeEndpoint   string `json:"spokeEndpoint"`
	SpokeCA         string `json:"spokeCA"`
}

const (
	liveGrantNS     = "cellcast-grants"
	liveTarget      = "payments"
	liveGrantCell   = "prod-1"
	liveAgentSub    = "system:serviceaccount:agents:incident-bot"
	liveApproverSub = "system:serviceaccount:approvers:alice"
)

// TestLiveGrants is the grant lifecycle against real API servers: real OIDC
// verification of both callers, real RBAC escalation checks when the hub
// writes a Role, and SelfSubjectAccessReview as the judge of what each token
// can do.
func TestLiveGrants(t *testing.T) {
	if os.Getenv("CELLCAST_LIVE") != "1" || os.Getenv("CELLCAST_GRANTS") == "" {
		t.Skip("set CELLCAST_LIVE=1; run this through `just verify-grants`")
	}
	var env liveGrants
	raw, err := os.ReadFile(os.Getenv("CELLCAST_GRANTS"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}

	k8s := registryClient(t, env.HubKubeconfig)
	seedGrants(t, k8s, env)

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	authCfg := oidc.DefaultConfig()
	authCfg.Audience = "cellcast"
	authCfg.Issuers = []oidc.IssuerConfig{{Issuer: env.Issuer, Provider: "generic"}}
	authn, err := oidc.New(t.Context(), authCfg, log,
		oidc.WithHTTPClient(fleetHTTPClient(t, []liveCell{{CAFile: env.HubCA}})))
	if err != nil {
		t.Fatalf("oidc.New() = %v", err)
	}

	connector := broker.NewSecretConnector(k8s, testNamespace, nil)
	svc := grants.New(k8s, k8s, connector.Connect, nil, grants.Config{
		Namespace: testNamespace, TokenCeiling: time.Hour, ReapInterval: 2 * time.Second, SweepEvery: 5,
		Retention: time.Hour,
	}, log)

	addr := freeAddr(t)
	cfg := DefaultConfig()
	cfg.Addr, cfg.ProbeAddr, cfg.Namespace = addr, freeAddr(t), testNamespace
	srv, err := NewServer(cfg, log, WithClusterClient(k8s), WithAuthenticator(authn), WithGrants(svc, 50, 50))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 2)
	go func() { done <- srv.Run(ctx) }()
	go func() { done <- svc.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		for range 2 {
			if err := <-done; err != nil {
				t.Errorf("shutdown: %v", err)
			}
		}
		svc.Wait()
	})
	waitForHub(t, srv)

	hub := "http://" + addr
	agent, approver := readToken(t, env.AgentToken), readToken(t, env.ApproverToken)
	work := t.TempDir()

	var readID string
	t.Run("a read grant is issued at once", func(t *testing.T) {
		out := grantCLI(t, hub, agent, "grant", "request", "--cell", liveGrantCell, "--namespace", liveTarget,
			"--rule", ":pods:get,list", "--reason", "OOM loop on checkout",
			"--kubeconfig", filepath.Join(work, "read.kubeconfig"))
		if !strings.Contains(out, "is Issued") {
			t.Fatalf("request output:\n%s", out)
		}
		readID = grantID(t, out)
		kc := filepath.Join(work, "read.kubeconfig")
		canI(t, kc, true, "list", "pods", "-n", liveTarget)
		canI(t, kc, false, "delete", "pods", "-n", liveTarget)
		canI(t, kc, false, "list", "pods", "-n", "default")
		canI(t, kc, false, "get", "secrets", "-n", liveTarget)
	})

	var writeID string
	t.Run("a write grant waits, refuses self-approval, then is approved", func(t *testing.T) {
		out := grantCLI(t, hub, agent, "grant", "request", "--cell", liveGrantCell, "--namespace", liveTarget,
			"--rule", "apps:deployments/scale:patch", "--ttl", "1m", "--reason", "scale checkout")
		if !strings.Contains(out, "is Pending") {
			t.Fatalf("request output:\n%s", out)
		}
		writeID = grantID(t, out)
		if n := spokeCount(t, env, "serviceaccounts", liveGrantNS, writeID); n != 0 {
			t.Fatal("a pending grant reached the cell")
		}

		code, reason := hubPost(t, hub, agent, "/api/v1/grants/"+writeID+"/approve", "")
		if code != http.StatusForbidden || reason != refusal.SelfApproval {
			t.Fatalf("self-approval = %d %s, want 403 SelfApproval", code, reason)
		}

		out = grantCLI(t, hub, approver, "approve", writeID)
		if !strings.Contains(out, "is Issued") {
			t.Fatalf("approve output:\n%s", out)
		}
		kc := filepath.Join(work, "write.kubeconfig")
		grantCLI(t, hub, agent, "grant", "credential", writeID, "--kubeconfig", kc)
		canI(t, kc, true, "patch", "deployments", "--subresource=scale", "-n", liveTarget)
		canI(t, kc, false, "patch", "deployments", "-n", liveTarget)
		canI(t, kc, false, "delete", "deployments", "-n", liveTarget)
		canI(t, kc, false, "list", "pods", "-n", liveTarget)
	})

	t.Run("a disallowed verb is refused before any approver is asked", func(t *testing.T) {
		before := grantCount(t, k8s)
		body := `{"cell":"` + liveGrantCell + `","namespace":"` + liveTarget + `","rules":[{"apiGroups":[""],"resources":["pods/exec"],"verbs":["create"]}]}`
		code, reason := hubPost(t, hub, agent, "/api/v1/grants", body)
		if code != http.StatusForbidden || reason != refusal.GrantForbiddenRule {
			t.Fatalf("pods/exec = %d %s, want 403 GrantForbiddenRule", code, reason)
		}
		body = strings.Replace(body, `"pods/exec"],"verbs":["create"]`, `"pods"],"verbs":["delete"]`, 1)
		code, reason = hubPost(t, hub, agent, "/api/v1/grants", body)
		if code != http.StatusForbidden || reason != refusal.GrantNotPermitted {
			t.Fatalf("delete pods = %d %s, want 403 GrantNotPermitted", code, reason)
		}
		if after := grantCount(t, k8s); after != before {
			t.Fatalf("a refused request created a grant: %d then %d", before, after)
		}
	})

	t.Run("revoke ends a grant now", func(t *testing.T) {
		grantCLI(t, hub, approver, "grant", "revoke", readID)
		waitFor(t, 30*time.Second, func() bool {
			return spokeCount(t, env, "serviceaccounts", liveGrantNS, readID) == 0
		})
		kc := filepath.Join(work, "read.kubeconfig")
		// The binding goes first, so the access ends at once.
		canI(t, kc, false, "list", "pods", "-n", liveTarget)
		// The account goes last. The API server caches a token it has
		// authenticated for a few seconds, so refusal follows within that.
		waitFor(t, 30*time.Second, func() bool {
			out := kubectl(t, kc, "auth", "can-i", "list", "pods", "-n", liveTarget)
			return strings.Contains(strings.ToLower(out), "unauthorized")
		})
	})

	t.Run("after the TTL the binding and account are gone", func(t *testing.T) {
		waitFor(t, 2*time.Minute, func() bool {
			return spokeCount(t, env, "rolebindings", liveTarget, writeID) == 0 &&
				spokeCount(t, env, "serviceaccounts", liveGrantNS, writeID) == 0
		})
		waitFor(t, 30*time.Second, func() bool {
			out := kubectl(t, filepath.Join(work, "write.kubeconfig"), "auth", "can-i", "patch", "deployments", "--subresource=scale", "-n", liveTarget)
			return strings.Contains(strings.ToLower(out), "unauthorized")
		})
		var g cellcastv1beta1.CredentialGrant
		if err := k8s.Get(t.Context(), client.ObjectKey{Namespace: testNamespace, Name: writeID}, &g); err != nil {
			t.Fatal(err)
		}
		if g.Status.Phase != cellcastv1beta1.GrantExpired || len(g.Finalizers) != 0 {
			t.Errorf("expired grant: phase %s, finalizers %v", g.Status.Phase, g.Finalizers)
		}
	})
}

func seedGrants(t *testing.T, k8s client.Client, env liveGrants) {
	t.Helper()
	ca, err := os.ReadFile(env.SpokeCA)
	if err != nil {
		t.Fatal(err)
	}
	kubeconfig, err := os.ReadFile(filepath.Join(filepath.Dir(env.SpokeKubeconfig), "spoke-hub.kubeconfig"))
	if err != nil {
		t.Fatal(err)
	}
	objs := []client.Object{
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "spoke-credentials", Namespace: testNamespace},
			Data:       map[string][]byte{"kubeconfig": kubeconfig},
		},
		&cellcastv1beta1.TrustConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "spoke", Namespace: testNamespace},
			Spec: cellcastv1beta1.TrustConfigSpec{
				Provider:         cellcastv1beta1.TrustProviderKubernetes,
				CredentialSource: cellcastv1beta1.CredentialSource{SecretRef: &cellcastv1beta1.SecretKeyReference{Name: "spoke-credentials"}},
				Kubernetes: &cellcastv1beta1.KubernetesTrust{
					ServiceAccountName: "deployer", Namespace: "apps",
					Grants: &cellcastv1beta1.GrantTrust{Namespace: liveGrantNS},
				},
			},
		},
		&cellcastv1beta1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: liveGrantCell, Namespace: testNamespace, Labels: map[string]string{"env": "prod"}},
			Spec: cellcastv1beta1.ClusterSpec{
				Endpoint: env.SpokeEndpoint, CABundle: ca, Provider: cellcastv1beta1.ProviderGeneric,
				TrustConfigRef: cellcastv1beta1.TrustConfigReference{Name: "spoke"},
			},
		},
		&cellcastv1beta1.AgentPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "incident", Namespace: testNamespace},
			Spec: cellcastv1beta1.AgentPolicySpec{
				Subjects:       []cellcastv1beta1.SubjectSelector{{Issuer: env.Issuer, Subject: liveAgentSub}},
				PermittedCells: metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
				Namespaces:     []string{liveTarget},
				Rules: []cellcastv1beta1.AgentRule{
					{ResourceRule: cellcastv1beta1.ResourceRule{APIGroups: []string{""}, Resources: []string{"pods", "pods/log"},
						Verbs: []cellcastv1beta1.GrantVerb{"get", "list", "watch"}}, Approval: cellcastv1beta1.GrantApprovalAuto},
					{ResourceRule: cellcastv1beta1.ResourceRule{APIGroups: []string{"apps"}, Resources: []string{"deployments/scale"},
						Verbs: []cellcastv1beta1.GrantVerb{"patch"}}, Approval: cellcastv1beta1.GrantApprovalRequired},
				},
				Approvers: []cellcastv1beta1.ApproverIdentity{{Issuer: env.Issuer, Subject: liveApproverSub}},
			},
		},
	}
	for _, obj := range objs {
		if err := k8s.Create(t.Context(), obj); err != nil {
			t.Fatalf("creating %T %s: %v", obj, obj.GetName(), err)
		}
	}
}

func grantCLI(t *testing.T, hub, token string, args ...string) string {
	t.Helper()
	bin, err := filepath.Abs("../../bin/cellcast")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, append(args, "--hub", hub)...)
	cmd.Env = append(os.Environ(), "CELLCAST_TOKEN="+token)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cellcast %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func grantID(t *testing.T, out string) string {
	t.Helper()
	for _, f := range strings.Fields(out) {
		if strings.HasPrefix(f, "g-") {
			return f
		}
	}
	t.Fatalf("no grant id in:\n%s", out)
	return ""
}

func hubPost(t *testing.T, hub, token, path, body string) (int, refusal.Reason) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, hub+path, bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var r struct {
		Reason refusal.Reason `json:"reason"`
	}
	_ = json.Unmarshal(raw, &r)
	return resp.StatusCode, r.Reason
}

// canI asks the API server, through a SelfSubjectAccessReview made with the
// grant's own token, whether that token can do something.
func canI(t *testing.T, kubeconfig string, want bool, args ...string) {
	t.Helper()
	out := strings.TrimSpace(kubectl(t, kubeconfig, append([]string{"auth", "can-i"}, args...)...))
	if got := out == "yes"; got != want {
		t.Errorf("can-i %s = %q, want %v", strings.Join(args, " "), out, want)
	}
}

func spokeCount(t *testing.T, env liveGrants, kind, ns, grant string) int {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "kubectl", "get", kind, "-n", ns, "-l", "cellcast.io/grant="+grant, "--no-headers", "-o", "name")
	cmd.Env = append(os.Environ(), "KUBECONFIG="+env.SpokeKubeconfig)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("kubectl get %s: %v", kind, err)
	}
	return len(strings.Fields(string(out)))
}

func grantCount(t *testing.T, k8s client.Client) int {
	t.Helper()
	var list cellcastv1beta1.CredentialGrantList
	if err := k8s.List(t.Context(), &list, client.InNamespace(testNamespace)); err != nil {
		t.Fatal(err)
	}
	return len(list.Items)
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatalf("condition not met within %s", timeout)
}
