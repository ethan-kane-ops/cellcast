package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/refusal"
)

// grantView is a grant as the hub returns it.
type grantView struct {
	ID            string                           `json:"id"`
	Phase         string                           `json:"phase"`
	Policy        string                           `json:"policy"`
	Cell          string                           `json:"cell"`
	Namespace     string                           `json:"namespace"`
	Rules         []cellcastv1beta1.ResourceRule   `json:"rules"`
	TTL           string                           `json:"ttl"`
	NeedsApproval bool                             `json:"needsApproval"`
	Sensitive     bool                             `json:"sensitive"`
	Requester     cellcastv1beta1.ApproverIdentity `json:"requester"`
	Reason        string                           `json:"reason"`
	IncidentRef   string                           `json:"incidentRef"`
	Decisions     []cellcastv1beta1.GrantDecision  `json:"decisions"`
	PendingUntil  *time.Time                       `json:"pendingUntil"`
	ExpiresAt     *time.Time                       `json:"expiresAt"`
	Fetches       int32                            `json:"fetches"`
}

type grantOpts struct {
	hub, tokenFile string
	timeout        time.Duration
}

func (o *grantOpts) addFlags(cmd *cobra.Command) {
	f := cmd.PersistentFlags()
	f.StringVar(&o.hub, "hub", os.Getenv("CELLCAST_HUB"), "hub base URL (or set CELLCAST_HUB)")
	f.StringVar(&o.tokenFile, "token-file", "", "file holding the caller's identity token (or set CELLCAST_TOKEN)")
	f.DurationVar(&o.timeout, "timeout", 30*time.Second, "how long to wait for the hub")
}

func (o *grantOpts) client() (*Client, error) { return NewClient(o.hub, o.tokenFile, o.timeout) }

// newGrantCmd is the agent side: ask for a grant, wait for it, fetch it.
func newGrantCmd() *cobra.Command {
	opts := &grantOpts{}
	cmd := &cobra.Command{
		Use:   "grant",
		Short: "Request, inspect and use agent credential grants",
		Long: `An agent asks the hub for verb-scoped access to one namespace in one cell.
Read rules can be issued at once; anything else waits for a human approver
(cellcast approve). See docs/agent-callers.md.`,
	}
	opts.addFlags(cmd)
	cmd.AddCommand(newGrantRequestCmd(opts), newGrantShowCmd(opts), newGrantListCmd(opts),
		newGrantCredentialCmd(opts), newGrantRevokeCmd(opts))
	return cmd
}

func newGrantRequestCmd(opts *grantOpts) *cobra.Command {
	var (
		cell, namespace, ttl, reason, incident, kubeconfig string
		rules                                              []string
		wait                                               time.Duration
	)
	cmd := &cobra.Command{
		Use:   "request",
		Short: "Ask for a grant",
		Example: `  cellcast grant request --cell prod-eu-1 --namespace payments \
    --rule ':pods,pods/log:get,list' --reason 'OOM loop on checkout'
  cellcast grant request --cell prod-eu-1 --namespace payments \
    --rule 'apps:deployments:patch' --wait 15m --kubeconfig grant.kubeconfig`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			parsed := make([]cellcastv1beta1.ResourceRule, 0, len(rules))
			for _, r := range rules {
				rule, err := parseRule(r)
				if err != nil {
					return err
				}
				parsed = append(parsed, rule)
			}
			c, err := opts.client()
			if err != nil {
				return err
			}
			var g grantView
			body := map[string]any{"cell": cell, "namespace": namespace, "rules": parsed,
				"ttl": ttl, "reason": reason, "incidentRef": incident}
			if err := c.do(cmd.Context(), http.MethodPost, "/api/v1/grants", body, &g); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "grant %s is %s\n", g.ID, g.Phase)

			if wait > 0 && g.Phase == string(cellcastv1beta1.GrantPending) {
				if err := c.await(cmd.Context(), &g, wait); err != nil {
					return err
				}
				_, _ = fmt.Fprintf(out, "grant %s is %s\n", g.ID, g.Phase)
			}
			if kubeconfig == "" || g.Phase != string(cellcastv1beta1.GrantIssued) {
				return nil
			}
			return c.fetch(cmd.Context(), out, g.ID, g.Cell, kubeconfig)
		},
	}
	f := cmd.Flags()
	f.StringVar(&cell, "cell", "", "the cell to act in (required)")
	f.StringVar(&namespace, "namespace", "", "the namespace to act in (required)")
	f.StringArrayVar(&rules, "rule", nil, "group:resources:verbs, comma-separated lists, an empty group for core (repeatable)")
	f.StringVar(&ttl, "ttl", "", "requested lifetime once issued, for example 15m; policy may grant less")
	f.StringVar(&reason, "reason", "", "why, shown to approvers as written")
	f.StringVar(&incident, "incident", "", "incident or ticket reference")
	f.DurationVar(&wait, "wait", 0, "wait this long for a pending grant to be decided")
	f.StringVar(&kubeconfig, "kubeconfig", "", "write a kubeconfig here once the grant is issued")
	_ = cmd.MarkFlagRequired("cell")
	_ = cmd.MarkFlagRequired("namespace")
	_ = cmd.MarkFlagRequired("rule")
	return cmd
}

