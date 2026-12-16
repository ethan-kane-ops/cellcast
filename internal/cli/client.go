package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/pflag"

	"github.com/ethan-kane-ops/cellcast/internal/refusal"
	"github.com/ethan-kane-ops/cellcast/internal/version"
)

// ErrNoToken means no caller identity token was supplied.
var ErrNoToken = errors.New("no caller token: set CELLCAST_TOKEN or pass --token-file")

// tokenEnv is the environment variable holding the caller's identity token.
//
// An environment variable and a file are the only two ways in. There is
// no --token flag: a token in a flag is a token in the process
// table, readable by every other user on a shared CI runner
// (docs/threat-model.md T-05).
const tokenEnv = "CELLCAST_TOKEN"

// Candidate is one cell's journey through the filter, as the hub reported it.
type Candidate struct {
	Cell        string  `json:"cell"`
	Admitted    bool    `json:"admitted"`
	Stage       string  `json:"stage"`
	Reason      string  `json:"reason"`
	Utilisation float64 `json:"utilisation"`
	Chosen      bool    `json:"chosen"`
}

// Credential is a minted credential for the chosen cell.
type Credential struct {
	Server                   string    `json:"server"`
	CertificateAuthorityData string    `json:"certificateAuthorityData"`
	Namespace                string    `json:"namespace"`
	ServiceAccount           string    `json:"serviceAccount"`
	Token                    string    `json:"token"`
	ExpiresAt                time.Time `json:"expiresAt"`
}

// TTL is what lifetime the hub granted.
type TTL struct {
	Granted   string `json:"granted"`
	Default   string `json:"default"`
	Max       string `json:"max"`
	Requested string `json:"requested"`
	Clamped   bool   `json:"clamped"`
}

// Placement is a decision, and the credential when one was minted.
type Placement struct {
	Cell     string `json:"cell"`
	Policy   string `json:"policy"`
	Strategy string `json:"strategy"`
	// Confidence is how much of the permitted fleet the hub could see. A
	// decision that did not come from the hub carries its own value here; see
	// the confidence constants.
	Confidence string `json:"confidence,omitempty"`
	// PreviousCell is where the hub last placed this workload under the same
	// policy: the same as Cell when it kept it there, different when it moved
	// it, and empty when the hub remembered nothing.
	PreviousCell string `json:"previousCell,omitempty"`
	// DecidedFor is the subject the hub resolved the caller to.
	DecidedFor   string      `json:"decidedFor,omitempty"`
	TargetedDark bool        `json:"targetedDark"`
	DryRun       bool        `json:"dryRun"`
	Credential   *Credential `json:"credential"`
	TTL          *TTL        `json:"ttl"`
	Candidates   []Candidate `json:"candidates"`
	// Identity is the caller the hub authenticated. Present on a successful
	// placement too: a deploy admitted by a policy nobody expected is as much
	// a policy bug as one refused, and nothing else reports it.
	Identity *Identity `json:"identity,omitempty"`
}

// Identity is the caller as the hub parsed them.
//
// It is the caller's own token read back, which is the one thing an
// authorization refusal otherwise never says. A policy naming a subject in a
// format the issuer does not produce authenticates fine and is refused, and
// from this side the two are indistinguishable without it.
type Identity struct {
	Issuer  string            `json:"issuer"`
	Subject string            `json:"subject"`
	Claims  map[string]string `json:"claims,omitempty"`
}

// Refusal is a placement the hub declined.
type Refusal struct {
	Status int
	// Reason is the machine-readable code. Match on this, never on Message.
	Reason  refusal.Reason `json:"reason"`
	Message string         `json:"error"`
	// Identity is present whenever the hub got as far as authenticating.
	Identity *Identity `json:"identity,omitempty"`
	// Freeze is present on a Frozen refusal.
	Freeze *Freeze `json:"freeze,omitempty"`
}

// Freeze is the freeze window behind a Frozen refusal.
type Freeze struct {
	// Reason is the operator's reason, from the policy.
	Reason string `json:"reason"`
	// Until is when the freeze lifts.
	Until time.Time `json:"until"`
}

// String renders the freeze for a build log.
func (f *Freeze) String() string {
	return fmt.Sprintf("frozen until %s: %s", f.Until.UTC().Format(time.RFC3339), f.Reason)
}

