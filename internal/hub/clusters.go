package hub

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/audit"
)

// maxRegistrationBytes bounds a registration payload. A CA bundle is the only
// field that can be large and a full chain is a few kilobytes.
const maxRegistrationBytes = 64 << 10

// reservedLabelPrefix is owned by cellcast and may not be set by a registrant.
//
// PlacementPolicy selectors match on cluster labels, so a registrant
// who could set a label under the system prefix could forge whatever a policy
// is configured to trust. Registration is already privileged (T-04); this keeps
// the blast radius of that privilege inside the operator's own label space.
const reservedLabelPrefix = "cellcast.io"

// errCredentialInPayload reports a registration that tried to supply
// authentication material.
var errCredentialInPayload = errors.New("registration must not carry credentials; cellcast stores trust configuration only")

// credentialFields are payload keys that would carry authentication material.
//
// clusterRegistration has no field for any of them, so DisallowUnknownFields
// already refuses a payload containing one. This list exists so the rejection
// says what is actually wrong: an operator who pasted a kubeconfig stanza needs
// to be told that cellcast never stores credentials, not that field 7 is
// unknown. Nested occurrences are still caught by the decoder, because the
// object containing them is itself an unknown field.
//
// See docs/threat-model.md T-04 and docs/architecture.md ADR-004.
var credentialFields = []string{
	"authProvider",
	"bearerToken",
	"clientCertificate",
	"clientCertificateData",
	"clientKey",
	"clientKeyData",
	"execProvider",
	"kubeconfig",
	"password",
	"token",
	"username",
}

// clusterRegistration is the POST /api/v1/clusters request body.
//
// It is a hand-written type rather than the CRD serialised
// directly. The wire format is a contract with pipelines and must not shift
// every time an internal field does, and writing it out by hand is what makes
// DisallowUnknownFields a security control rather than a formality: there is no
// field here capable of carrying a credential, so a payload offering one cannot
// decode at all.
type clusterRegistration struct {
	Name           string            `json:"name"`
	Endpoint       string            `json:"endpoint"`
	CABundle       []byte            `json:"caBundle,omitempty"`
	Provider       string            `json:"provider"`
	TrustConfigRef string            `json:"trustConfigRef"`
	Labels         map[string]string `json:"labels,omitempty"`
	State          string            `json:"state,omitempty"`
	Reporter       *reporterPayload  `json:"reporter,omitempty"`
}

// reporterPayload is the wire form of the identity allowed to report capacity
// for a cell. Both halves are compared literally by the ingest path.
type reporterPayload struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

