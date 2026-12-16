package grants

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

func rule(groups, resources, verbs string) cellcastv1beta1.ResourceRule {
	r := cellcastv1beta1.ResourceRule{
		APIGroups: strings.Split(groups, ","),
		Resources: strings.Split(resources, ","),
	}
	for _, v := range strings.Split(verbs, ",") {
		r.Verbs = append(r.Verbs, cellcastv1beta1.GrantVerb(v))
	}
	return r
}

// TestNeverGrantableRulesAreRefused is the T-12 list, one row per route past
// RBAC. Each must be refused as forbidden, not as malformed, so the trail says
// what was attempted.
func TestNeverGrantableRulesAreRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		r    cellcastv1beta1.ResourceRule
	}{
		{"escalate", rule("rbac.authorization.k8s.io", "roles", "escalate")},
		{"bind", rule("rbac.authorization.k8s.io", "clusterroles", "bind")},
		{"impersonate", rule("", "serviceaccounts", "impersonate")},
		{"wildcard verb", rule("", "pods", "*")},
		{"wildcard resource", rule("", "*", "get")},
		{"wildcard group", rule("*", "pods", "get")},
		{"write a role", rule("rbac.authorization.k8s.io", "roles", "create")},
		{"write a binding", rule("rbac.authorization.k8s.io", "rolebindings", "create")},
		{"role in another group", rule("example.com", "roles", "get")},
		{"mint a token", rule("", "serviceaccounts/token", "create")},
		{"exec", rule("", "pods/exec", "create")},
		{"attach", rule("", "pods/attach", "get")},
		{"port-forward", rule("", "pods/portforward", "create")},
		{"node proxy", rule("", "nodes/proxy", "get")},
		{"ephemeral containers", rule("", "pods/ephemeralcontainers", "patch")},
		{"csr", rule("certificates.k8s.io", "certificatesigningrequests", "create")},
		{"token review", rule("authentication.k8s.io", "tokenreviews", "create")},
		{"cluster-scoped", rule("", "nodes", "get")},
		{"unknown verb", rule("", "pods", "proxy")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CheckRules([]cellcastv1beta1.ResourceRule{tc.r})
			var forbidden *ForbiddenError
			if !errors.As(err, &forbidden) {
				t.Fatalf("CheckRules() = %v, want a ForbiddenError", err)
			}
		})
	}
}

func TestSensitiveRules(t *testing.T) {
	for _, tc := range []struct {
		r    cellcastv1beta1.ResourceRule
		want bool
	}{
		{rule("", "secrets", "get"), true},
		{rule("", "secrets", "list,watch"), true},
		{rule("apps", "deployments", "patch"), true},
		{rule("", "pods", "create"), true},
		{rule("batch", "jobs", "update"), true},
		{rule("", "serviceaccounts", "create"), true},
		{rule("apps", "deployments", "get,list"), false},
		{rule("", "pods", "delete"), false},
		{rule("apps", "deployments/scale", "patch"), false},
		{rule("", "configmaps", "update"), false},
		{rule("", "pods,pods/log", "get"), false},
	} {
		got, err := CheckRules([]cellcastv1beta1.ResourceRule{tc.r})
		if err != nil {
			t.Fatalf("CheckRules(%v) = %v", tc.r, err)
		}
		if got != tc.want {
			t.Errorf("sensitive(%v) = %v, want %v", tc.r, got, tc.want)
		}
	}
}

func TestMalformedRulesAreInvalid(t *testing.T) {
	for _, r := range []cellcastv1beta1.ResourceRule{
		{},
		{APIGroups: []string{""}, Resources: []string{"pods"}},
		rule("UPPER", "pods", "get"),
		rule("", "Pods", "get"),
		rule("", "pods/log/extra", "get"),
	} {
		_, err := CheckRules([]cellcastv1beta1.ResourceRule{r})
		var invalid *InvalidError
		if !errors.As(err, &invalid) {
			t.Errorf("CheckRules(%v) = %v, want an InvalidError", r, err)
		}
	}
	if _, err := CheckRules(nil); err == nil {
		t.Error("no rules accepted")
	}
}

