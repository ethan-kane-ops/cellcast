package grants

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"
	"unicode"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
)

// MaxRequestBytes bounds a grant request body before it is decoded.
const MaxRequestBytes = 16 << 10

// Bounds on the untrusted text an agent attaches. The same numbers are on the
// CRD, which is where the text is stored.
const (
	maxReason      = 512
	maxIncidentRef = 128
	// MinTTL is the shortest grant. Shorter than the TokenRequest floor on
	// purpose: deleting the grant's account is what ends it, not the token's
	// own expiry.
	MinTTL = time.Minute
	// maxRequestTTL bounds what a caller can write before policy clamps it, so
	// a parse of "8760h" is refused as nonsense rather than clamped quietly.
	maxRequestTTL = 24 * time.Hour
)

var (
	namePattern      = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	namespacePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
)

// Request is what an agent asks for.
type Request struct {
	Cell        string                         `json:"cell"`
	Namespace   string                         `json:"namespace"`
	Rules       []cellcastv1beta1.ResourceRule `json:"rules"`
	TTL         string                         `json:"ttl,omitempty"`
	Reason      string                         `json:"reason,omitempty"`
	IncidentRef string                         `json:"incidentRef,omitempty"`
}

// Parsed is a request that is well formed and carries nothing a grant may
// never hold. Whether any policy admits it is a separate question.
type Parsed struct {
	Request
	// TTL is the requested lifetime, zero when the caller asked for none.
	TTL time.Duration
	// Sensitive is whether any rule is sensitive.
	Sensitive bool
}

// ParseRequest decodes and checks a grant request body.
//
// Everything here runs before any policy is read, so a request that could
// never be granted is refused without telling the caller anything about the
// policies that exist. Errors are *InvalidError or *ForbiddenError.
func ParseRequest(body io.Reader) (*Parsed, error) {
	raw, err := io.ReadAll(io.LimitReader(body, MaxRequestBytes+1))
	if err != nil {
		return nil, &InvalidError{"reading body"}
	}
	if len(raw) > MaxRequestBytes {
		return nil, &InvalidError{fmt.Sprintf("body exceeds %d bytes", MaxRequestBytes)}
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var req Request
	if err := dec.Decode(&req); err != nil {
		return nil, &InvalidError{"body is not a grant request"}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, &InvalidError{"body holds more than one JSON value"}
	}

	switch {
	case len(req.Cell) == 0 || len(req.Cell) > 253 || !namePattern.MatchString(req.Cell):
		return nil, &InvalidError{"cell must be a registered cell name"}
	case len(req.Namespace) == 0 || len(req.Namespace) > 63 || !namespacePattern.MatchString(req.Namespace):
		return nil, &InvalidError{"namespace must be a namespace name"}
	case len(req.Reason) > maxReason:
		return nil, &InvalidError{fmt.Sprintf("reason exceeds %d bytes", maxReason)}
	case len(req.IncidentRef) > maxIncidentRef:
		return nil, &InvalidError{fmt.Sprintf("incidentRef exceeds %d bytes", maxIncidentRef)}
	case !printable(req.Reason) || !printable(req.IncidentRef):
		// Approvers read this text in a terminal and in Slack. A control
		// character is how text rewrites what is printed around it.
		return nil, &InvalidError{"reason and incidentRef must be printable text"}
	}

	p := &Parsed{Request: req}
	if req.TTL != "" {
		ttl, err := time.ParseDuration(req.TTL)
		if err != nil || ttl < MinTTL || ttl > maxRequestTTL {
			return nil, &InvalidError{fmt.Sprintf("ttl must be a duration between %s and %s", MinTTL, maxRequestTTL)}
		}
		p.TTL = ttl
	}

	sensitive, err := CheckRules(req.Rules)
	if err != nil {
		return nil, err
	}
	p.Sensitive = sensitive
	return p, nil
}

// printable reports whether s is valid UTF-8 with no control characters,
// newlines included.
func printable(s string) bool {
	for _, r := range s {
		if r == unicode.ReplacementChar || unicode.IsControl(r) ||
			unicode.Is(unicode.Bidi_Control, r) {
			return false
		}
	}
	return true
}
