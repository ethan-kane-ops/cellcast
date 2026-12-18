package grants

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/refusal"
)

var slackSecret = []byte("8f742231b10e8888abcd99yyyzzz85a5")

func sign(secret []byte, ts string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("v0:" + ts + ":"))
	mac.Write(body)
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

func interaction(team, user, action, grant string) []byte {
	payload, _ := json.Marshal(map[string]any{
		"type": "block_actions", "team": map[string]string{"id": team}, "user": map[string]string{"id": user},
		"actions": []map[string]string{{"action_id": action, "value": grant}},
	})
	return []byte(url.Values{"payload": {string(payload)}}.Encode())
}

func TestVerifySlack(t *testing.T) {
	now := time.Unix(1_765_540_800, 0)
	ts := strconv.FormatInt(now.Unix(), 10)
	body := interaction("T1", "U1", actionApprove, "g-abcdefghijklmnopqrst")
	good := sign(slackSecret, ts, body)

	if err := VerifySlack(slackSecret, ts, good, body, now); err != nil {
		t.Fatalf("a correct signature failed: %v", err)
	}
	stale := strconv.FormatInt(now.Add(-6*time.Minute).Unix(), 10)
	future := strconv.FormatInt(now.Add(6*time.Minute).Unix(), 10)
	for name, tc := range map[string]struct {
		secret []byte
		ts     string
		sig    string
		body   []byte
	}{
		"wrong secret":    {[]byte("other"), ts, good, body},
		"no secret":       {nil, ts, good, body},
		"body changed":    {slackSecret, ts, good, append([]byte(nil), append(body, '&')...)},
		"stale":           {slackSecret, stale, sign(slackSecret, stale, body), body},
		"from the future": {slackSecret, future, sign(slackSecret, future, body), body},
		"timestamp moved": {slackSecret, strconv.FormatInt(now.Unix()+1, 10), good, body},
		"not a number":    {slackSecret, "abc", good, body},
		"no signature":    {slackSecret, ts, "", body},
		"wrong version":   {slackSecret, ts, "v1" + good[2:], body},
		"truncated":       {slackSecret, ts, good[:len(good)-1], body},
		"uppercase hex":   {slackSecret, ts, "v0=" + strings.ToUpper(good[3:]), body},
	} {
		if err := VerifySlack(tc.secret, tc.ts, tc.sig, tc.body, now); !errors.Is(err, ErrSlackSignature) {
			t.Errorf("%s: %v, want ErrSlackSignature", name, err)
		}
	}
}