func TestParseRequest(t *testing.T) {
	ok := `{"cell":"prod-eu-1","namespace":"payments","rules":[{"apiGroups":[""],"resources":["pods"],"verbs":["get"]}],"ttl":"15m","reason":"OOM loop"}`
	p, err := ParseRequest(strings.NewReader(ok))
	if err != nil {
		t.Fatalf("ParseRequest() = %v", err)
	}
	if p.TTL != 15*time.Minute || p.Sensitive {
		t.Errorf("parsed = %+v", p)
	}

	for name, body := range map[string]string{
		"unknown field":  `{"cell":"a","namespace":"b","rules":[],"serviceAccount":"admin"}`,
		"two values":     ok + ok,
		"bad cell":       strings.Replace(ok, "prod-eu-1", "Prod EU", 1),
		"bad namespace":  strings.Replace(ok, "payments", "../kube-system", 1),
		"newline reason": strings.Replace(ok, "OOM loop", `OOM\nApproved by SRE`, 1),
		"bidi reason":    strings.Replace(ok, "OOM loop", "OOM \u202e loop", 1),
		"ttl too short":  strings.Replace(ok, "15m", "10s", 1),
		"ttl too long":   strings.Replace(ok, "15m", "48h", 1),
		"too large":      `{"cell":"` + strings.Repeat("a", MaxRequestBytes) + `"}`,
		"long reason":    strings.Replace(ok, "OOM loop", strings.Repeat("x", maxReason+1), 1),
		"null":           `null`,
		"forbidden rule": strings.Replace(ok, `"get"`, `"escalate"`, 1),
	} {
		if _, err := ParseRequest(strings.NewReader(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// FuzzParseRequest asserts more than "it does not crash": nothing the parser
// accepts may carry a verb outside the grantable set, a forbidden resource or
// a wildcard, or exceed the bounds the CRD will hold it to.
func FuzzParseRequest(f *testing.F) {
	f.Add(`{"cell":"c","namespace":"n","rules":[{"apiGroups":[""],"resources":["pods"],"verbs":["get"]}]}`)
	f.Add(`{"cell":"c","namespace":"n","rules":[{"apiGroups":["apps"],"resources":["deployments"],"verbs":["patch"]}],"ttl":"10m"}`)
	f.Add(`{"cell":"c","namespace":"n","rules":[{"apiGroups":["*"],"resources":["*"],"verbs":["*"]}]}`)
	f.Add(`{"cell":"c","namespace":"n","rules":[{"apiGroups":["rbac.authorization.k8s.io"],"resources":["roles"],"verbs":["bind","escalate"]}]}`)
	f.Add(`{"cell":"c","namespace":"n","rules":[{"apiGroups":[""],"resources":["secrets"],"verbs":["get"]}],"reason":"\u0000"}`)
	f.Add(`{}`)
	f.Add(``)
	f.Add(`[]`)

	f.Fuzz(func(t *testing.T, body string) {
		p, err := ParseRequest(strings.NewReader(body))
		if err != nil {
			var invalid *InvalidError
			var forbidden *ForbiddenError
			if !errors.As(err, &invalid) && !errors.As(err, &forbidden) {
				t.Fatalf("error %v is neither invalid nor forbidden", err)
			}
			if p != nil {
				t.Fatal("a refused request returned a value")
			}
			return
		}
		if len(p.Rules) == 0 || len(p.Rules) > maxRules || len(p.Reason) > maxReason || len(p.IncidentRef) > maxIncidentRef {
			t.Fatalf("accepted a request outside the bounds: %+v", p)
		}
		if p.TTL != 0 && (p.TTL < MinTTL || p.TTL > maxRequestTTL) {
			t.Fatalf("accepted ttl %s", p.TTL)
		}
		for _, r := range p.Rules {
			for _, v := range r.Verbs {
				if !slices.Contains(grantableVerbs, string(v)) {
					t.Fatalf("accepted verb %q", v)
				}
			}
			for _, res := range r.Resources {
				if _, bad := forbiddenResources[res]; bad || strings.Contains(res, "*") {
					t.Fatalf("accepted resource %q", res)
				}
			}
			for _, g := range r.APIGroups {
				if strings.Contains(g, "*") {
					t.Fatalf("accepted group %q", g)
				}
			}
		}
		if !printable(p.Reason) || !printable(p.IncidentRef) {
			t.Fatal("accepted a control character in agent text")
		}
	})
}
