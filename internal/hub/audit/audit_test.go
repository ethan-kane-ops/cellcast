package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethan-kane-ops/cellcast/internal/refusal"
)

// emit writes rec through a JSON auditor and returns the decoded record.
func emit(t *testing.T, rec Record) (map[string]any, string) {
	t.Helper()

	var buf bytes.Buffer
	New(slog.New(slog.NewJSONHandler(&buf, nil)), nil).Record(t.Context(), rec)

	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("decoding the audit line: %v\n%s", err, buf.String())
	}
	return got, buf.String()
}

func fullMint() Record {
	return Record{
		Event:          EventMint,
		Outcome:        OutcomeGranted,
		RequestID:      "8f2c1d4a",
		Issuer:         "https://token.actions.githubusercontent.com",
		Subject:        "repo:acme/app:ref:refs/heads/main",
		Claims:         map[string]string{"repository": "acme/app", "ref": "refs/heads/main"},
		Workload:       "checkout-api",
		RequestedTTL:   20 * time.Minute,
		Cell:           "prod-euw1",
		Policy:         "app-prod",
		Strategy:       "LeastLoaded",
		Confidence:     "high",
		Namespace:      "apps",
		ServiceAccount: "deployer",
		GrantedTTL:     15 * time.Minute,
		ExpiresAt:      time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC),
		TokenSHA256:    HashToken("a-token"),
	}
}

// TestRecordAnswersTheSecurityReviewQuestion checks that a granted mint carries
// every field the ticket's opening question needs: who asked, from where, for
// what, against which policy, scoped to what, and for how long.
func TestRecordAnswersTheSecurityReviewQuestion(t *testing.T) {
	got, raw := emit(t, fullMint())

	want := map[string]any{
		"msg":             Msg,
		"event":           "mint",
		"outcome":         "granted",
		"request_id":      "8f2c1d4a",
		"issuer":          "https://token.actions.githubusercontent.com",
		"subject":         "repo:acme/app:ref:refs/heads/main",
		"workload":        "checkout-api",
		"requested_ttl":   "20m0s",
		"cell":            "prod-euw1",
		"policy":          "app-prod",
		"strategy":        "LeastLoaded",
		"confidence":      "high",
		"namespace":       "apps",
		"service_account": "deployer",
		"granted_ttl":     "15m0s",
		"token_sha256":    HashToken("a-token"),
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v\n%s", key, got[key], value, raw)
		}
	}

	claims, ok := got["claims"].(map[string]any)
	if !ok {
		t.Fatalf("claims = %T, want an object\n%s", got["claims"], raw)
	}
	if claims["repository"] != "acme/app" {
		t.Errorf("claims.repository = %v, want acme/app", claims["repository"])
	}
	if got["expires_at"] != "2026-09-08T12:00:00Z" {
		t.Errorf("expires_at = %v, want an RFC3339 timestamp", got["expires_at"])
	}
	if _, ok := got["time"]; !ok {
		t.Errorf("no time on the record\n%s", raw)
	}
}

// TestRefusalIsRecordedWithTheSameRigour pins the half that is usually missing.
// A refusal carries the caller, the request, the policy that governed it and the
// candidate table; it carries none of the mint fields, because no mint happened.
func TestRefusalIsRecordedWithTheSameRigour(t *testing.T) {
	got, raw := emit(t, Record{
		Event:     EventPlacement,
		Outcome:   OutcomeRefused,
		RequestID: "8f2c1d4a",
		Issuer:    "https://token.actions.githubusercontent.com",
		Subject:   "repo:acme/app:ref:refs/heads/main",
		Workload:  "checkout-api",
		Policy:    "app-prod",
		Reason:    refusal.NoEligibleCells,
		Error:     "no permitted cell is currently accepting placements: policy app-prod",
		Candidates: []Candidate{
			{Cell: "prod-euw1", Stage: "state", Reason: "cell is DRAINING"},
			{Cell: "prod-euw2", Admitted: true, Utilisation: 0.42},
		},
	})

	if got["reason"] != string(refusal.NoEligibleCells) {
		t.Errorf("reason = %v, want %s\n%s", got["reason"], refusal.NoEligibleCells, raw)
	}
	if got["policy"] != "app-prod" {
		t.Errorf("policy = %v, want app-prod on a refusal that got past policy selection", got["policy"])
	}

	candidates, ok := got["candidates"].([]any)
	if !ok || len(candidates) != 2 {
		t.Fatalf("candidates = %v, want two entries\n%s", got["candidates"], raw)
	}
	first, _ := candidates[0].(map[string]any)
	if first["cell"] != "prod-euw1" || first["stage"] != "state" {
		t.Errorf("first candidate = %v, want prod-euw1 refused at the state stage", first)
	}

	// A refusal must not carry the shape of a mint that never happened.
	for _, absent := range []string{"token_sha256", "granted_ttl", "expires_at", "service_account", "namespace"} {
		if _, ok := got[absent]; ok {
			t.Errorf("refusal carries %s = %v, want it omitted\n%s", absent, got[absent], raw)
		}
	}
}