// parseRule reads "group:resources:verbs". Validation is the hub's; this only
// splits.
func parseRule(s string) (cellcastv1beta1.ResourceRule, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 || parts[1] == "" || parts[2] == "" {
		return cellcastv1beta1.ResourceRule{}, fmt.Errorf("rule %q is not group:resources:verbs", s)
	}
	var verbs []cellcastv1beta1.GrantVerb
	for _, v := range strings.Split(parts[2], ",") {
		verbs = append(verbs, cellcastv1beta1.GrantVerb(v))
	}
	return cellcastv1beta1.ResourceRule{
		APIGroups: strings.Split(parts[0], ","),
		Resources: strings.Split(parts[1], ","),
		Verbs:     verbs,
	}, nil
}

func newGrantShowCmd(opts *grantOpts) *cobra.Command {
	return &cobra.Command{
		Use:   "show <id>",
		Short: "Show a grant: its scope first, then what the agent said",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := opts.client()
			if err != nil {
				return err
			}
			var g grantView
			if err := c.do(cmd.Context(), http.MethodGet, "/api/v1/grants/"+url.PathEscape(args[0]), nil, &g); err != nil {
				return err
			}
			printGrant(cmd.OutOrStdout(), &g)
			return nil
		},
	}
}

func newGrantListCmd(opts *grantOpts) *cobra.Command {
	var pending bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the grants you requested or may approve",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := opts.client()
			if err != nil {
				return err
			}
			path := "/api/v1/grants"
			if pending {
				path += "?phase=Pending"
			}
			var out struct {
				Grants []grantView `json:"grants"`
			}
			if err := c.do(cmd.Context(), http.MethodGet, path, nil, &out); err != nil {
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "ID\tPHASE\tCELL\tNAMESPACE\tREQUESTER\tRULES")
			for _, g := range out.Grants {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", g.ID, g.Phase, g.Cell, g.Namespace,
					g.Requester.Subject, strings.Join(renderRules(g.Rules), "; "))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&pending, "pending", false, "only grants waiting for a decision")
	return cmd
}

func newGrantCredentialCmd(opts *grantOpts) *cobra.Command {
	var kubeconfig string
	cmd := &cobra.Command{
		Use:   "credential <id>",
		Short: "Fetch a token for an issued grant into a kubeconfig",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := opts.client()
			if err != nil {
				return err
			}
			var g grantView
			if err := c.do(cmd.Context(), http.MethodGet, "/api/v1/grants/"+url.PathEscape(args[0]), nil, &g); err != nil {
				return err
			}
			return c.fetch(cmd.Context(), cmd.OutOrStdout(), g.ID, g.Cell, kubeconfig)
		},
	}
	cmd.Flags().StringVar(&kubeconfig, "kubeconfig", "grant.kubeconfig", "where to write the kubeconfig")
	return cmd
}

func newGrantRevokeCmd(opts *grantOpts) *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <id>",
		Short: "End a grant now; every token minted for it stops working",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return decide(cmd, opts, args[0], "revoke")
		},
	}
}

