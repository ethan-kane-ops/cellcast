package grants

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/identity"
)

// Defaults for a policy whose optional fields were not defaulted by the API
// server, which is the case for an object built in a test or read through a
// client that skipped the schema.
const (
	defaultMaxTTL     = 30 * time.Minute
	defaultPendingTTL = 15 * time.Minute
	defaultMaxPending = 3
	defaultMaxFetches = 3
)

// errNoPolicy is the deny-by-default refusal.
var errNoPolicy = errors.New("no agent policy matches the caller")

// NotPermittedError is a request some policy governs and does not admit.
type NotPermittedError struct{ Detail string }

func (e *NotPermittedError) Error() string { return "not permitted: " + e.Detail }

// matchSubject is the PlacementPolicy subject match, held to the same rules:
// issuer and subject compared literally, every named claim present and equal.
func matchSubject(sel cellcastv1beta1.SubjectSelector, id *identity.Identity) bool {
	if sel.Issuer != id.Issuer {
		return false
	}
	if sel.Subject != "" && sel.Subject != id.Subject {
		return false
	}
	for k, want := range sel.Claims {
		if got, ok := id.Claims[k]; !ok || got != want {
			return false
		}
	}
	return true
}

func specificity(sel cellcastv1beta1.SubjectSelector) int {
	n := len(sel.Claims)
	if sel.Subject != "" {
		n++
	}
	return n
}

// selectPolicy picks the AgentPolicy governing an agent: the most specific
// match, ties broken by name. No match is a refusal, never a default.
func selectPolicy(policies []cellcastv1beta1.AgentPolicy, id *identity.Identity) (*cellcastv1beta1.AgentPolicy, error) {
	type match struct {
		p    *cellcastv1beta1.AgentPolicy
		spec int
	}
	var matches []match
	for i := range policies {
		best := -1
		for _, sel := range policies[i].Spec.Subjects {
			if matchSubject(sel, id) {
				best = max(best, specificity(sel))
			}
		}
		if best >= 0 {
			matches = append(matches, match{&policies[i], best})
		}
	}
	if len(matches) == 0 {
		return nil, errNoPolicy
	}
	slices.SortFunc(matches, func(a, b match) int {
		if c := cmp.Compare(b.spec, a.spec); c != 0 {
			return c
		}
		return cmp.Compare(a.p.Name, b.p.Name)
	})
	return matches[0].p, nil
}

// validatePolicy refuses a policy that could only have been written by going
// around the CRD's schema. A policy that fails this admits nothing.
func validatePolicy(p *cellcastv1beta1.AgentPolicy) error {
	for _, r := range p.Spec.Rules {
		if _, err := checkRule(r.ResourceRule); err != nil {
			return fmt.Errorf("policy %s: %w", p.Name, err)
		}
		if r.Approval == cellcastv1beta1.GrantApprovalAuto && !readOnly(r.ResourceRule) {
			return fmt.Errorf("policy %s: a rule with write verbs is marked Auto", p.Name)
		}
	}
	for _, a := range p.Spec.Approvers {
		for _, s := range p.Spec.Subjects {
			// An agent listed as its own approver would make the
			// no-self-approval check the only thing standing between it and
			// its own writes. Refused here so it is never the only thing.
			if a.Issuer == s.Issuer && (s.Subject == "" || s.Subject == a.Subject) {
				return fmt.Errorf("policy %s: approver %s is also a subject", p.Name, a.Subject)
			}
		}
	}
	return nil
}

// admission is what a policy decided about a request.
type admission struct {
	needsApproval bool
	ttl           time.Duration
}

// admit checks a parsed request against one policy and one cell.
//
// Every (group, resource, verb) the request names must be covered by some
// policy rule. The request needs approval if any of them is covered only by a
// Required rule, if any is sensitive, or if any is a write.
func admit(p *cellcastv1beta1.AgentPolicy, cell *cellcastv1beta1.Cluster, req *Parsed, ceiling time.Duration) (*admission, error) {
	sel, err := metav1.LabelSelectorAsSelector(&p.Spec.PermittedCells)
	if err != nil {
		return nil, fmt.Errorf("policy %s has an invalid cell selector: %w", p.Name, err)
	}
	if sel.Empty() {
		// An empty selector matches every cell. The schema cannot forbid it,
		// so it is refused here: "every cell" is never what an agent policy
		// author meant to write.
		return nil, &NotPermittedError{"the policy permits no cell"}
	}
	if !sel.Matches(labels.Set(cell.Labels)) {
		return nil, &NotPermittedError{"the cell is outside the policy"}
	}
	if !slices.Contains(p.Spec.Namespaces, req.Namespace) {
		return nil, &NotPermittedError{"the namespace is outside the policy"}
	}
	if req.Sensitive && !p.Spec.AllowSensitive {
		return nil, &ForbiddenError{"the request holds a sensitive rule and the policy does not allow them"}
	}

	a := &admission{needsApproval: req.Sensitive}
	for _, r := range req.Rules {
		if !readOnly(r) {
			a.needsApproval = true
		}
		for _, t := range triples(r) {
			covered, auto := false, false
			for _, pr := range p.Spec.Rules {
				if covers(pr.ResourceRule, t) {
					covered = true
					auto = auto || pr.Approval == cellcastv1beta1.GrantApprovalAuto
				}
			}
			if !covered {
				return nil, &NotPermittedError{fmt.Sprintf("%s %s/%s is outside the policy", t.verb, t.group, t.resource)}
			}
			if !auto {
				a.needsApproval = true
			}
		}
	}
	if a.needsApproval && len(p.Spec.Approvers) == 0 {
		return nil, &NotPermittedError{"the request needs approval and the policy names no approvers"}
	}

	maxTTL := durationOr(p.Spec.MaxTTL, defaultMaxTTL)
	if ceiling > 0 {
		maxTTL = min(maxTTL, ceiling)
	}
	a.ttl = maxTTL
	if req.TTL > 0 {
		a.ttl = min(req.TTL, maxTTL)
	}
	if a.ttl < MinTTL {
		return nil, &NotPermittedError{fmt.Sprintf("the policy allows less than %s", MinTTL)}
	}
	return a, nil
}

// isApprover reports whether id is one of the policy's approvers.
func isApprover(p *cellcastv1beta1.AgentPolicy, issuer, subject string) bool {
	return slices.Contains(p.Spec.Approvers, cellcastv1beta1.ApproverIdentity{Issuer: issuer, Subject: subject})
}

func durationOr(d *metav1.Duration, def time.Duration) time.Duration {
	if d == nil || d.Duration <= 0 {
		return def
	}
	return d.Duration
}

func int32Or(v, def int32) int32 {
	if v <= 0 {
		return def
	}
	return v
}
