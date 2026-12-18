package audit

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"reflect"
	"testing"
	"time"
)

// TestGrantDetailHasNoFieldThatCouldHoldAToken is the grant half of
// TestRecordHasNoFieldThatCouldHoldAToken. A new field fails here until it has
// been thought about.
func TestGrantDetailHasNoFieldThatCouldHoldAToken(t *testing.T) {
	classified := map[string]string{
		"ID":               "a hub-generated CredentialGrant name",
		"Phase":            "a GrantPhase constant",
		"RequesterIssuer":  "a verified iss claim",
		"RequesterSubject": "a verified sub claim",
		"Rules":            "verbs, API groups and resource names, checked against a pattern before they are accepted",
		"Decision":         "Approve or Deny",
		"Via":              "api or slack",
		"Waited":           "a duration",
		"AgentReason":      "agent-written text, bounded and free of control characters; a token the agent pasted is the agent's leak, never one cellcast issued",
		"IncidentRef":      "agent-written text, bounded like AgentReason",
	}
	rt := reflect.TypeOf(GrantDetail{})
	for i := range rt.NumField() {
		if _, ok := classified[rt.Field(i).Name]; !ok {
			t.Errorf("GrantDetail.%s is not classified", rt.Field(i).Name)
		}
	}
	for name := range classified {
		if _, ok := rt.FieldByName(name); !ok {
			t.Errorf("GrantDetail.%s is classified but no longer exists", name)
		}
	}
}

// TestAGrantRecordRendersAsOneGroup pins the shape a log pipeline selects on.
func TestAGrantRecordRendersAsOneGroup(t *testing.T) {
	var buf bytes.Buffer
	a := New(slog.New(slog.NewJSONHandler(&buf, nil)))
	a.Record(t.Context(), Record{
		Event: EventGrantDecision, Outcome: OutcomeGranted,
		Grant: &GrantDetail{
			ID: "g-1", Phase: "Issued", Decision: "Approve", Via: "api",
			Rules: []string{"patch apps/deployments"}, Waited: 90 * time.Second,
		},
	})

	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("decoding record: %v", err)
	}
	g, ok := got["grant"].(map[string]any)
	if !ok {
		t.Fatalf("record has no grant group: %s", buf.String())
	}
	if g["id"] != "g-1" || g["decision"] != "Approve" || g["waited"] != "1m30s" {
		t.Errorf("grant group = %v", g)
	}
	if _, present := g["agent_reason"]; present {
		t.Error("an empty agent_reason was rendered")
	}
}
