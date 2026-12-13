package broker

import (
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

// TestLiveMintAgainstRealAPIServer mints through a real TokenRequest endpoint
// and then uses the result.
//
// Run it with `just verify-mint`, which builds the cluster and fixtures it
// needs. It is skipped by default because it requires a live cluster, and it
// exists because the fake clients used everywhere else cannot check the two
// things that matter most here: that the API server accepts the lifetime asked
// for, and that the credential which comes back is bounded by the service
// account's RBAC rather than by the hub's.
func TestLiveMintAgainstRealAPIServer(t *testing.T) {
	if os.Getenv("CELLCAST_LIVE") != "1" {
		t.Skip("set CELLCAST_LIVE=1 with a kubeconfig for a throwaway cluster")
	}

	cfg, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		t.Fatalf("loading kubeconfig: %v", err)
	}

	scheme := testScheme(t)
	k8s, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("building client: %v", err)
	}

	// The Cluster is passed in directly (placement would have chosen it), but
	// the TrustConfig is resolved from the API server, so it has to be there.
	trust := testTrust("live-trust")
	if err := k8s.Create(t.Context(), trust); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatalf("creating trust config: %v", err)
	}
	t.Cleanup(func() { _ = k8s.Delete(t.Context(), trust) })

	cluster := testCluster("live-cell", map[string]string{"env": "prod"})
	cluster.Spec.TrustConfigRef.Name = "live-trust"

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	connector := NewSecretConnector(k8s, testNamespace, cfg)
	b := New(k8s, testNamespace, time.Hour, log, NewKubernetesProvider(connector.Connect))

	cred, res, err := b.Mint(t.Context(), cluster, nil, nil, 0, "repo:ethan-kane-ops/cellcast")
	if err != nil {
		t.Fatalf("Mint() = %v, want nil", err)
	}

	t.Logf("granted=%s clamped=%v expires_in=%s",
		res.Granted, res.Clamped, time.Until(cred.ExpiresAt).Round(time.Second))

	if res.Granted != 10*time.Minute {
		t.Errorf("granted %s, want the 10m production default", res.Granted)
	}
	if lifetime := time.Until(cred.ExpiresAt); lifetime < 9*time.Minute || lifetime > 11*time.Minute {
		t.Errorf("token lifetime %s, want about 10m", lifetime.Round(time.Second))
	}

	// The token has to actually work, and has to be the identity that was
	// asked for rather than whatever the hub itself is.
	asCaller := rest.AnonymousClientConfig(cfg)
	asCaller.BearerToken = cred.Token
	cs, err := kubernetes.NewForConfig(asCaller)
	if err != nil {
		t.Fatalf("building a client from the minted token: %v", err)
	}

	who, err := cs.AuthenticationV1().SelfSubjectReviews().Create(t.Context(),
		&authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("the minted token does not authenticate: %v", err)
	}
	if got, want := who.Status.UserInfo.Username, "system:serviceaccount:apps:deployer"; got != want {
		t.Errorf("token authenticates as %q, want %q", got, want)
	}

	// And it has to be bounded by that account's RBAC rather than the hub's.
	for _, tc := range []struct {
		ns    string
		verb  string
		res   string
		allow bool
	}{
		{ns: "apps", verb: "list", res: "pods", allow: true},
		{ns: "kube-system", verb: "list", res: "secrets", allow: false},
	} {
		review, err := cs.AuthorizationV1().SelfSubjectAccessReviews().Create(t.Context(),
			&authorizationv1.SelfSubjectAccessReview{
				Spec: authorizationv1.SelfSubjectAccessReviewSpec{
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Namespace: tc.ns, Verb: tc.verb, Resource: tc.res,
					},
				},
			}, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("access review: %v", err)
		}
		if review.Status.Allowed != tc.allow {
			t.Errorf("%s %s in %s allowed=%v, want %v", tc.verb, tc.res, tc.ns, review.Status.Allowed, tc.allow)
		}
	}
}

