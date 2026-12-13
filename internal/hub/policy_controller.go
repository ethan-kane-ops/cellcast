package hub

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

// PlacementPolicy status condition types and reasons.
const (
	// PolicyConditionReady reports whether the policy currently selects any
	// registered cell.
	PolicyConditionReady = "Ready"

	PolicyReasonCellsMatched   = "CellsMatched"
	PolicyReasonNoCellsMatched = "NoCellsMatched"
	PolicyReasonInvalid        = "InvalidSelector"

	// PolicyConditionIssuerTrusted reports whether the hub can verify tokens
	// from every issuer this policy names.
	//
	// Separate from Ready rather than folded into it: they fail for unrelated
	// reasons and an operator fixes them in different files. Ready is about the
	// cells a selector matches, which is an edit to this policy or to a
	// Cluster's labels; this is about the hub's --oidc-issuer flags.
	PolicyConditionIssuerTrusted = "IssuerTrusted"

	PolicyReasonIssuersTrusted      = "IssuersTrusted"
	PolicyReasonIssuerNotTrusted    = "IssuerNotTrusted"
	PolicyReasonNoIssuersConfigured = "NoIssuersConfigured"

	// PolicyConditionServiceAccountPermitted reports whether every cell the
	// policy matches lists the service account its spec.mintAs names.
	//
	// Present only on a policy that names one, so a policy without mintAs
	// reports exactly what it did before the field existed. False names each
	// cell placement will refuse and why; Unknown means no cell matched, which
	// Ready already reports.
	PolicyConditionServiceAccountPermitted = "ServiceAccountPermitted"

	PolicyReasonServiceAccountListed    = "ServiceAccountListed"
	PolicyReasonServiceAccountNotListed = "ServiceAccountNotListed"
)

// PlacementPolicyReconciler reports how many cells each policy permits.
//
// A selector that matches nothing is a deny-everything policy that looks
// correct in Git, and the only symptom is deploys failing with "policy permits
// no registered cell" some time later. Publishing the match count turns a
// mislabelled selector into something `kubectl get placementpolicy` shows
// before anyone deploys against it.
//
// It also reports whether a freeze window is in force, requeuing at the next
// window edge.
//
// It is reporting, not enforcement. Placement re-evaluates the selector and the
// freeze windows at decision time and never reads this status, so a stale
// condition cannot widen what a caller may reach.
type PlacementPolicyReconciler struct {
	Client client.Client
	// TrustedIssuers is the hub's --oidc-issuer allowlist.
	//
	// A policy naming an issuer outside it is valid YAML, passes the CRD's CEL
	// rules, and can never match a caller: the hub verifies signatures only
	// against issuers it was started with, and a policy is not what adds one.
	// Without this the mistake surfaces at deploy time as NoPolicy, in a
	// different file, on a different machine, to a different person.
	//
	// Compared literally, which is what placement does with the iss claim. A
	// comparison that normalised here and not there would report a policy as
	// fine while every token it should match is refused.
	TrustedIssuers []string

	// Now is the clock freeze windows are read against. Nil is the wall clock.
	Now func() time.Time
}