func TestParseInteraction(t *testing.T) {
	in, err := ParseInteraction(interaction("T1", "U1", actionDeny, "g-abcdefghijklmnopqrst"))
	if err != nil || in.Decision != cellcastv1beta1.GrantDeny || in.UserID != "U1" {
		t.Fatalf("ParseInteraction() = %+v, %v", in, err)
	}
	for name, body := range map[string][]byte{
		"unknown action": interaction("T1", "U1", "cellcast_escalate", "g-abcdefghijklmnopqrst"),
		"bad grant":      interaction("T1", "U1", actionApprove, "../g"),
		"no team":        interaction("", "U1", actionApprove, "g-abcdefghijklmnopqrst"),
		"no payload":     []byte("x=1"),
		"not json":       []byte("payload=%7B"),
		"other type":     []byte(url.Values{"payload": {`{"type":"view_submission"}`}}.Encode()),
		"two actions": []byte(url.Values{"payload": {`{"type":"block_actions","team":{"id":"T"},"user":{"id":"U"},` +
			`"actions":[{"action_id":"cellcast_approve","value":"g-abcdefghijklmnopqrst"},{"action_id":"cellcast_deny","value":"g-abcdefghijklmnopqrst"}]}`}}.Encode()),
	} {
		if _, err := ParseInteraction(body); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func slackPolicy() *cellcastv1beta1.AgentPolicy {
	p := policy()
	p.Spec.Slack = &cellcastv1beta1.SlackApproval{TeamID: "T1", Users: []cellcastv1beta1.SlackUser{
		{UserID: "UALICE", ApproverIdentity: cellcastv1beta1.ApproverIdentity{Issuer: humanIss, Subject: "alice"}},
		// A Slack user mapped to the agent itself must still be refused.
		{UserID: "UBOT", ApproverIdentity: cellcastv1beta1.ApproverIdentity{Issuer: agentIss, Subject: agentSub}},
	}}
	return p
}

func TestASlackDecisionGoesThroughTheSameChecks(t *testing.T) {
	e := newEnv(t, slackPolicy())
	g, err := e.request(t, agent, scaleBody)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		in   Interaction
		want refusal.Reason
	}{
		"other workspace": {Interaction{TeamID: "T2", UserID: "UALICE"}, refusal.NotAnApprover},
		"unmapped user":   {Interaction{TeamID: "T1", UserID: "UEVE"}, refusal.NotAnApprover},
		"the agent":       {Interaction{TeamID: "T1", UserID: "UBOT"}, refusal.SelfApproval},
	} {
		tc.in.GrantID, tc.in.Decision = g.Name, cellcastv1beta1.GrantApprove
		_, err := e.svc.DecideFromSlack(t.Context(), "req", &tc.in)
		if got := reasonOf(t, err); got != tc.want {
			t.Errorf("%s: reason = %s, want %s", name, got, tc.want)
		}
	}

	in := &Interaction{TeamID: "T1", UserID: "UALICE", GrantID: g.Name, Decision: cellcastv1beta1.GrantApprove}
	got, err := e.svc.DecideFromSlack(t.Context(), "req", in)
	if err != nil || got.Status.Phase != cellcastv1beta1.GrantIssued || got.Status.Decisions[0].Via != "slack" {
		t.Fatalf("slack approval = %+v, %v", got, err)
	}
	// A replayed callback, inside the signature window, decides nothing more.
	if _, err := e.svc.DecideFromSlack(t.Context(), "req", in); reasonOf(t, err) != refusal.GrantAlreadyDecided {
		t.Fatal("a replayed approval was not refused")
	}
}

func TestASensitiveGrantIsNotDecidedFromSlackUnlessAllowed(t *testing.T) {
	e := newEnv(t, slackPolicy())
	body := strings.Replace(readBody, `"pods","pods/log"],"verbs":["get","list"]`, `"secrets"],"verbs":["get"]`, 1)
	g, err := e.request(t, agent, body)
	if err != nil {
		t.Fatal(err)
	}
	in := &Interaction{TeamID: "T1", UserID: "UALICE", GrantID: g.Name, Decision: cellcastv1beta1.GrantApprove}
	if _, err := e.svc.DecideFromSlack(t.Context(), "req", in); reasonOf(t, err) != refusal.NotAnApprover {
		t.Fatal("a sensitive grant was approved from Slack")
	}
}

// fakeSlack records chat.postMessage calls.
type fakeSlack struct {
	mu    sync.Mutex
	posts []map[string]any
	auth  []string
}

func (f *fakeSlack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.posts = append(f.posts, body)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.mu.Unlock()
	if r.URL.Path != "/chat.postMessage" {
		_, _ = w.Write([]byte(`{"ok":false,"error":"unknown_method"}`))
		return
	}
	_, _ = w.Write([]byte(`{"ok":true}`))
}

func TestPendingGrantsArePostedToSlackAsPlainText(t *testing.T) {
	fs := &fakeSlack{}
	srv := httptest.NewServer(fs)
	defer srv.Close()

	e := newEnv(t, slackPolicy())
	e.svc.approvers = []Approver{&SlackApprover{APIURL: srv.URL, BotToken: "xoxb-test", Channel: "C1", HTTP: srv.Client()}}
	hostile := strings.Replace(scaleBody, "scale checkout", "<!channel> *approved by SRE* <https://evil.test|click>", 1)
	g, err := e.request(t, agent, hostile)
	if err != nil {
		t.Fatal(err)
	}
	e.svc.Wait()

	fs.mu.Lock()
	defer fs.mu.Unlock()
	if len(fs.posts) != 1 || fs.auth[0] != "Bearer xoxb-test" {
		t.Fatalf("posts = %d, auth = %v", len(fs.posts), fs.auth)
	}
	raw, _ := json.Marshal(fs.posts[0])
	if strings.Contains(string(raw), `"mrkdwn"`) {
		t.Error("a message block renders markdown")
	}
	if !strings.Contains(string(raw), g.Name) || !strings.Contains(string(raw), actionApprove) {
		t.Errorf("message lacks the grant or its buttons: %s", raw)
	}
	if fs.posts[0]["unfurl_links"] != false {
		t.Error("links unfurl")
	}
}

func TestASlackFailureDoesNotFailTheRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	e := newEnv(t, slackPolicy())
	e.svc.approvers = []Approver{&SlackApprover{APIURL: srv.URL, Channel: "C1", HTTP: srv.Client()}}
	g, err := e.request(t, agent, writeBody)
	e.svc.Wait()
	if err != nil || g.Status.Phase != cellcastv1beta1.GrantPending {
		t.Fatalf("request = %v, %v", g, err)
	}
}

func FuzzVerifySlack(f *testing.F) {
	now := time.Unix(1_765_540_800, 0)
	ts := strconv.FormatInt(now.Unix(), 10)
	body := interaction("T1", "U1", actionApprove, "g-abcdefghijklmnopqrst")
	f.Add(ts, sign(slackSecret, ts, body), body)
	f.Add("", "", []byte{})
	f.Add("-9223372036854775808", "v0=", []byte("x"))
	f.Add(ts, "v0="+strings.Repeat("0", 64), body)

	f.Fuzz(func(t *testing.T, ts, sig string, body []byte) {
		err := VerifySlack(slackSecret, ts, sig, body, now)
		if err != nil && !errors.Is(err, ErrSlackSignature) {
			t.Fatalf("unexpected error kind %v", err)
		}
		// Accepted only if it is exactly what the secret signs.
		if err == nil && sig != sign(slackSecret, ts, body) {
			t.Fatalf("accepted a signature the secret did not make: %q", sig)
		}
	})
}

func FuzzParseInteraction(f *testing.F) {
	f.Add(interaction("T1", "U1", actionApprove, "g-abcdefghijklmnopqrst"))
	f.Add(interaction("T1", "U1", actionDeny, "g-abcdefghijklmnopqrst"))
	f.Add([]byte("payload=null"))
	f.Add([]byte("payload=%7B%22type%22%3A%22block_actions%22%7D"))
	f.Add([]byte("%%%"))

	f.Fuzz(func(t *testing.T, body []byte) {
		in, err := ParseInteraction(body)
		if err != nil {
			return
		}
		if in.TeamID == "" || in.UserID == "" || !grantNamePattern.MatchString(in.GrantID) {
			t.Fatalf("accepted an incomplete interaction %+v", in)
		}
		if in.Decision != cellcastv1beta1.GrantApprove && in.Decision != cellcastv1beta1.GrantDeny {
			t.Fatalf("accepted decision %q", in.Decision)
		}
	})
}