// TestLiveMintScopedByPolicy proves ADR-016 against a real API server: two
// policies placing on one cell receive tokens that can do different things,
// and a policy naming an account the cell does not list gets nothing, although
// the account exists and the hub's own identity could mint for it.
//
// The policies are created and read back so that mintAs is what the API server
// stored, not a value that only ever existed in this test. `just verify-mint`
// creates the accounts and their RBAC.
func TestLiveMintScopedByPolicy(t *testing.T) {
	if os.Getenv("CELLCAST_LIVE") != "1" {
		t.Skip("set CELLCAST_LIVE=1 with a kubeconfig for a throwaway cluster")
	}

	cfg, err := clientcmd.BuildConfigFromFlags("", os.Getenv("KUBECONFIG"))
	if err != nil {
		t.Fatalf("loading kubeconfig: %v", err)
	}
	k8s, err := client.New(cfg, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatalf("building client: %v", err)
	}

	trust := testTrust("live-scoped-trust")
	trust.Spec.Kubernetes.AllowedServiceAccounts = []cellcastv1beta1.ServiceAccountReference{
		{Namespace: "apps", Name: "config-reader"},
	}
	create := func(obj client.Object) {
		t.Helper()
		if err := k8s.Create(t.Context(), obj); err != nil && !apierrors.IsAlreadyExists(err) {
			t.Fatalf("creating %s: %v", obj.GetName(), err)
		}
		t.Cleanup(func() { _ = k8s.Delete(t.Context(), obj) })
	}
	create(trust)

	policy := func(name string, mintAs *cellcastv1beta1.ServiceAccountReference) *cellcastv1beta1.PlacementPolicy {
		t.Helper()
		p := &cellcastv1beta1.PlacementPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			Spec: cellcastv1beta1.PlacementPolicySpec{
				Subjects:       []cellcastv1beta1.SubjectSelector{{Issuer: "https://token.actions.githubusercontent.com"}},
				PermittedCells: metav1.LabelSelector{MatchLabels: map[string]string{"env": "prod"}},
			},
		}
		if mintAs != nil {
			p.Spec.MintAs = &cellcastv1beta1.MintIdentity{ServiceAccount: *mintAs}
		}
		create(p)
		var stored cellcastv1beta1.PlacementPolicy
		if err := k8s.Get(t.Context(), client.ObjectKeyFromObject(p), &stored); err != nil {
			t.Fatalf("reading policy %s back: %v", name, err)
		}
		return &stored
	}

	cluster := testCluster("live-cell", map[string]string{"env": "prod"})
	cluster.Spec.TrustConfigRef.Name = "live-scoped-trust"

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	connector := NewSecretConnector(k8s, testNamespace, cfg)
	b := New(k8s, testNamespace, time.Hour, log, NewKubernetesProvider(connector.Connect))

	for _, tc := range []struct {
		policy *cellcastv1beta1.PlacementPolicy
		user   string
		allow  map[string]bool
	}{
		{
			policy: policy("live-deployers", nil),
			user:   "system:serviceaccount:apps:deployer",
			allow:  map[string]bool{"pods": true, "configmaps": false},
		},
		{
			policy: policy("live-config-readers", &cellcastv1beta1.ServiceAccountReference{Namespace: "apps", Name: "config-reader"}),
			user:   "system:serviceaccount:apps:config-reader",
			allow:  map[string]bool{"pods": false, "configmaps": true},
		},
	} {
		t.Run(tc.policy.Name, func(t *testing.T) {
			cred, _, err := b.Mint(t.Context(), cluster, nil, tc.policy.Spec.MintAsServiceAccount(), 0, "repo:ethan-kane-ops/cellcast")
			if err != nil {
				t.Fatalf("Mint() = %v, want nil", err)
			}

			asCaller := rest.AnonymousClientConfig(cfg)
			asCaller.BearerToken = cred.Token
			cs, err := kubernetes.NewForConfig(asCaller)
			if err != nil {
				t.Fatalf("building a client from the minted token: %v", err)
			}
			who, err := cs.AuthenticationV1().SelfSubjectReviews().Create(t.Context(),
				&authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("the minted token does not authenticate: %v", err)
			}
			if got := who.Status.UserInfo.Username; got != tc.user {
				t.Errorf("token authenticates as %q, want %q", got, tc.user)
			}

			for res, allow := range tc.allow {
				review, err := cs.AuthorizationV1().SelfSubjectAccessReviews().Create(t.Context(),
					&authorizationv1.SelfSubjectAccessReview{
						Spec: authorizationv1.SelfSubjectAccessReviewSpec{
							ResourceAttributes: &authorizationv1.ResourceAttributes{
								Namespace: "apps", Verb: "list", Resource: res,
							},
						},
					}, metav1.CreateOptions{})
				if err != nil {
					t.Fatalf("access review: %v", err)
				}
				t.Logf("%s: list %s in apps allowed=%v", tc.user, res, review.Status.Allowed)
				if review.Status.Allowed != allow {
					t.Errorf("list %s in apps allowed=%v, want %v", res, review.Status.Allowed, allow)
				}
			}
		})
	}

	// apps/unlisted exists and has RBAC of its own, and the hub's in-cluster
	// identity can mint for any account here. Only the allow-list refuses it.
	unlisted := policy("live-unlisted", &cellcastv1beta1.ServiceAccountReference{Namespace: "apps", Name: "unlisted"})
	cred, _, err := b.Mint(t.Context(), cluster, nil, unlisted.Spec.MintAsServiceAccount(), 0, "repo:ethan-kane-ops/cellcast")
	if !errors.Is(err, ErrServiceAccountNotPermitted) || cred != nil {
		t.Fatalf("Mint() for an unlisted account = %v, %v; want no credential and ErrServiceAccountNotPermitted", cred, err)
	}
}