// Reconcile publishes the policy's current match count.
func (r *PlacementPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var policy cellcastv1beta1.PlacementPolicy
	if err := r.Client.Get(ctx, req.NamespacedName, &policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	status, reason, message := metav1.ConditionFalse, PolicyReasonNoCellsMatched, ""
	var matched []cellcastv1beta1.Cluster

	selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.PermittedCells)
	if err != nil {
		status, reason = metav1.ConditionFalse, PolicyReasonInvalid
		message = fmt.Sprintf("permittedCells is not a valid selector: %v", err)
	} else {
		var clusters cellcastv1beta1.ClusterList
		if err := r.Client.List(ctx, &clusters,
			client.InNamespace(req.Namespace),
			client.MatchingLabelsSelector{Selector: selector},
		); err != nil {
			return ctrl.Result{}, fmt.Errorf("listing clusters for policy %s: %w", policy.Name, err)
		}
		matched = clusters.Items

		switch n := len(clusters.Items); n {
		case 0:
			message = fmt.Sprintf("selector %q matches no registered cell", selector)
		default:
			status, reason = metav1.ConditionTrue, PolicyReasonCellsMatched
			message = fmt.Sprintf("selector %q matches %d registered cell(s)", selector, n)
		}
	}

	before := policy.Status.DeepCopy()
	policy.Status.ObservedGeneration = policy.Generation
	meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               PolicyConditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: policy.Generation,
	})

	issuerStatus, issuerReason, issuerMessage := r.issuerCondition(policy.Spec.Subjects)
	meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               PolicyConditionIssuerTrusted,
		Status:             issuerStatus,
		Reason:             issuerReason,
		Message:            issuerMessage,
		ObservedGeneration: policy.Generation,
	})

	if want := policy.Spec.MintAsServiceAccount(); want == nil {
		meta.RemoveStatusCondition(&policy.Status.Conditions, PolicyConditionServiceAccountPermitted)
	} else {
		saStatus, saReason, saMessage, err := r.serviceAccountCondition(ctx, req.Namespace, *want, matched)
		if err != nil {
			return ctrl.Result{}, err
		}
		meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
			Type:               PolicyConditionServiceAccountPermitted,
			Status:             saStatus,
			Reason:             saReason,
			Message:            saMessage,
			ObservedGeneration: policy.Generation,
		})
	}

	now := time.Now()
	if r.Now != nil {
		now = r.Now()
	}
	frozenStatus, frozenReason, frozenMessage := freezeCondition(&policy.Spec, now)
	meta.SetStatusCondition(&policy.Status.Conditions, metav1.Condition{
		Type:               cellcastv1beta1.PolicyConditionFrozen,
		Status:             frozenStatus,
		Reason:             frozenReason,
		Message:            frozenMessage,
		ObservedGeneration: policy.Generation,
	})

	// Nothing about the policy changes when a window opens or closes, so the
	// controller wakes itself at the next edge. Returned on every path,
	// including the one that writes nothing.
	var result ctrl.Result
	if next, ok := policy.Spec.NextFreezeBoundary(now); ok {
		result.RequeueAfter = next.Sub(now)
	}

	if policyStatusEqual(before, &policy.Status) {
		return result, nil
	}
	if err := r.Client.Status().Update(ctx, &policy); err != nil {
		return ctrl.Result{}, fmt.Errorf("updating placement policy status: %w", err)
	}
	return result, nil
}

// freezeCondition reports whether a freeze window is in force.
//
// Reporting only. Placement reads the windows itself at decision time, so a
// condition that lags a boundary cannot let a deploy through a freeze or hold
// one back after it.
func freezeCondition(spec *cellcastv1beta1.PlacementPolicySpec, now time.Time) (metav1.ConditionStatus, string, string) {
	if reason, until, frozen := spec.FreezeAt(now); frozen {
		return metav1.ConditionTrue, cellcastv1beta1.PolicyReasonFreezeActive,
			fmt.Sprintf("placement is frozen until %s: %s", until.UTC().Format(time.RFC3339), reason)
	}

	var next *cellcastv1beta1.FreezeWindow
	for i := range spec.FreezeWindows {
		w := &spec.FreezeWindows[i]
		if w.Start.After(now) && (next == nil || w.Start.Before(&next.Start)) {
			next = w
		}
	}
	if next == nil {
		return metav1.ConditionFalse, cellcastv1beta1.PolicyReasonNoActiveFreeze, "no freeze window is in force or scheduled"
	}
	return metav1.ConditionFalse, cellcastv1beta1.PolicyReasonNoActiveFreeze,
		fmt.Sprintf("no freeze window is in force; the next starts at %s: %s", next.Start.UTC().Format(time.RFC3339), next.Reason)
}

// issuerCondition reports whether the hub can verify tokens from every issuer
// the policy's subject selectors name.
//
// One unknown issuer is enough to make it false, and the message names which:
// a policy usually lists several selectors for one platform, and "something in
// here is wrong" sends the reader back to comparing strings by eye, which is
// the exact task that produced the mistake.
func (r *PlacementPolicyReconciler) issuerCondition(subjects []cellcastv1beta1.SubjectSelector) (metav1.ConditionStatus, string, string) {
	if len(r.TrustedIssuers) == 0 {
		// The hub's own startup warns about this, and that warning is in a log
		// nobody reads until something breaks. It is reported here as well
		// because it is the state in which no policy in the cluster can match
		// anybody, and every one of them will say so.
		return metav1.ConditionFalse, PolicyReasonNoIssuersConfigured,
			"the hub was started with no --oidc-issuer, so it authenticates no caller and no policy can match"
	}

	var untrusted []string
	for _, sel := range subjects {
		if !slices.Contains(r.TrustedIssuers, sel.Issuer) && !slices.Contains(untrusted, sel.Issuer) {
			untrusted = append(untrusted, sel.Issuer)
		}
	}

	if len(untrusted) == 0 {
		return metav1.ConditionTrue, PolicyReasonIssuersTrusted,
			fmt.Sprintf("every issuer named is one the hub verifies: %s", strings.Join(quoteAll(r.TrustedIssuers), ", "))
	}

	return metav1.ConditionFalse, PolicyReasonIssuerNotTrusted, fmt.Sprintf(
		"this hub does not verify %s; it was started with %s, and a policy does not add an issuer",
		strings.Join(quoteAll(untrusted), ", "), strings.Join(quoteAll(r.TrustedIssuers), ", "))
}

