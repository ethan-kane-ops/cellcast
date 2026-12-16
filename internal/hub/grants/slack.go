package grants

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/identity"
	"github.com/ethan-kane-ops/cellcast/internal/refusal"
)

// Slack request signing, as Slack documents it: HMAC-SHA256 over
// "v0:<timestamp>:<body>" with the app's signing secret, hex, prefixed "v0=".
const (
	slackVersion = "v0"
	// SlackMaxSkew is how far a callback's timestamp may be from the hub's
	// clock. Outside it a callback is refused, which is what stops a captured
	// one being replayed later.
	SlackMaxSkew = 5 * time.Minute
	// MaxSlackBody bounds a callback before it is read in full.
	MaxSlackBody = 64 << 10

	actionApprove = "cellcast_approve"
	actionDeny    = "cellcast_deny"
)

// ErrSlackSignature is any callback that is not provably from Slack.
var ErrSlackSignature = errors.New("slack signature verification failed")

// VerifySlack checks a callback's signature and freshness. The comparison is
// constant time, and every failure is the same error, so a caller learns
// nothing about which part was wrong.
func VerifySlack(secret []byte, timestamp, signature string, body []byte, now time.Time) error {
	if len(secret) == 0 || len(timestamp) == 0 || len(timestamp) > 20 || len(signature) != len("v0=")+64 {
		return ErrSlackSignature
	}
	ts, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return ErrSlackSignature
	}
	if skew := now.Sub(time.Unix(ts, 0)); skew > SlackMaxSkew || skew < -SlackMaxSkew {
		return ErrSlackSignature
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(slackVersion + ":" + timestamp + ":"))
	mac.Write(body)
	want := slackVersion + "=" + hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(signature)) {
		return ErrSlackSignature
	}
	return nil
}

// Interaction is the part of a Slack block action the hub acts on.
type Interaction struct {
	TeamID   string
	UserID   string
	Decision cellcastv1beta1.GrantDecisionKind
	GrantID  string
}

// ParseInteraction decodes a verified callback body. It is called only after
// VerifySlack, and it still trusts nothing: an unexpected shape is refused.
func ParseInteraction(body []byte) (*Interaction, error) {
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, errors.New("callback is not a form")
	}
	raw := form.Get("payload")
	if raw == "" {
		return nil, errors.New("callback has no payload")
	}
	var p struct {
		Type string `json:"type"`
		Team struct {
			ID string `json:"id"`
		} `json:"team"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		Actions []struct {
			ActionID string `json:"action_id"`
			Value    string `json:"value"`
		} `json:"actions"`
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, errors.New("payload is not JSON")
	}
	if p.Type != "block_actions" || len(p.Actions) != 1 {
		return nil, errors.New("payload is not a single block action")
	}
	in := &Interaction{TeamID: p.Team.ID, UserID: p.User.ID, GrantID: p.Actions[0].Value}
	switch p.Actions[0].ActionID {
	case actionApprove:
		in.Decision = cellcastv1beta1.GrantApprove
	case actionDeny:
		in.Decision = cellcastv1beta1.GrantDeny
	default:
		return nil, errors.New("payload names an unknown action")
	}
	if in.TeamID == "" || in.UserID == "" || !grantNamePattern.MatchString(in.GrantID) {
		return nil, errors.New("payload is missing its team, user or grant")
	}
	return in, nil
}

// DecideFromSlack turns a verified interaction into a decision. The Slack
// user is mapped to an approver identity through the grant's own policy, and
// that identity then goes through exactly the checks the API path does.
func (s *Service) DecideFromSlack(ctx context.Context, requestID string, in *Interaction) (*cellcastv1beta1.CredentialGrant, error) {
	_, policy, e := s.load(ctx, in.GrantID)
	if e != nil {
		return nil, e
	}
	if policy == nil || policy.Spec.Slack == nil || policy.Spec.Slack.TeamID != in.TeamID {
		return nil, refuse(refusal.NotAnApprover, http.StatusForbidden, "this grant is not decided from this Slack workspace", nil)
	}
	for _, u := range policy.Spec.Slack.Users {
		if u.UserID == in.UserID {
			id := &identity.Identity{Issuer: u.Issuer, Subject: u.Subject}
			return s.Decide(ctx, Caller{ID: id, RequestID: requestID}, in.GrantID, in.Decision, "slack")
		}
	}
	return nil, refuse(refusal.NotAnApprover, http.StatusForbidden, "this Slack user is not mapped to an approver", nil)
}

// SlackApprover posts a message for each pending grant whose policy enables
// Slack.
type SlackApprover struct {
	// APIURL is Slack's Web API base, overridden in tests.
	APIURL string
	// BotToken authorises chat.postMessage. Read from a mounted Secret.
	BotToken string
	// Channel is where messages go.
	Channel string
	HTTP    *http.Client
}

// Name implements Approver.
func (a *SlackApprover) Name() string { return "slack" }

// Ask implements Approver.
//
// Everything the agent wrote is sent as plain_text, never mrkdwn, so it cannot
// render as a link, mention a channel or format itself to look like the
// hub's own words. The scope the hub computed comes first and is what the
// buttons decide.
func (a *SlackApprover) Ask(ctx context.Context, g *cellcastv1beta1.CredentialGrant, p *cellcastv1beta1.AgentPolicy) error {
	if p.Spec.Slack == nil {
		return nil
	}
	plain := func(s string) map[string]any { return map[string]any{"type": "plain_text", "text": s, "emoji": false} }
	scope := fmt.Sprintf("Grant %s for %s\nCell %s, namespace %s, for %s\n%s",
		g.Name, g.Spec.Requester.Subject, g.Spec.Cell, g.Spec.Namespace, g.Spec.TTL.Duration,
		strings.Join(renderRules(g.Spec.Rules), "\n"))
	agentText := fmt.Sprintf("Agent's reason (unverified): %s\nIncident (unverified): %s",
		orNone(g.Spec.Reason), orNone(g.Spec.IncidentRef))

	blocks := []map[string]any{
		{"type": "section", "text": plain(scope)},
		{"type": "context", "elements": []any{plain(agentText)}},
	}
	if g.Spec.Sensitive && !p.Spec.Slack.AllowSensitive {
		blocks = append(blocks, map[string]any{"type": "section",
			"text": plain("Sensitive grant: decide with `cellcast approve " + g.Name + "` or `cellcast deny " + g.Name + "`.")})
	} else {
		blocks = append(blocks, map[string]any{"type": "actions", "elements": []any{
			map[string]any{"type": "button", "action_id": actionApprove, "value": g.Name, "style": "primary", "text": plain("Approve")},
			map[string]any{"type": "button", "action_id": actionDeny, "value": g.Name, "style": "danger", "text": plain("Deny")},
		}})
	}

	body, err := json.Marshal(map[string]any{
		"channel": a.Channel, "text": "cellcast grant " + g.Name + " is waiting for approval",
		"blocks": blocks, "unfurl_links": false, "unfurl_media": false,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.APIURL, "/")+"/chat.postMessage", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+a.BotToken)

	httpc := a.HTTP
	if httpc == nil {
		httpc = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := httpc.Do(req)
	if err != nil {
		return fmt.Errorf("posting to slack: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil || !out.OK {
		return fmt.Errorf("slack refused the message: status %d, %q", resp.StatusCode, out.Error)
	}
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "none given"
	}
	return s
}