func (r *Refusal) Error() string {
	if r.Reason == refusal.Frozen && r.Freeze != nil {
		return fmt.Sprintf("%s: %s", r.Reason, r.Freeze)
	}
	// NoPolicy alone carries the subject, because NoPolicy alone is the
	// refusal whose cause is the subject. Appending it to every refusal would
	// put a long opaque string in front of somebody whose cell is merely
	// draining, and the ones that would be helped would stop reading it.
	if r.Reason == refusal.NoPolicy && r.Identity != nil && r.Identity.Subject != "" {
		return fmt.Sprintf("%s: %s (the hub read this caller as %q; run `cellcast policy test` to see every claim)",
			r.Reason, r.Message, r.Identity.Subject)
	}
	return fmt.Sprintf("%s: %s", r.Reason, r.Message)
}

// placeRequest is the body sent to the hub.
type placeRequest struct {
	Workload   string `json:"workload"`
	TargetDark bool   `json:"targetDark,omitempty"`
	TTL        string `json:"ttl,omitempty"`
	DryRun     bool   `json:"dryRun,omitempty"`
	Explain    bool   `json:"explain,omitempty"`
	// Resources is nil unless a resource flag was given, so a caller that
	// names none sends the same request it always did.
	Resources *resourcesRequest `json:"resources,omitempty"`
}

// resourcesRequest is what each replica requests and how many there are. The
// quantities go to the hub as written; the hub parses and validates them, so
// the client links no quantity parser.
type resourcesRequest struct {
	CPU      string `json:"cpu,omitempty"`
	Memory   string `json:"memory,omitempty"`
	Replicas int32  `json:"replicas,omitempty"`
}

// resourceFlags are the flags `place` and `policy test` share.
type resourceFlags struct {
	cpu, memory string
	replicas    int32
}

func (r *resourceFlags) register(f *pflag.FlagSet) {
	f.StringVar(&r.cpu, "cpu", "", "CPU each replica requests, as in a pod spec (500m, 2); refuses cells it cannot fit in")
	f.StringVar(&r.memory, "memory", "", "memory each replica requests, as in a pod spec (512Mi, 2Gi); refuses cells it cannot fit in")
	f.Int32Var(&r.replicas, "replicas", 0, "replicas the --cpu and --memory requests are multiplied by (default 1)")
}

func (r *resourceFlags) request() *resourcesRequest {
	if r.cpu == "" && r.memory == "" && r.replicas == 0 {
		return nil
	}
	return &resourcesRequest{CPU: r.cpu, Memory: r.memory, Replicas: r.replicas}
}

// Client talks to a cellcast hub.
type Client struct {
	hub   string
	token string
	http  *http.Client

	// version is this client's release, compared with the one the hub names.
	version string
	// warn receives the skew warning; stderr, so it never mixes with output
	// a pipeline parses.
	warn     io.Writer
	skewOnce sync.Once
}

// NewClient builds a hub client.
//
// tokenFile wins over the environment when both are set, because a file is the
// explicit choice and the variable is often inherited from a parent process
// nobody remembered was there.
func NewClient(hub, tokenFile string, timeout time.Duration) (*Client, error) {
	if hub == "" {
		return nil, errors.New("hub address must be set: pass --hub or set CELLCAST_HUB")
	}

	token := os.Getenv(tokenEnv)
	if tokenFile != "" {
		raw, err := os.ReadFile(tokenFile)
		if err != nil {
			// The path, never the contents.
			return nil, fmt.Errorf("reading token file %s: %w", tokenFile, err)
		}
		token = strings.TrimSpace(string(raw))
	}
	if token == "" {
		return nil, ErrNoToken
	}

	return &Client{
		hub:     strings.TrimRight(hub, "/"),
		token:   token,
		http:    &http.Client{Timeout: timeout},
		version: version.Get().Version,
		warn:    os.Stderr,
	}, nil
}

// Hub is the normalised hub address this client talks to. The decision cache
// keys on it, so it has to be the value after normalisation rather than the
// flag as typed.
func (c *Client) Hub() string { return c.hub }

// Place asks the hub where to deploy, and for a credential unless dryRun.
func (c *Client) Place(ctx context.Context, req placeRequest) (*Placement, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encoding request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.hub+"/api/v1/placement", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.http.Do(httpReq)
	if err != nil {
		// net/http puts the URL in this error but never the headers, so the
		// bearer token cannot reach a log through it.
		return nil, fmt.Errorf("calling the hub: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	c.warnOnSkew(resp)

	if resp.StatusCode != http.StatusOK {
		ref := &Refusal{Status: resp.StatusCode}
		if err := json.NewDecoder(resp.Body).Decode(ref); err != nil || ref.Reason == "" {
			// A proxy in front of the hub answers in HTML, and a hub that fell
			// over answers not at all. Both land here, and neither is a
			// classifiable refusal.
			ref.Reason = refusal.Unknown
			ref.Message = fmt.Sprintf("hub returned %s", resp.Status)
		}
		return nil, ref
	}

	var out Placement
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	return &out, nil
}
