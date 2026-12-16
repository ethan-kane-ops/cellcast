package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Cell is one registered cell as GET /api/v1/clusters returns it.
//
// A local mirror of the hub's wire type rather than the Cluster CRD: the
// response is the API's contract, not the stored object, and conditions are
// not part of it.
type Cell struct {
	Name           string            `json:"name"`
	Endpoint       string            `json:"endpoint"`
	CABundle       []byte            `json:"caBundle,omitempty"`
	Provider       string            `json:"provider"`
	TrustConfigRef string            `json:"trustConfigRef"`
	Labels         map[string]string `json:"labels,omitempty"`
	State          string            `json:"state"`
	Reporter       *Reporter         `json:"reporter,omitempty"`
	// ObservedState is the state the hub is acting on, which trails State
	// while a drain delay runs. Empty until the hub has reconciled the cell.
	ObservedState string     `json:"observedState,omitempty"`
	StateSince    *time.Time `json:"stateSince,omitempty"`
	CreatedAt     time.Time  `json:"createdAt"`
}

// Reporter is the identity allowed to report capacity for a cell.
type Reporter struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

// CellCapacity is one cell's entry in the hub's capacity index.
type CellCapacity struct {
	Cell   string `json:"cell"`
	Health string `json:"health"`
	// Utilisation is meaningful only when Health is Fresh.
	Utilisation            float64   `json:"utilisation"`
	ObservedAt             time.Time `json:"observedAt"`
	Nodes                  int       `json:"nodes"`
	CPUMilliAllocatable    int64     `json:"cpuMilliAllocatable"`
	CPUMilliCommitted      int64     `json:"cpuMilliCommitted"`
	MemoryBytesAllocatable int64     `json:"memoryBytesAllocatable"`
	MemoryBytesCommitted   int64     `json:"memoryBytesCommitted"`
	Pods                   int       `json:"pods"`
	PodCapacity            int       `json:"podCapacity"`
}

// Capacity is the hub's capacity index, as the replica that answered holds it.
type Capacity struct {
	Cells []CellCapacity `json:"cells"`
	// StalenessWindow is how long a report stays Fresh.
	StalenessWindow string `json:"stalenessWindow"`
}

// healthFresh is the one capacity health the hub scores on.
const healthFresh = "Fresh"

// Cells lists registered cells, filtered by a Kubernetes label selector when
// one is given, or reads one cell when name is set.
func (c *Client) Cells(ctx context.Context, name, selector string) ([]Cell, error) {
	if name != "" {
		var cell Cell
		if err := c.get(ctx, "/api/v1/clusters/"+url.PathEscape(name), nil, &cell); err != nil {
			return nil, err
		}
		return []Cell{cell}, nil
	}

	var query url.Values
	if selector != "" {
		query = url.Values{"labelSelector": {selector}}
	}
	var list struct {
		Clusters []Cell `json:"clusters"`
	}
	if err := c.get(ctx, "/api/v1/clusters", query, &list); err != nil {
		return nil, err
	}
	return list.Clusters, nil
}