// serviceAccountCondition reports which matched cells cannot mint as want.
//
// The same ServiceAccountFor check the placement engine applies, so the
// condition names exactly the cells placement refuses at its serviceaccount
// stage. Reporting, not enforcement: placement never reads it.
func (r *PlacementPolicyReconciler) serviceAccountCondition(
	ctx context.Context,
	namespace string,
	want cellcastv1beta1.ServiceAccountReference,
	matched []cellcastv1beta1.Cluster,
) (metav1.ConditionStatus, string, string, error) {
	account := want.Namespace + "/" + want.Name
	if len(matched) == 0 {
		return metav1.ConditionUnknown, PolicyReasonNoCellsMatched,
			fmt.Sprintf("no cell matched, so none is known to list %s", account), nil
	}

	var trusts cellcastv1beta1.TrustConfigList
	if err := r.Client.List(ctx, &trusts, client.InNamespace(namespace)); err != nil {
		return "", "", "", fmt.Errorf("listing trust configurations: %w", err)
	}
	byName := make(map[string]*cellcastv1beta1.TrustConfig, len(trusts.Items))
	for i := range trusts.Items {
		byName[trusts.Items[i].Name] = &trusts.Items[i]
	}

	var refused []string
	for i := range matched {
		cl := &matched[i]
		name := cl.Spec.TrustConfigRef.Name
		trust, ok := byName[name]
		switch {
		case !ok:
			refused = append(refused, fmt.Sprintf("%s (TrustConfig %q not found)", cl.Name, name))
		case trust.Spec.Kubernetes == nil:
			refused = append(refused, fmt.Sprintf("%s (TrustConfig %q mints no service accounts)", cl.Name, name))
		default:
			if _, ok := trust.Spec.Kubernetes.ServiceAccountFor(&want); !ok {
				refused = append(refused, fmt.Sprintf("%s (TrustConfig %q does not list it)", cl.Name, name))
			}
		}
	}

	if len(refused) == 0 {
		return metav1.ConditionTrue, PolicyReasonServiceAccountListed,
			fmt.Sprintf("every matched cell's TrustConfig lists %s", account), nil
	}
	return metav1.ConditionFalse, PolicyReasonServiceAccountNotListed, fmt.Sprintf(
		"placement refuses %d of %d matched cell(s) because they cannot mint as %s: %s",
		len(refused), len(matched), account, strings.Join(refused, ", ")), nil
}

// quoteAll quotes each string so a trailing slash or an empty issuer is visible
// in the message. Both are the kind of difference a reader's eye skips over,
// and both make a policy match nothing.
func quoteAll(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = strconv.Quote(v)
	}
	return out
}

func policyStatusEqual(a, b *cellcastv1beta1.PlacementPolicyStatus) bool {
	if a.ObservedGeneration != b.ObservedGeneration || len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Conditions {
		x, y := a.Conditions[i], b.Conditions[i]
		if x.Type != y.Type || x.Status != y.Status || x.Reason != y.Reason ||
			x.Message != y.Message || x.ObservedGeneration != y.ObservedGeneration {
			return false
		}
	}
	return true
}

// SetupWithManager registers the reconciler with mgr.
//
// It watches Clusters as well as policies: registering, relabelling or deleting
// a cell changes what every policy matches, and a count that only updates when
// the policy itself is edited would be wrong most of the time. TrustConfigs for
// the same reason: editing an allow-list changes which cells a policy naming a
// service account can be placed on.
func (r *PlacementPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cellcastv1beta1.PlacementPolicy{}).
		Watches(&cellcastv1beta1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.policiesInNamespace)).
		Watches(&cellcastv1beta1.TrustConfig{}, handler.EnqueueRequestsFromMapFunc(r.policiesInNamespace)).
		Named("placementpolicy").
		Complete(r)
}

// policiesInNamespace enqueues every policy in the changed cell's namespace.
//
// Enqueuing all of them rather than working out which selectors the change
// affects: the fleet is tens of cells and a handful of policies, and the
// cleverer version is a cache invalidation problem with a silent wrong answer
// as its failure mode.
func (r *PlacementPolicyReconciler) policiesInNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	var policies cellcastv1beta1.PlacementPolicyList
	if err := r.Client.List(ctx, &policies, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}

	out := make([]reconcile.Request, 0, len(policies.Items))
	for i := range policies.Items {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: policies.Items[i].Namespace,
			Name:      policies.Items[i].Name,
		}})
	}
	return out
}