// newDecisionCmd is the approver side: cellcast approve and cellcast deny.
//
// The approver authenticates with their own OIDC identity token, from the
// identity provider the hub trusts for approvers. The hub, not this command,
// checks that they are listed and are not the requester.
func newDecisionCmd(verb string) *cobra.Command {
	opts := &grantOpts{}
	cmd := &cobra.Command{
		Use:   verb + " <id>",
		Short: strings.ToUpper(verb[:1]) + verb[1:] + " a pending agent grant",
		Long: `Run 'cellcast grant show <id>' first. It prints the scope the hub computed,
then the agent's own reason, which is unverified text.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return decide(cmd, opts, args[0], verb)
		},
	}
	opts.addFlags(cmd)
	return cmd
}

func decide(cmd *cobra.Command, opts *grantOpts, id, verb string) error {
	c, err := opts.client()
	if err != nil {
		return err
	}
	var g grantView
	if err := c.do(cmd.Context(), http.MethodPost, "/api/v1/grants/"+url.PathEscape(id)+"/"+verb, nil, &g); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "grant %s is %s\n", g.ID, g.Phase)
	return nil
}

func printGrant(w io.Writer, g *grantView) {
	_, _ = fmt.Fprintf(w, "Grant      %s (%s)\n", g.ID, g.Phase)
	_, _ = fmt.Fprintf(w, "Requester  %s\n", g.Requester.Subject)
	_, _ = fmt.Fprintf(w, "Cell       %s\nNamespace  %s\nLifetime   %s\nPolicy     %s\n", g.Cell, g.Namespace, g.TTL, g.Policy)
	if g.Sensitive {
		_, _ = fmt.Fprintln(w, "Sensitive  yes: writes to workloads or access to Secrets")
	}
	_, _ = fmt.Fprintln(w, "Rules")
	for _, r := range renderRules(g.Rules) {
		_, _ = fmt.Fprintf(w, "  %s\n", r)
	}
	_, _ = fmt.Fprintln(w, "Agent's reason (unverified)")
	_, _ = fmt.Fprintf(w, "  %q\n", g.Reason)
	if g.IncidentRef != "" {
		_, _ = fmt.Fprintf(w, "Incident (unverified)\n  %q\n", g.IncidentRef)
	}
	for _, d := range g.Decisions {
		_, _ = fmt.Fprintf(w, "Decision   %s by %s via %s at %s\n", d.Decision, d.Approver.Subject, d.Via, d.At.UTC().Format(time.RFC3339))
	}
}

func renderRules(rules []cellcastv1beta1.ResourceRule) []string {
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		verbs := make([]string, len(r.Verbs))
		for i, v := range r.Verbs {
			verbs[i] = string(v)
		}
		groups := make([]string, len(r.APIGroups))
		for i, g := range r.APIGroups {
			groups[i] = g
			if g == "" {
				groups[i] = "core"
			}
		}
		out = append(out, fmt.Sprintf("%s %s/%s", strings.Join(verbs, ","), strings.Join(groups, ","), strings.Join(r.Resources, ",")))
	}
	return out
}

// await polls a pending grant until it is decided or the wait runs out.
func (c *Client) await(ctx context.Context, g *grantView, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for g.Phase == string(cellcastv1beta1.GrantPending) {
		select {
		case <-ctx.Done():
			return fmt.Errorf("grant %s is still pending after %s", g.ID, wait)
		case <-t.C:
		}
		if err := c.do(ctx, http.MethodGet, "/api/v1/grants/"+url.PathEscape(g.ID), nil, g); err != nil {
			return err
		}
	}
	return nil
}

// fetch mints a token for an issued grant and writes it to a kubeconfig. The
// token is never printed.
func (c *Client) fetch(ctx context.Context, out io.Writer, id, cell, path string) error {
	var cred Credential
	if err := c.do(ctx, http.MethodPost, "/api/v1/grants/"+url.PathEscape(id)+"/credential", nil, &cred); err != nil {
		return err
	}
	if err := writeKubeconfig(path, cell, &cred); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "wrote %s, valid until %s\n", path, cred.ExpiresAt.UTC().Format(time.RFC3339))
	return nil
}

// do calls the hub and decodes the answer, or returns the refusal.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding request: %w", err)
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.hub+path, r)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("calling the hub: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		ref := &Refusal{Status: resp.StatusCode}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(ref); err != nil || ref.Reason == "" {
			ref.Reason = refusal.Unknown
			ref.Message = fmt.Sprintf("hub returned %s", resp.Status)
		}
		return ref
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("decoding response: %w", err)
	}
	return nil
}
