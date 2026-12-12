package placement

import (
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

// trusted is a cell whose TrustConfig, named after the cell, lists allowed.
func trusted(name string, labels map[string]string, allowed ...cellcastv1beta1.ServiceAccountReference) (*cellcastv1beta1.Cluster, *cellcastv1beta1.TrustConfig) {
	cl := cell(name, cellcastv1beta1.ClusterStateLive, labels)
	cl.Spec.TrustConfigRef.Name = name + "-trust"
	return cl, &cellcastv1beta1.TrustConfig{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-trust", Namespace: testNamespace},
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

var readerSA = cellcastv1beta1.ServiceAccountReference{Namespace: "apps", Name: "reader"}

func mintingAs(p *cellcastv1beta1.PlacementPolicy, sa cellcastv1beta1.ServiceAccountReference) *cellcastv1beta1.PlacementPolicy {
	p.Spec.MintAs = &cellcastv1beta1.MintIdentity{ServiceAccount: sa}
	return p
}

// TestAPolicyNamingAnUnlistedServiceAccountIsRefused is ADR-016's fail-closed
// rule. The cell is permitted, live and reporting, and is still refused,
// because minting there would hand out an identity its owner never listed.
func TestAPolicyNamingAnUnlistedServiceAccountIsRefused(t *testing.T) {
	cl, trust := trusted("prod-euw1", map[string]string{"env": "prd"})
	engine := newEngine(t, loaded(t, map[string]float64{"prod-euw1": 0.1}),
		cl, trust,
		mintingAs(policy("prod", []cellcastv1beta1.SubjectSelector{subject(nil)}, map[string]string{"env": "prd"}), readerSA),
	)

	_, err := engine.Place(t.Context(), caller(nil), Request{Workload: "api"})
	if !errors.Is(err, ErrServiceAccountNotPermitted) {
		t.Fatalf("Place() = %v, want ErrServiceAccountNotPermitted", err)
	}

	var refused *RefusedError
	if !errors.As(err, &refused) || refused.Policy != "prod" {
		t.Fatalf("Place() = %v, want a *RefusedError naming policy prod", err)
	}
	if len(refused.Candidates) != 1 || refused.Candidates[0].Stage != StageServiceAccount {
		t.Fatalf("Candidates = %+v, want prod-euw1 refused at the %s stage", refused.Candidates, StageServiceAccount)
	}
	// The reason reaches the caller through --explain, and a PlacementPolicy
	// is not the caller's to read. The account name goes to the policy's
	// status and the operator's log instead.
	if r := refused.Candidates[0].Reason; strings.Contains(r, "reader") || strings.Contains(r, "apps") {
		t.Errorf("reason %q names the account; it is shown to the caller", r)
	}
}

// TestACellThatDoesNotListTheAccountIsFilteredOut checks the refusal is per
// cell. The cell that does not list the account is the emptier one, so a
// check that ran after scoring, or not at all, would choose it.
func TestACellThatDoesNotListTheAccountIsFilteredOut(t *testing.T) {
	listing, listingTrust := trusted("prod-euw1", map[string]string{"env": "prd"}, readerSA)
	other, otherTrust := trusted("prod-euw2", map[string]string{"env": "prd"})
	engine := newEngine(t, loaded(t, map[string]float64{"prod-euw1": 0.8, "prod-euw2": 0.1}),
		listing, listingTrust, other, otherTrust,
		mintingAs(policy("prod", []cellcastv1beta1.SubjectSelector{subject(nil)}, map[string]string{"env": "prd"}), readerSA),
	)

	d, err := engine.Place(t.Context(), caller(nil), Request{Workload: "api"})
	if err != nil {
		t.Fatalf("Place() = %v, want a placement", err)
	}
	if d.Cell != "prod-euw1" {
		t.Fatalf("placed on %s, want prod-euw1, the only cell listing apps/reader", d.Cell)
	}
	if got := candidateFor(t, d, "prod-euw2"); got.Admitted || got.Stage != StageServiceAccount || got.Utilisation != 0 {
		t.Errorf("prod-euw2 = %+v, want refused at the %s stage and never scored", got, StageServiceAccount)
	}
	if d.MintAs == nil || *d.MintAs != readerSA {
		t.Errorf("decision MintAs = %+v, want apps/reader carried to the broker", d.MintAs)
	}
}

// TestServiceAccountIsCheckedAfterPermission keeps the permission stage first:
// a cell outside the selector is refused there, whatever its trust
// configuration says, so its TrustConfig is never consulted for this caller.
func TestServiceAccountIsCheckedAfterPermission(t *testing.T) {
	devCell, devTrust := trusted("dev-euw1", map[string]string{"env": "dev"})
	prodCell, prodTrust := trusted("prod-euw1", map[string]string{"env": "prd"}, readerSA)
	engine := newEngine(t, loaded(t, map[string]float64{"prod-euw1": 0.1, "dev-euw1": 0.1}),
		devCell, devTrust, prodCell, prodTrust,
		mintingAs(policy("prod", []cellcastv1beta1.SubjectSelector{subject(nil)}, map[string]string{"env": "prd"}), readerSA),
	)

	d, err := engine.Place(t.Context(), caller(nil), Request{Workload: "api"})
	if err != nil {
		t.Fatalf("Place() = %v, want a placement", err)
	}
	if got := candidateFor(t, d, "dev-euw1").Stage; got != StagePermission {
		t.Errorf("dev-euw1 refused at %q, want %q", got, StagePermission)
	}
}

func TestServiceAccountStageRefusesWhatCannotBeChecked(t *testing.T) {
	missing := cell("prod-euw1", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "prd"})
	missing.Spec.TrustConfigRef.Name = "nowhere"

	aws, awsTrust := trusted("prod-euw2", map[string]string{"env": "prd"}, readerSA)
	awsTrust.Spec.Provider = cellcastv1beta1.TrustProviderAWS
	awsTrust.Spec.Kubernetes = nil

	for _, tt := range []struct {
		name string
		objs []client.Object
	}{
		{name: "the cell's TrustConfig does not exist", objs: []client.Object{missing}},
		{name: "the cell's TrustConfig mints no service accounts", objs: []client.Object{aws, awsTrust}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			objs := append(tt.objs, mintingAs(
				policy("prod", []cellcastv1beta1.SubjectSelector{subject(nil)}, map[string]string{"env": "prd"}), readerSA))
			engine := newEngine(t, loaded(t, map[string]float64{"prod-euw1": 0.1, "prod-euw2": 0.1}), objs...)

			_, err := engine.Place(t.Context(), caller(nil), Request{Workload: "api"})
			if !errors.Is(err, ErrServiceAccountNotPermitted) {
				t.Fatalf("Place() = %v, want ErrServiceAccountNotPermitted", err)
			}
		})
	}
}

// TestAPolicyNamingNoAccountNeverReadsTrustConfig pins "keeps today's
// behaviour exactly". The cell names a TrustConfig that does not exist, which
// placement has never looked at; only the broker finds that out.
func TestAPolicyNamingNoAccountNeverReadsTrustConfig(t *testing.T) {
	missing := cell("prod-euw1", cellcastv1beta1.ClusterStateLive, map[string]string{"env": "prd"})
	missing.Spec.TrustConfigRef.Name = "nowhere"
	engine := newEngine(t, loaded(t, map[string]float64{"prod-euw1": 0.1}),
		missing,
		policy("prod", []cellcastv1beta1.SubjectSelector{subject(nil)}, map[string]string{"env": "prd"}),
	)

	d, err := engine.Place(t.Context(), caller(nil), Request{Workload: "api"})
	if err != nil {
		t.Fatalf("Place() = %v, want a placement", err)
	}
	if d.Cell != "prod-euw1" || d.MintAs != nil {
		t.Errorf("decision = %s mintAs=%v, want prod-euw1 and no account", d.Cell, d.MintAs)
	}
}

// TestAServiceAccountRefusalDoesNotHideAnEligibilityOne: a cell that lists the
// account but is draining will take placements again on its own, so the
// refusal is the retryable one rather than the authorization one.
func TestAServiceAccountRefusalDoesNotHideAnEligibilityOne(t *testing.T) {
	unlisted, unlistedTrust := trusted("prod-euw1", map[string]string{"env": "prd"})
	draining, drainingTrust := trusted("prod-euw2", map[string]string{"env": "prd"}, readerSA)
	draining.Spec.State = cellcastv1beta1.ClusterStateDraining
	engine := newEngine(t, loaded(t, map[string]float64{"prod-euw1": 0.1, "prod-euw2": 0.1}),
		unlisted, unlistedTrust, draining, drainingTrust,
		mintingAs(policy("prod", []cellcastv1beta1.SubjectSelector{subject(nil)}, map[string]string{"env": "prd"}), readerSA),
	)

	_, err := engine.Place(t.Context(), caller(nil), Request{Workload: "api"})
	if !errors.Is(err, ErrNoEligibleCells) {
		t.Fatalf("Place() = %v, want ErrNoEligibleCells", err)
	}
}
