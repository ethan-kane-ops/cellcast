package grants

import (
	"context"
	"errors"
	"fmt"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

// Labels and annotations on everything a grant creates in a cell. They are
// what lets the sweep find a grant's objects without the grant record, so a
// record deleted out of band cannot leave a live binding behind.
const (
	LabelGrant           = "cellcast.io/grant"
	annotationExpiresAt  = "cellcast.io/expires-at"
	annotationTargetNS   = "cellcast.io/grant-namespace"
	labelManagedBy       = "app.kubernetes.io/managed-by"
	managedBy            = "cellcast-hub"
	spokeOperationBudget = 15 * time.Second
)

// accountName is the grant's ServiceAccount, Role and RoleBinding name.
func accountName(grant string) string { return "cellcast-" + grant }

// provision creates the grant's account, role and binding in the cell.
//
// Idempotent: two replicas approving the same grant at once both succeed, and
// whichever loses the status update leaves objects the winner also wanted.
// The Role is created by the hub's own identity in the cell, which holds
// neither escalate nor bind, so the cell's API server refuses a Role wider
// than what the hub itself may do there. That is the last check, and it is not
// cellcast's code.
func provision(ctx context.Context, cs kubernetes.Interface, g *cellcastv1beta1.CredentialGrant, saNS string, expires time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, spokeOperationBudget)
	defer cancel()

	name := accountName(g.Name)
	meta := func(ns string) metav1.ObjectMeta {
		return metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels:    map[string]string{LabelGrant: g.Name, labelManagedBy: managedBy},
			Annotations: map[string]string{
				annotationExpiresAt: expires.UTC().Format(time.RFC3339),
				annotationTargetNS:  g.Spec.Namespace,
			},
		}
	}

	sa := &corev1.ServiceAccount{
		ObjectMeta: meta(saNS),
		// The account's token is never mounted anywhere. The only tokens for
		// it are the ones the hub mints on fetch.
		AutomountServiceAccountToken: new(bool),
	}
	if _, err := cs.CoreV1().ServiceAccounts(saNS).Create(ctx, sa, metav1.CreateOptions{}); ignoreExists(err) != nil {
		return fmt.Errorf("creating service account %s/%s: %w", saNS, name, err)
	}

	role := &rbacv1.Role{ObjectMeta: meta(g.Spec.Namespace)}
	for _, r := range g.Spec.Rules {
		verbs := make([]string, len(r.Verbs))
		for i, v := range r.Verbs {
			verbs[i] = string(v)
		}
		role.Rules = append(role.Rules, rbacv1.PolicyRule{
			APIGroups: r.APIGroups, Resources: r.Resources, Verbs: verbs,
		})
	}
	if _, err := cs.RbacV1().Roles(g.Spec.Namespace).Create(ctx, role, metav1.CreateOptions{}); ignoreExists(err) != nil {
		return fmt.Errorf("creating role %s/%s: %w", g.Spec.Namespace, name, err)
	}

	binding := &rbacv1.RoleBinding{
		ObjectMeta: meta(g.Spec.Namespace),
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: name, Namespace: saNS}},
	}
	if _, err := cs.RbacV1().RoleBindings(g.Spec.Namespace).Create(ctx, binding, metav1.CreateOptions{}); ignoreExists(err) != nil {
		return fmt.Errorf("creating role binding %s/%s: %w", g.Spec.Namespace, name, err)
	}
	return nil
}

// mintToken requests a token for the grant's account.
func mintToken(ctx context.Context, cs kubernetes.Interface, saNS, name string, ttl time.Duration, audiences []string) (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, spokeOperationBudget)
	defer cancel()

	seconds := int64(ttl.Seconds())
	out, err := cs.CoreV1().ServiceAccounts(saNS).CreateToken(ctx, name, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{Audiences: audiences, ExpirationSeconds: &seconds},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", time.Time{}, fmt.Errorf("requesting a token for %s/%s: %w", saNS, name, err)
	}
	return out.Status.Token, out.Status.ExpirationTimestamp.Time, nil
}

// cleanup deletes a grant's binding, role and account, in that order.
//
// The binding goes first so the account loses its access before anything
// else; the account goes last because deleting it is what invalidates every
// token minted for it. Already gone is success.
func cleanup(ctx context.Context, cs kubernetes.Interface, grant, saNS, targetNS string) error {
	ctx, cancel := context.WithTimeout(ctx, spokeOperationBudget)
	defer cancel()

	name := accountName(grant)
	var errs []error
	if targetNS != "" {
		errs = append(errs,
			ignoreGone(cs.RbacV1().RoleBindings(targetNS).Delete(ctx, name, metav1.DeleteOptions{})),
			ignoreGone(cs.RbacV1().Roles(targetNS).Delete(ctx, name, metav1.DeleteOptions{})),
		)
	}
	if saNS != "" {
		errs = append(errs, ignoreGone(cs.CoreV1().ServiceAccounts(saNS).Delete(ctx, name, metav1.DeleteOptions{})))
	}
	return errors.Join(errs...)
}

// sweep deletes every grant account in saNS whose expiry has passed, with its
// role and binding, whatever the hub's records say. It returns how many it
// found past expiry, which should be zero whenever the reaper is keeping up.
func sweep(ctx context.Context, cs kubernetes.Interface, saNS string, now time.Time) (int, error) {
	lctx, cancel := context.WithTimeout(ctx, spokeOperationBudget)
	defer cancel()
	list, err := cs.CoreV1().ServiceAccounts(saNS).List(lctx, metav1.ListOptions{LabelSelector: LabelGrant})
	if err != nil {
		return 0, fmt.Errorf("listing grant accounts in %s: %w", saNS, err)
	}

	stale := 0
	var errs []error
	for _, sa := range list.Items {
		exp, err := time.Parse(time.RFC3339, sa.Annotations[annotationExpiresAt])
		// An account with no readable expiry is treated as expired: it was
		// labelled as a grant's and nothing says it should still exist.
		if err == nil && now.Before(exp) {
			continue
		}
		stale++
		errs = append(errs, cleanup(ctx, cs, sa.Labels[LabelGrant], saNS, sa.Annotations[annotationTargetNS]))
	}
	return stale, errors.Join(errs...)
}

func ignoreExists(err error) error {
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func ignoreGone(err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}
