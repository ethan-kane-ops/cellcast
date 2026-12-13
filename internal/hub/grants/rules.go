// Package grants lets an AI agent hold verb-scoped, short-lived, approved and
// audited access to one namespace in one cell (docs/agent-callers.md, ADR-019).
//
// The unit is a CredentialGrant in the hub's API server. Issuing one creates a
// ServiceAccount, a Role holding exactly the granted rules and a RoleBinding in
// the target cell; fetching one mints a TokenRequest token for that account;
// expiry and revocation delete the account, which ends every token minted for
// it. The hub stores no token.
package grants

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

// readVerbs are the only verbs a rule may be issued for without a human.
var readVerbs = []string{"get", "list", "watch"}

// grantableVerbs are the RBAC verbs a grant may carry at all. Everything else,
// `escalate`, `bind`, `impersonate`, `*` and anything a future API server
// invents, is refused.
var grantableVerbs = []string{"get", "list", "watch", "create", "update", "patch", "delete", "deletecollection"}

// forbiddenResources can never be granted, under any policy, by resource name
// and in any API group. Matching on the name alone is deliberately broader than
// it needs to be: a CRD that happens to be called `roles` loses nothing worth
// the risk of getting the group check wrong.
//
//   - RBAC objects, because writing RBAC is writing your own grant.
//   - Minting or vouching for another identity.
//   - Interactive access the audit trail cannot describe.
//   - Running code inside a pod that already exists, under its account.
//   - Cluster-scoped kinds, which a namespaced Role cannot grant anyway; named
//     so that a request for one is refused rather than silently useless.
var forbiddenResources = map[string]string{
	"roles":                           "writing RBAC is writing your own grant",
	"rolebindings":                    "writing RBAC is writing your own grant",
	"clusterroles":                    "writing RBAC is writing your own grant",
	"clusterrolebindings":             "writing RBAC is writing your own grant",
	"serviceaccounts/token":           "mints a token for another identity",
	"certificatesigningrequests":      "issues a certificate for another identity",
	"tokenreviews":                    "vouches for another identity",
	"subjectaccessreviews":            "probes another identity's access",
	"localsubjectaccessreviews":       "probes another identity's access",
	"pods/exec":                       "interactive access the audit trail cannot describe",
	"pods/attach":                     "interactive access the audit trail cannot describe",
	"pods/portforward":                "interactive access the audit trail cannot describe",
	"pods/proxy":                      "interactive access the audit trail cannot describe",
	"services/proxy":                  "interactive access the audit trail cannot describe",
	"nodes/proxy":                     "interactive access the audit trail cannot describe",
	"pods/ephemeralcontainers":        "runs code in an existing pod under its account",
	"nodes":                           "cluster-scoped",
	"namespaces":                      "cluster-scoped",
	"persistentvolumes":               "cluster-scoped",
	"customresourcedefinitions":       "cluster-scoped",
	"mutatingwebhookconfigurations":   "cluster-scoped",
	"validatingwebhookconfigurations": "cluster-scoped",
}

// workloadResources run a pod when written. A pod can run as any
// ServiceAccount in its namespace and mount that account's token, so writing
// one is an escalation to every account there.
var workloadResources = []string{
	"pods", "deployments", "statefulsets", "daemonsets", "replicasets",
	"replicationcontrollers", "jobs", "cronjobs",
}

// codeRunningVerbs are the writes that can change what a workload runs.
// Deleting a pod or a deployment runs nothing, so delete is not among them.
var codeRunningVerbs = []string{"create", "update", "patch"}

