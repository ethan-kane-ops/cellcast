package apitest

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

func agentRule(verbs string, approval cellcastv1beta1.GrantApproval) cellcastv1beta1.AgentRule {
	r := cellcastv1beta1.AgentRule{
		ResourceRule: cellcastv1beta1.ResourceRule{APIGroups: []string{""}, Resources: []string{"pods"}},
		Approval:     approval,
	}
	for _, v := range strings.Split(verbs, ",") {
		r.Verbs = append(r.Verbs, cellcastv1beta1.GrantVerb(v))
	}
	return r
}

func agentPolicy(ns, name string, rules ...cellcastv1beta1.AgentRule) *cellcastv1beta1.AgentPolicy {
	return &cellcastv1beta1.AgentPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: cellcastv1beta1.AgentPolicySpec{
			Subjects:       []cellcastv1beta1.SubjectSelector{{Issuer: envtestIssuer, Subject: "agent"}},
			PermittedCells: metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
			Namespaces:     []string{"payments"},
			Rules:          rules,
			Approvers:      []cellcastv1beta1.ApproverIdentity{{Issuer: envtestIssuer, Subject: "alice"}},
		},
	}
}

// TestAgentPolicySchemaRefusesWhatADecisionCannotUndo pins the CEL rules
// that make an unsafe policy unwritable, not merely refused at request time:
// a write that needs nobody's approval, and a verb outside the set the hub
// can ever grant.
func TestAgentPolicySchemaRefusesWhatADecisionCannotUndo(t *testing.T) {
	c := newClient(t)
	ns := newNamespace(t, c)
	ctx := context.Background()

	ok := agentPolicy(ns, "ok",
		agentRule("get,list,watch", cellcastv1beta1.GrantApprovalAuto),
		agentRule("delete", cellcastv1beta1.GrantApprovalRequired))
	if err := c.Create(ctx, ok); err != nil {
		t.Fatalf("the API server refused a valid policy: %v", err)
	}
	if ok.Spec.MaxTTL == nil || ok.Spec.MaxTTL.Duration != 30*time.Minute {
		t.Errorf("maxTTL default = %v, want 30m", ok.Spec.MaxTTL)
	}

	noApprovers := agentPolicy(ns, "noapprovers", agentRule("delete", cellcastv1beta1.GrantApprovalRequired))
	noApprovers.Spec.Approvers = nil
	readsOnly := agentPolicy(ns, "readsonly", agentRule("get", cellcastv1beta1.GrantApprovalAuto))
	readsOnly.Spec.Approvers = nil

	for name, obj := range map[string]*cellcastv1beta1.AgentPolicy{
		"an auto write":               agentPolicy(ns, "autowrite", agentRule("get,patch", cellcastv1beta1.GrantApprovalAuto)),
		"escalate":                    agentPolicy(ns, "escalate", agentRule("escalate", cellcastv1beta1.GrantApprovalRequired)),
		"a wildcard verb":             agentPolicy(ns, "wildcard", agentRule("*", cellcastv1beta1.GrantApprovalRequired)),
		"approval with nobody to ask": noApprovers,
		"no rules":                    agentPolicy(ns, "norules"),
	} {
		t.Run(name, func(t *testing.T) {
			if err := c.Create(ctx, obj); err == nil {
				t.Fatalf("the API server accepted %s", name)
			}
		})
	}
	if err := c.Create(ctx, readsOnly); err != nil {
		t.Errorf("the API server refused an auto-read policy with no approvers: %v", err)
	}
}

// TestACredentialGrantSpecIsImmutable is what makes an approval mean what the
// approver saw: nothing can widen a grant between the decision and the issue.
func TestACredentialGrantSpecIsImmutable(t *testing.T) {
	c := newClient(t)
	ns := newNamespace(t, c)
	ctx := context.Background()

	g := &cellcastv1beta1.CredentialGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "g-abcdefghijklmnopqrst", Namespace: ns},
		Spec: cellcastv1beta1.CredentialGrantSpec{
			Requester: cellcastv1beta1.ApproverIdentity{Issuer: envtestIssuer, Subject: "agent"},
			Policy:    "ok", Cell: "prod-eu-1", Namespace: "payments",
			Rules: []cellcastv1beta1.ResourceRule{{APIGroups: []string{""}, Resources: []string{"pods"},
				Verbs: []cellcastv1beta1.GrantVerb{"get"}}},
			TTL: metav1.Duration{Duration: 10 * time.Minute},
		},
	}
	if err := c.Create(ctx, g); err != nil {
		t.Fatalf("the API server refused a grant: %v", err)
	}
	g.Spec.Rules[0].Verbs = append(g.Spec.Rules[0].Verbs, "delete")
	if err := c.Update(ctx, g); err == nil {
		t.Fatal("the API server let a grant's rules change")
	}

	var got cellcastv1beta1.CredentialGrant
	if err := c.Get(ctx, client.ObjectKeyFromObject(g), &got); err != nil {
		t.Fatal(err)
	}
	got.Status.Phase = cellcastv1beta1.GrantPending
	if err := c.Status().Update(ctx, &got); err != nil {
		t.Fatalf("the status subresource refused a phase: %v", err)
	}
	got.Status.Phase = "Approved"
	if err := c.Status().Update(ctx, &got); err == nil {
		t.Fatal("the API server accepted an unknown phase")
	}
}

// TestGrantTrustIsOptInAndNamed pins the TrustConfig addition: absent means a
// cell takes no agent grants, and present it must name a namespace.
func TestGrantTrustIsOptInAndNamed(t *testing.T) {
	c := newClient(t)
	ns := newNamespace(t, c)
	ctx := context.Background()

	with := trustListing(ns, "with-grants")
	with.Spec.Kubernetes.Grants = &cellcastv1beta1.GrantTrust{Namespace: "cellcast-grants"}
	if err := c.Create(ctx, with); err != nil {
		t.Fatalf("the API server refused a grants namespace: %v", err)
	}
	bad := trustListing(ns, "bad-grants")
	bad.Spec.Kubernetes.Grants = &cellcastv1beta1.GrantTrust{Namespace: "Not_A_Namespace"}
	if err := c.Create(ctx, bad); err == nil {
		t.Fatal("the API server accepted an invalid grants namespace")
	}
}