// clusterResponse is the API representation of a registered cell.
//
// The CA bundle is echoed back: it is a public certificate, and a
// caller comparing what it sent against what was stored is a cheap way to catch
// a truncated paste.
type clusterResponse struct {
	Name           string            `json:"name"`
	Endpoint       string            `json:"endpoint"`
	CABundle       []byte            `json:"caBundle,omitempty"`
	Provider       string            `json:"provider"`
	TrustConfigRef string            `json:"trustConfigRef"`
	Labels         map[string]string `json:"labels,omitempty"`
	State          string            `json:"state"`
	Reporter       *reporterPayload  `json:"reporter,omitempty"`
	ObservedState  string            `json:"observedState,omitempty"`
	// StateSince is when the hub last observed the state change. Absent until
	// the controller has reconciled the cell at least once.
	StateSince *time.Time `json:"stateSince,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
}

// decodeRegistration reads and validates the shape of a registration payload.
func decodeRegistration(w http.ResponseWriter, r *http.Request) (*clusterRegistration, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRegistrationBytes))
	if err != nil {
		return nil, fmt.Errorf("reading request body: %w", err)
	}

	if field, ok := findCredentialField(body); ok {
		return nil, fmt.Errorf("%w (found %q)", errCredentialInPayload, field)
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	var reg clusterRegistration
	if err := dec.Decode(&reg); err != nil {
		return nil, fmt.Errorf("decoding registration: %w", err)
	}
	if dec.More() {
		return nil, errors.New("body must contain exactly one JSON object")
	}
	return &reg, nil
}

// findCredentialField reports the first top-level key that would carry
// authentication material. A body that does not parse is left for the decoder
// to reject with a better message.
func findCredentialField(body []byte) (string, bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", false
	}
	for key := range raw {
		for _, banned := range credentialFields {
			if strings.EqualFold(key, banned) {
				return key, true
			}
		}
	}
	return "", false
}

// validate reports every problem with the payload at once.
//
// Validation messages are specific, unlike the coarse errors
// elsewhere in this package. They describe the caller's own input and reveal
// nothing about the fleet, and an operator registering a cell needs to be told
// which field is wrong.
func (reg *clusterRegistration) validate() error {
	var problems []string

	if reg.Name == "" {
		problems = append(problems, "name is required")
	} else {
		for _, msg := range validation.IsDNS1123Subdomain(reg.Name) {
			problems = append(problems, "name: "+msg)
		}
	}

	problems = append(problems, validateEndpoint(reg.Endpoint)...)
	problems = append(problems, validateCABundle(reg.CABundle)...)

	switch cellcastv1beta1.Provider(reg.Provider) {
	case cellcastv1beta1.ProviderEKS, cellcastv1beta1.ProviderGKE,
		cellcastv1beta1.ProviderAKS, cellcastv1beta1.ProviderGeneric:
	default:
		problems = append(problems, "provider must be one of eks, gke, aks, generic")
	}

	if reg.TrustConfigRef == "" {
		problems = append(problems, "trustConfigRef is required; a cell with no trust configuration can never be minted for")
	}

	switch cellcastv1beta1.ClusterState(reg.State) {
	case "", cellcastv1beta1.ClusterStateLive,
		cellcastv1beta1.ClusterStateDark, cellcastv1beta1.ClusterStateDraining:
	default:
		problems = append(problems, "state must be one of LIVE, DARK, DRAINING")
	}

	problems = append(problems, validateLabels(reg.Labels)...)
	problems = append(problems, validateReporter(reg.Reporter)...)

	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func validateEndpoint(endpoint string) []string {
	if endpoint == "" {
		return []string{"endpoint is required"}
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		return []string{"endpoint is not a valid URL"}
	}

	var problems []string
	if u.Scheme != "https" {
		problems = append(problems, "endpoint must use https")
	}
	if u.Host == "" {
		problems = append(problems, "endpoint must include a host")
	}
	if u.User != nil {
		// Deliberately does not echo the URL back: the userinfo section is the
		// credential, and the rejection reason is logged (T-05).
		problems = append(problems, "endpoint must not embed credentials in the URL")
	}
	return problems
}

func validateCABundle(bundle []byte) []string {
	if len(bundle) == 0 {
		return nil
	}

	var certs int
	for rest := bundle; len(rest) > 0; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			return []string{"caBundle is not valid PEM"}
		}
		if block.Type == "CERTIFICATE" {
			certs++
		}
	}
	if certs == 0 {
		return []string{"caBundle contains no CERTIFICATE block"}
	}
	return nil
}

func validateLabels(in map[string]string) []string {
	var problems []string
	for key, value := range in {
		for _, msg := range validation.IsQualifiedName(key) {
			problems = append(problems, fmt.Sprintf("label key %q: %s", key, msg))
		}
		for _, msg := range validation.IsValidLabelValue(value) {
			problems = append(problems, fmt.Sprintf("label %q: %s", key, msg))
		}
		if isReservedLabel(key) {
			problems = append(problems, fmt.Sprintf("label key %q uses the reserved %s prefix", key, reservedLabelPrefix))
		}
	}
	return problems
}

// validateReporter checks the identity that will be allowed to report capacity.
//
// Omitting it is legal and means no agent may report for this cell, which is
// how a cell registered before its agent exists behaves: Unknown, and excluded
// from scoring. Supplying half of it is not legal, because an identity missing
// either half matches nothing and would look like a working binding.
func validateReporter(in *reporterPayload) []string {
	if in == nil {
		return nil
	}

	var problems []string
	if in.Issuer == "" {
		problems = append(problems, "reporter.issuer is required; it is the half that distinguishes one cell's agent from another's")
	} else {
		u, err := url.Parse(in.Issuer)
		switch {
		case err != nil:
			problems = append(problems, "reporter.issuer is not a valid URL")
		case u.Scheme != "https":
			problems = append(problems, "reporter.issuer must use https")
		case u.Host == "":
			problems = append(problems, "reporter.issuer must include a host")
		case u.RawQuery != "" || u.Fragment != "":
			// Matches the issuer rules the authenticator enforces, so a cell
			// cannot be registered against an issuer no token could ever carry.
			problems = append(problems, "reporter.issuer must not carry a query string or fragment")
		}
	}
	if in.Subject == "" {
		problems = append(problems, "reporter.subject is required")
	}
	return problems
}

func (in *reporterPayload) toAPI() *cellcastv1beta1.ReporterIdentity {
	if in == nil {
		return nil
	}
	return &cellcastv1beta1.ReporterIdentity{Issuer: in.Issuer, Subject: in.Subject}
}

func newReporterPayload(in *cellcastv1beta1.ReporterIdentity) *reporterPayload {
	if in == nil {
		return nil
	}
	return &reporterPayload{Issuer: in.Issuer, Subject: in.Subject}
}

// isReservedLabel reports whether key sits in cellcast's own label namespace.
func isReservedLabel(key string) bool {
	domain, _, ok := strings.Cut(key, "/")
	if !ok {
		return false
	}
	return domain == reservedLabelPrefix || strings.HasSuffix(domain, "."+reservedLabelPrefix)
}

// toCluster converts a validated registration into the CRD that is actually
// stored. Nothing in the payload reaches the object except through this
// function, so a field cannot be persisted without appearing here.
func (reg *clusterRegistration) toCluster(namespace string) *cellcastv1beta1.Cluster {
	state := cellcastv1beta1.ClusterState(reg.State)
	if state == "" {
		state = cellcastv1beta1.ClusterStateLive
	}

	return &cellcastv1beta1.Cluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      reg.Name,
			Namespace: namespace,
			Labels:    reg.Labels,
		},
		Spec: cellcastv1beta1.ClusterSpec{
			Endpoint:       reg.Endpoint,
			CABundle:       reg.CABundle,
			Provider:       cellcastv1beta1.Provider(reg.Provider),
			TrustConfigRef: cellcastv1beta1.TrustConfigReference{Name: reg.TrustConfigRef},
			Reporter:       reg.Reporter.toAPI(),
			State:          state,
		},
	}
}

func newClusterResponse(cl *cellcastv1beta1.Cluster) clusterResponse {
	return clusterResponse{
		Name:           cl.Name,
		Endpoint:       cl.Spec.Endpoint,
		CABundle:       cl.Spec.CABundle,
		Provider:       string(cl.Spec.Provider),
		TrustConfigRef: cl.Spec.TrustConfigRef.Name,
		Labels:         cl.Labels,
		State:          string(cl.Spec.State),
		Reporter:       newReporterPayload(cl.Spec.Reporter),
		ObservedState:  string(cl.Status.ObservedState),
		StateSince:     stateSince(cl),
		CreatedAt:      cl.CreationTimestamp.Time,
	}
}

func stateSince(cl *cellcastv1beta1.Cluster) *time.Time {
	if cl.Status.StateSince == nil {
		return nil
	}
	return &cl.Status.StateSince.Time
}

// handleRegisterCluster serves POST /api/v1/clusters.
//
// Registering a cell is a privileged action: whoever can do it can point
// cellcast at an endpoint they control and attract real deploys to it. The hub
// writes with its own ServiceAccount, so the API server's RBAC sees the hub and
// not the caller; the control on this route is the registry admin list
// (docs/threat-model.md T-04). The endpoint is not probed for reachability,
// because doing so would make the hub issue outbound requests to a URL the
// caller chose.
func (s *Server) handleRegisterCluster(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeRegistryWrite(w, r, audit.EventRegister, "") {
		return
	}
	if s.k8s == nil {
		writeError(w, http.StatusServiceUnavailable, "registry unavailable")
		return
	}

	reg, err := decodeRegistration(w, r)
	if err == nil {
		err = reg.validate()
	}
	if err != nil {
		// The reason is built from field names and fixed strings, never from
		// payload values, so it is safe to log (T-05).
		s.log.WarnContext(r.Context(), "cluster registration rejected",
			slog.String("request_id", requestIDFrom(r.Context())),
			slog.String("reason", err.Error()),
		)
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	cl := reg.toCluster(s.cfg.Namespace)
	if err := s.k8s.Create(r.Context(), cl); err != nil {
		if apierrors.IsAlreadyExists(err) {
			writeError(w, http.StatusConflict, "a cluster with that name is already registered")
			return
		}
		s.log.ErrorContext(r.Context(), "storing cluster registration failed",
			slog.String("request_id", requestIDFrom(r.Context())),
			slog.String("cluster", cl.Name),
			slog.Any("error", err),
		)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	s.recordRegistryWrite(r.Context(), audit.EventRegister, audit.OutcomeGranted, cl.Name)
	s.log.InfoContext(r.Context(), "cluster registered",
		slog.String("request_id", requestIDFrom(r.Context())),
		slog.String("cluster", cl.Name),
		slog.String("provider", string(cl.Spec.Provider)),
		slog.String("state", string(cl.Spec.State)),
	)
	writeJSON(w, http.StatusCreated, newClusterResponse(cl))
}

// handleListClusters serves GET /api/v1/clusters.
//
// Filtering uses Kubernetes label selector syntax rather than a bespoke query
// language, so `?labelSelector=env=prd,group=devstacks` means exactly what the
// equivalent `kubectl get -l` means.
func (s *Server) handleListClusters(w http.ResponseWriter, r *http.Request) {
	if s.k8s == nil {
		writeError(w, http.StatusServiceUnavailable, "registry unavailable")
		return
	}

	selector := labels.Everything()
	if raw := r.URL.Query().Get("labelSelector"); raw != "" {
		parsed, err := labels.Parse(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "labelSelector is not a valid Kubernetes label selector")
			return
		}
		selector = parsed
	}

	var list cellcastv1beta1.ClusterList
	err := s.k8s.List(r.Context(), &list,
		client.InNamespace(s.cfg.Namespace),
		client.MatchingLabelsSelector{Selector: selector},
	)
	if err != nil {
		s.log.ErrorContext(r.Context(), "listing clusters failed",
			slog.String("request_id", requestIDFrom(r.Context())),
			slog.Any("error", err),
		)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	out := make([]clusterResponse, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, newClusterResponse(&list.Items[i]))
	}

	// Wrapped in an object rather than returned as a bare array so that
	// pagination can be added without breaking every existing client.
	writeJSON(w, http.StatusOK, map[string]any{"clusters": out})
}

// handleGetCluster serves GET /api/v1/clusters/{name}.
//
// Present so that a caller can read back the state it just set without listing
// the whole fleet, which is both wasteful and a wider disclosure than the
// question needs.
func (s *Server) handleGetCluster(w http.ResponseWriter, r *http.Request) {
	if s.k8s == nil {
		writeError(w, http.StatusServiceUnavailable, "registry unavailable")
		return
	}

	var cl cellcastv1beta1.Cluster
	key := client.ObjectKey{Namespace: s.cfg.Namespace, Name: r.PathValue("name")}
	if err := s.k8s.Get(r.Context(), key, &cl); err != nil {
		if apierrors.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "no such cluster")
			return
		}
		s.log.ErrorContext(r.Context(), "reading cluster failed",
			slog.String("request_id", requestIDFrom(r.Context())),
			slog.Any("error", err),
		)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	writeJSON(w, http.StatusOK, newClusterResponse(&cl))
}