// Capacity reads the hub's capacity index.
func (c *Client) Capacity(ctx context.Context) (*Capacity, error) {
	var out Capacity
	if err := c.get(ctx, "/api/v1/capacity", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// get performs an authenticated GET and decodes a 200 into out.
func (c *Client) get(ctx context.Context, path string, query url.Values, out any) error {
	target := c.hub + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)

	resp, err := c.http.Do(req)
	if err != nil {
		// The URL, never the headers: the bearer token cannot reach this.
		return fmt.Errorf("calling the hub: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	c.warnOnSkew(resp)

	if resp.StatusCode != http.StatusOK {
		var body struct {
			Error string `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.Error == "" {
			return fmt.Errorf("hub returned %s", resp.Status)
		}
		return fmt.Errorf("hub returned %s: %s", resp.Status, body.Error)
	}

	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decoding response: %w", err)
	}
	return nil
}

// hubFlags are the connection flags every read command shares with place.
type hubFlags struct {
	hub       string
	tokenFile string
	timeout   time.Duration
	jsonOut   bool
}

func (h *hubFlags) register(f *pflag.FlagSet) {
	f.StringVar(&h.hub, "hub", os.Getenv("CELLCAST_HUB"), "hub base URL (or set CELLCAST_HUB)")
	f.StringVar(&h.tokenFile, "token-file", "", "file holding the caller's identity token (or set CELLCAST_TOKEN)")
	f.DurationVar(&h.timeout, "timeout", 30*time.Second, "how long to wait for the hub")
	f.BoolVar(&h.jsonOut, "json", false, "emit the hub's answer as JSON")
}

func (h *hubFlags) client() (*Client, error) {
	return NewClient(h.hub, h.tokenFile, h.timeout)
}

func newCellsCmd() *cobra.Command {
	var (
		flags    hubFlags
		selector string
	)

	cmd := &cobra.Command{
		Use:   "cells [name]",
		Short: "List the cells registered with the hub",
		Long: `List the cells registered with the hub: the state each was set to, the state
the hub is acting on, its provider, endpoint and labels.

Authenticated with the same identity token as place. Any caller the hub
authenticates may read the registry; it holds no credential material.

How loaded each cell is lives in the hub's memory rather than in the registry,
and is what cellcast capacity prints.`,
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			var name string
			if len(args) == 1 {
				name = args[0]
			}
			if name != "" && selector != "" {
				return errors.New("--selector filters a list; it cannot be combined with a cell name")
			}

			client, err := flags.client()
			if err != nil {
				return err
			}
			cells, err := client.Cells(cmd.Context(), name, selector)
			if err != nil {
				return err
			}
			if flags.jsonOut {
				return writeIndentedJSON(cmd.OutOrStdout(), struct {
					Cells []Cell `json:"cells"`
				}{cells})
			}
			return writeCellTable(cmd.OutOrStdout(), cells)
		},
	}

	f := cmd.Flags()
	flags.register(f)
	f.StringVarP(&selector, "selector", "l", "", "Kubernetes label selector, for example env=prod,region in (euw1,euw2)")
	return cmd
}

func newCapacityCmd() *cobra.Command {
	var flags hubFlags

	cmd := &cobra.Command{
		Use:   "capacity",
		Short: "Show how loaded each cell is, as the hub scores it",
		Long: `Show the hub's capacity index: each cell's utilisation, what it has committed
against what it can allocate, and when its agent last reported.

Capacity is deliberately not a custom resource, so kubectl cannot show it. This
is the view placement scores on. A cell whose health is Unknown has not reported
within the staleness window and is excluded from placement rather than treated
as empty. A registered cell missing from this list has never reported at all;
cellcast cells lists what is registered.

Authenticated with the same identity token as place.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := flags.client()
			if err != nil {
				return err
			}
			capacity, err := client.Capacity(cmd.Context())
			if err != nil {
				return err
			}
			if flags.jsonOut {
				return writeIndentedJSON(cmd.OutOrStdout(), capacity)
			}
			return writeCapacityTable(cmd.OutOrStdout(), capacity, time.Now())
		},
	}

	flags.register(cmd.Flags())
	return cmd
}

func writeCellTable(w io.Writer, cells []Cell) error {
	if len(cells) == 0 {
		_, err := fmt.Fprintln(w, "no cells are registered with this hub")
		return err
	}

	return writeTable(w, func(table *lineWriter) {
		table.printf("NAME\tSTATE\tOBSERVED\tPROVIDER\tENDPOINT\tLABELS\n")
		for _, c := range cells {
			observed := c.ObservedState
			if observed == "" {
				observed = "-"
			}
			table.printf("%s\t%s\t%s\t%s\t%s\t%s\n",
				c.Name, c.State, observed, c.Provider, c.Endpoint, formatLabels(c.Labels))
		}
	})
}

func writeCapacityTable(w io.Writer, capacity *Capacity, now time.Time) error {
	out := &lineWriter{w: w}
	if len(capacity.Cells) == 0 {
		out.printf("no cell has reported capacity to this hub\n")
		return out.err
	}

	err := writeTable(w, func(table *lineWriter) {
		table.printf("CELL\tHEALTH\tUTILISATION\tCPU\tMEMORY\tPODS\tNODES\tREPORTED\n")
		for _, c := range capacity.Cells {
			// The hub keeps the last numbers of a cell that went quiet, and
			// scores none of them. Printing its utilisation would invite
			// reading it as current.
			util := "-"
			if c.Health == healthFresh {
				util = fmt.Sprintf("%.0f%%", c.Utilisation*100)
			}
			table.printf("%s\t%s\t%s\t%s/%s\t%s/%s\t%d/%d\t%d\t%s ago\n",
				c.Cell, c.Health, util,
				formatCores(c.CPUMilliCommitted), formatCores(c.CPUMilliAllocatable),
				formatGiB(c.MemoryBytesCommitted), formatGiB(c.MemoryBytesAllocatable),
				c.Pods, c.PodCapacity, c.Nodes,
				now.Sub(c.ObservedAt).Round(time.Second))
		}
	})
	if err != nil {
		return err
	}

	out.printf("\na cell not heard from within %s is Unknown and excluded from placement\n", capacity.StalenessWindow)
	return out.err
}

// writeTable renders rows through a tabwriter and reports the first write or
// flush error, so a closed pipe is not mistaken for success.
func writeTable(w io.Writer, rows func(*lineWriter)) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	table := &lineWriter{w: tw}
	rows(table)
	if err := tw.Flush(); err != nil && table.err == nil {
		table.err = err
	}
	return table.err
}

// formatLabels prints labels sorted, so two runs diff cleanly.
func formatLabels(labels map[string]string) string {
	if len(labels) == 0 {
		return "-"
	}
	pairs := make([]string, 0, len(labels))
	for k, v := range labels {
		pairs = append(pairs, k+"="+v)
	}
	slices.Sort(pairs)
	return strings.Join(pairs, ",")
}

func formatCores(milli int64) string {
	return fmt.Sprintf("%.1f", float64(milli)/1000)
}

func formatGiB(bytes int64) string {
	return fmt.Sprintf("%.1fGi", float64(bytes)/(1<<30))
}