var (
	groupPattern    = regexp.MustCompile(`^$|^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	resourcePattern = regexp.MustCompile(`^[a-z0-9]+(/[a-z0-9]+)?$`)
)

// Limits on one rule. The CRD holds the same bounds; these hold for a request
// arriving over HTTP, which never passes through the CRD's schema first.
const (
	maxRules         = 16
	maxGroupsPerRule = 8
	maxResPerRule    = 16
	maxVerbsPerRule  = 8
)

// ForbiddenError is a rule that can never be granted, or a sensitive one under
// a policy that does not allow it.
type ForbiddenError struct{ Detail string }

func (e *ForbiddenError) Error() string { return "forbidden rule: " + e.Detail }

// InvalidError is a request that is malformed rather than disallowed.
type InvalidError struct{ Detail string }

func (e *InvalidError) Error() string { return "invalid request: " + e.Detail }

// CheckRules refuses anything a grant may never carry, before any policy is
// consulted. It reports whether any rule is sensitive.
//
// Order matters only in what the caller is told: a malformed rule is invalid,
// a well-formed rule naming a forbidden verb or resource is forbidden.
func CheckRules(rules []cellcastv1beta1.ResourceRule) (sensitive bool, err error) {
	if len(rules) == 0 {
		return false, &InvalidError{"at least one rule is required"}
	}
	if len(rules) > maxRules {
		return false, &InvalidError{fmt.Sprintf("at most %d rules", maxRules)}
	}
	for i, r := range rules {
		s, err := checkRule(r)
		if err != nil {
			return false, fmt.Errorf("rule %d: %w", i, err)
		}
		sensitive = sensitive || s
	}
	return sensitive, nil
}

func checkRule(r cellcastv1beta1.ResourceRule) (bool, error) {
	switch {
	case len(r.APIGroups) == 0 || len(r.Resources) == 0 || len(r.Verbs) == 0:
		return false, &InvalidError{"apiGroups, resources and verbs are all required"}
	case len(r.APIGroups) > maxGroupsPerRule || len(r.Resources) > maxResPerRule || len(r.Verbs) > maxVerbsPerRule:
		return false, &InvalidError{"too many apiGroups, resources or verbs"}
	}
	for _, g := range r.APIGroups {
		if g == "*" {
			return false, &ForbiddenError{"a wildcard is not a scope"}
		}
		if len(g) > 253 || !groupPattern.MatchString(g) {
			return false, &InvalidError{fmt.Sprintf("api group %q is not valid", g)}
		}
	}
	for _, res := range r.Resources {
		if res == "*" || res == "*/*" {
			return false, &ForbiddenError{"a wildcard is not a scope"}
		}
		if len(res) > 128 || !resourcePattern.MatchString(res) {
			return false, &InvalidError{fmt.Sprintf("resource %q is not valid", res)}
		}
		if why, ok := forbiddenResources[res]; ok {
			return false, &ForbiddenError{fmt.Sprintf("%s: %s", res, why)}
		}
	}
	for _, v := range r.Verbs {
		if !slices.Contains(grantableVerbs, string(v)) {
			return false, &ForbiddenError{fmt.Sprintf("verb %q is never grantable", v)}
		}
	}
	return isSensitive(r), nil
}

// isSensitive reports whether a rule needs allowSensitive and always needs a
// human: any access to Secrets, and any write that can change what a pod runs
// or which account it runs as.
func isSensitive(r cellcastv1beta1.ResourceRule) bool {
	writes := slices.ContainsFunc(r.Verbs, func(v cellcastv1beta1.GrantVerb) bool {
		return slices.Contains(codeRunningVerbs, string(v))
	})
	for _, res := range r.Resources {
		base, _, _ := strings.Cut(res, "/")
		if base == "secrets" {
			return true
		}
		// The resource itself, not a subresource: writing deployments/scale
		// changes how many pods run, never what they run or as whom.
		if writes && (slices.Contains(workloadResources, res) || res == "serviceaccounts") {
			return true
		}
	}
	return false
}

// readOnly reports whether every verb in a rule is a read.
func readOnly(r cellcastv1beta1.ResourceRule) bool {
	for _, v := range r.Verbs {
		if !slices.Contains(readVerbs, string(v)) {
			return false
		}
	}
	return true
}

// triple is one verb on one resource in one group: the unit a request is
// checked against policy in, so that a request may be covered by several
// policy rules together.
type triple struct{ group, resource, verb string }

func triples(r cellcastv1beta1.ResourceRule) []triple {
	out := make([]triple, 0, len(r.APIGroups)*len(r.Resources)*len(r.Verbs))
	for _, g := range r.APIGroups {
		for _, res := range r.Resources {
			for _, v := range r.Verbs {
				out = append(out, triple{g, res, string(v)})
			}
		}
	}
	return out
}

func covers(r cellcastv1beta1.ResourceRule, t triple) bool {
	return slices.Contains(r.APIGroups, t.group) &&
		slices.Contains(r.Resources, t.resource) &&
		slices.Contains(r.Verbs, cellcastv1beta1.GrantVerb(t.verb))
}