// TestRecordHasNoFieldThatCouldHoldAToken is the guard that outlives everyone
// who read the ticket.
//
// The trail's whole value rests on it holding no credential material, and the
// way that gets broken is somebody adding a field to Record for a reason that
// looks good at the time. Every field is classified here once. A new one fails
// this test until it has been thought about.
func TestRecordHasNoFieldThatCouldHoldAToken(t *testing.T) {
	// Why each field cannot carry credential material, the key the trail
	// writes it under, and whether a span carries it too. A span's copy is
	// TraceAttrs, which is derived from the trail's rendering, so this one
	// table rules on both outputs.
	type classification struct {
		key    string
		why    string
		traced bool
	}
	classified := map[string]classification{
		"Event":          {"event", "a constant from this package", true},
		"Outcome":        {"outcome", "a constant from this package", true},
		"RequestID":      {"request_id", "hub-generated correlation id", true},
		"Issuer":         {"issuer", "verified iss claim", true},
		"Subject":        {"subject", "verified sub claim", true},
		"Claims":         {"claims", "the allowlisted flat claims oidc extracts, never the raw token", false},
		"Workload":       {"workload", "caller-supplied name, recorded not interpreted", true},
		"TargetedDark":   {"targeted_dark", "a bool", true},
		"RequestedTTL":   {"requested_ttl", "a duration", true},
		"Cell":           {"cell", "a registered Cluster name", true},
		"PreviousCell":   {"previous_cell", "a cell name read from the hub's own WorkloadPlacement, never from the request", true},
		"Policy":         {"policy", "a PlacementPolicy name", true},
		"Strategy":       {"strategy", "a scoring strategy name", true},
		"Confidence":     {"confidence", "a confidence level", true},
		"Candidates":     {"candidates", "cell names, filter stages and utilisation", false},
		"Grant":          {"grant", "a GrantDetail, whose own fields are classified in TestGrantDetailHasNoFieldThatCouldHoldAToken", false},
		"Provider":       {"provider", "the trust provider named in the cell's spec", true},
		"Env":            {"env", "the cell's env label, which selects the TTL bounds", true},
		"Namespace":      {"namespace", "the scope the credential was issued against", true},
		"ServiceAccount": {"service_account", "the identity the credential acts as", true},
		"GrantedTTL":     {"granted_ttl", "a duration", true},
		"ExpiresAt":      {"expires_at", "a timestamp", true},
		"TokenSHA256":    {"token_sha256", "a digest, produced only by HashToken", false},
		"Reason":         {"reason", "a refusal code", true},
		"FreezeReason":   {"freeze_reason", "operator-written text from a PlacementPolicy freeze window", true},
		"FrozenUntil":    {"frozen_until", "a timestamp", true},
		"Error":          {"error", "an internal error string from the hub, never a response body", false},
	}

	rt := reflect.TypeOf(Record{})
	for i := range rt.NumField() {
		name := rt.Field(i).Name
		if _, ok := classified[name]; !ok {
			t.Errorf("Record.%s is not classified: add it above with why it cannot carry credential material "+
				"and whether a span may carry it, or do not put it on the audit record", name)
		}
	}
	for name := range classified {
		if _, ok := rt.FieldByName(name); !ok {
			t.Errorf("Record.%s is classified but no longer exists; drop the entry", name)
		}
	}

	// Every field set, so every field is rendered and the keys can be held to
	// the table: all of them in the trail, only the traced ones on a span.
	var logged, traced []string
	for _, c := range classified {
		logged = append(logged, c.key)
		if c.traced {
			traced = append(traced, c.key)
		}
	}
	rec := filledRecord(t)
	if got, want := keysOf(rec.attrs()), sorted(logged); !slices.Equal(got, want) {
		t.Errorf("the trail writes %v, want the classified keys %v", got, want)
	}
	if got, want := keysOf(rec.TraceAttrs()), sorted(traced); !slices.Equal(got, want) {
		t.Errorf("a span carries %v, want only the keys classified as traced: %v", got, want)
	}
}

