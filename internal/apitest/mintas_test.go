package apitest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

func trustListing(ns, name string, allowed ...cellcastv1beta1.ServiceAccountReference) *cellcastv1beta1.TrustConfig {
	return &cellcastv1beta1.TrustConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: cellcastv1beta1.TrustConfigSpec{
			Provider:         cellcastv1beta1.TrustProviderKubernetes,
			CredentialSource: cellcastv1beta1.CredentialSource{InCluster: true},
			Kubernetes: &cellcastv1beta1.KubernetesTrust{
				ServiceAccountName:     "deployer",
				Namespace:              "apps",
				AllowedServiceAccounts: allowed,
			},
		},
	}
}

// TestTheServiceAccountAllowListSchema pins the markers on the two new fields:
// an allow-list entry is keyed on namespace and name together, so listing one
// twice is refused rather than merged, and neither half may be empty, because
// an empty namespace on a policy would match nothing and fail only at deploy.
func TestTheServiceAccountAllowListSchema(t *testing.T) {
	c := newClient(t)
	ns := newNamespace(t, c)
	ctx := context.Background()

	reader := cellcastv1beta1.ServiceAccountReference{Namespace: "apps", Name: "reader"}

	if err := c.Create(ctx, trustListing(ns, "listed", reader,
		cellcastv1beta1.ServiceAccountReference{Namespace: "batch", Name: "reader"})); err != nil {
		t.Fatalf("the API server refused one name listed in two namespaces: %v", err)
	}

	refusedTrust := map[string]*cellcastv1beta1.TrustConfig{
		"the same account listed twice": trustListing(ns, "twice", reader, reader),
		"an entry with no name":         trustListing(ns, "noname", cellcastv1beta1.ServiceAccountReference{Namespace: "apps"}),
	}
	for name, obj := range refusedTrust {
		t.Run(name, func(t *testing.T) {
			if err := c.Create(ctx, obj); err == nil {
				t.Fatalf("the API server accepted %s", name)
			}
		})
	}

	policy := func(name string, sa cellcastv1beta1.ServiceAccountReference) *cellcastv1beta1.PlacementPolicy {
		return &cellcastv1beta1.PlacementPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: cellcastv1beta1.PlacementPolicySpec{
				Subjects:       []cellcastv1beta1.SubjectSelector{{Issuer: envtestIssuer}},
				PermittedCells: metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
				MintAs:         &cellcastv1beta1.MintIdentity{ServiceAccount: sa},
			},
		}
	}
	if err := c.Create(ctx, policy("named", reader)); err != nil {
		t.Fatalf("the API server refused a policy naming a service account: %v", err)
	}
	if err := c.Create(ctx, policy("no-namespace", cellcastv1beta1.ServiceAccountReference{Name: "reader"})); err == nil {
		t.Fatal("the API server accepted a policy naming a service account with no namespace")
	}
}

// TestAPolicyServiceAccountConditionFollowsTheTrustConfig is the wiring the
// unit tests cannot show: editing a TrustConfig's allow-list, with neither the
// policy nor the cell touched, re-reports every policy in the namespace.
// Reasons are asserted as literals because an operator reads them out of
// `kubectl get placementpolicy -o yaml`.
func TestAPolicyServiceAccountConditionFollowsTheTrustConfig(t *testing.T) {
	c := newClient(t)
	ns := newNamespace(t, c)
	startManager(t, ns, nil)
	ctx := context.Background()

	reader := cellcastv1beta1.ServiceAccountReference{Namespace: "apps", Name: "reader"}

	if err := c.Create(ctx, trustListing(ns, "shared-trust")); err != nil {
		t.Fatalf("creating the trust config: %v", err)
	}
	cl := validCluster(ns, "prod-euw1")
	cl.Labels = map[string]string{"env": "prod"}
	if err := c.Create(ctx, cl); err != nil {
		t.Fatalf("creating the cell: %v", err)
	}
	pol := &cellcastv1beta1.PlacementPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "readers", Namespace: ns},
		Spec: cellcastv1beta1.PlacementPolicySpec{
			Subjects:       []cellcastv1beta1.SubjectSelector{{Issuer: envtestIssuer}},
			PermittedCells: metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
			MintAs:         &cellcastv1beta1.MintIdentity{ServiceAccount: reader},
		},
	}
	if err := c.Create(ctx, pol); err != nil {
		t.Fatalf("creating the policy: %v", err)
	}

	await := func(t *testing.T, wantStatus metav1.ConditionStatus, wantReason string, wantInMessage ...string) {
		t.Helper()
		eventually(t, 20*time.Second, "ServiceAccountPermitted="+string(wantStatus)+"/"+wantReason, func() error {
			var got cellcastv1beta1.PlacementPolicy
			if err := c.Get(ctx, client.ObjectKeyFromObject(pol), &got); err != nil {
				return err
			}
			cond := meta.FindStatusCondition(got.Status.Conditions, "ServiceAccountPermitted")
			if cond == nil {
				return fmt.Errorf("no ServiceAccountPermitted condition")
			}
			if cond.Status != wantStatus || cond.Reason != wantReason {
				return fmt.Errorf("ServiceAccountPermitted = %s/%s, want %s/%s", cond.Status, cond.Reason, wantStatus, wantReason)
			}
			for _, want := range wantInMessage {
				if !strings.Contains(cond.Message, want) {
					return fmt.Errorf("message %q does not name %q", cond.Message, want)
				}
			}
			return nil
		})
	}

	t.Run("a cell that does not list the account is named", func(t *testing.T) {
		await(t, metav1.ConditionFalse, "ServiceAccountNotListed", "prod-euw1", "apps/reader")
	})

	t.Run("listing it in the TrustConfig clears the condition", func(t *testing.T) {
		var trust cellcastv1beta1.TrustConfig
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "shared-trust"}, &trust); err != nil {
			t.Fatalf("reading the trust config: %v", err)
		}
		trust.Spec.Kubernetes.AllowedServiceAccounts = []cellcastv1beta1.ServiceAccountReference{reader}
		if err := c.Update(ctx, &trust); err != nil {
			t.Fatalf("updating the trust config: %v", err)
		}
		await(t, metav1.ConditionTrue, "ServiceAccountListed")
	})
}