// filledRecord returns a Record with every field set to something non-empty,
// so that every field is rendered.
func filledRecord(t *testing.T) Record {
	t.Helper()
	v := reflect.New(reflect.TypeOf(Record{})).Elem()
	for i := range v.NumField() {
		f := v.Field(i)
		switch {
		case f.Type() == reflect.TypeOf(time.Time{}):
			f.Set(reflect.ValueOf(time.Unix(1_700_000_000, 0)))
		case f.Kind() == reflect.String:
			f.SetString("x")
		case f.Kind() == reflect.Bool:
			f.SetBool(true)
		case f.Kind() == reflect.Int64:
			f.SetInt(int64(time.Minute))
		case f.Kind() == reflect.Map:
			f.Set(reflect.MakeMap(f.Type()))
			f.SetMapIndex(reflect.ValueOf("k"), reflect.ValueOf("v"))
		case f.Kind() == reflect.Slice:
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		case f.Type() == reflect.TypeOf(&GrantDetail{}):
			// A group with nothing in it is dropped by slog, so one field
			// is set for the key to be rendered.
			f.Set(reflect.ValueOf(&GrantDetail{ID: "x"}))
		default:
			t.Fatalf("Record.%s is a %s, which filledRecord cannot fill; teach it", v.Type().Field(i).Name, f.Type())
		}
	}
	return v.Interface().(Record)
}

func keysOf(attrs []slog.Attr) []string {
	out := make([]string, 0, len(attrs))
	for _, a := range attrs {
		out = append(out, a.Key)
	}
	return sorted(out)
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)
	return s
}

func TestHashToken(t *testing.T) {
	const token = "eyJhbGciOiJSUzI1NiIsImtpZCI6ImtleS0xIn0.payload.signature"

	got := HashToken(token)
	if got != HashToken(token) {
		t.Error("HashToken is not stable; the digest cannot correlate anything")
	}
	if got == HashToken(token+"x") {
		t.Error("two different tokens share a digest")
	}
	if HashToken("") != "" {
		t.Errorf(`HashToken("") = %q, want empty so an unminted record carries no field`, HashToken(""))
	}
	if !strings.HasPrefix(got, "sha256:") {
		t.Errorf("HashToken() = %q, want the algorithm labelled", got)
	}

	// The point of the whole exercise: the digest is not the token, and it does
	// not contain any run of the token either.
	digest := strings.TrimPrefix(got, "sha256:")
	for _, segment := range strings.Split(token, ".") {
		for n := 8; n <= len(segment); n += 8 {
			if strings.Contains(digest, segment[:n]) {
				t.Fatalf("the digest contains %d bytes of the token", n)
			}
		}
	}
}

// TestNotifierSeesEveryRecord pins that the second view is not a filtered one.
// Deciding which records deserve an Event is the notifier's job, so that the
// decision lives in one place and the log is never the thing that drops one.
func TestNotifierSeesEveryRecord(t *testing.T) {
	seen := &countingNotifier{}
	a := New(slog.New(slog.NewJSONHandler(&bytes.Buffer{}, nil)), seen)

	a.Record(t.Context(), Record{Event: EventPlacement, Outcome: OutcomeRefused})
	a.Record(t.Context(), Record{Event: EventPlacement, Outcome: OutcomeDryRun})
	a.Record(t.Context(), Record{Event: EventMint, Outcome: OutcomeGranted})

	if len(seen.records) != 3 {
		t.Fatalf("notifier saw %d records, want all 3", len(seen.records))
	}
	if seen.records[0].Outcome != OutcomeRefused {
		t.Errorf("first record = %s, want the refusal to reach the notifier too", seen.records[0].Outcome)
	}
}

type countingNotifier struct{ records []Record }

func (c *countingNotifier) Notify(_ context.Context, rec Record) {
	c.records = append(c.records, rec)
}
