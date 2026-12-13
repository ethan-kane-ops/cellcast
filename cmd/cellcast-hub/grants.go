package main

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/ethan-kane-ops/cellcast/internal/hub"
	"github.com/ethan-kane-ops/cellcast/internal/hub/grants"
	"github.com/ethan-kane-ops/cellcast/internal/hub/metrics"
)

// grantFlags configures agent grants (docs/agent-callers.md, ADR-019).
//
// Grants are always mounted. With no AgentPolicy in the hub's namespace every
// request is refused, and with no TrustConfig carrying spec.kubernetes.grants
// no cell can be targeted, so mounting them opens nothing by itself.
type grantFlags struct {
	rateLimit    float64
	burst        int
	reapInterval time.Duration
	retention    time.Duration

	slackSigningSecretFile string
	slackBotTokenFile      string
	slackChannel           string
	slackAPIURL            string
}

func defaultGrantFlags() grantFlags {
	d := grants.DefaultConfig()
	return grantFlags{
		rateLimit:    2,
		burst:        10,
		reapInterval: d.ReapInterval,
		retention:    d.Retention,
		slackAPIURL:  "https://slack.com/api",
	}
}

func (g *grantFlags) addFlags(f *pflag.FlagSet) {
	f.Float64Var(&g.rateLimit, "grant-rate-limit", g.rateLimit, "grant API requests a second one caller may make, per replica; 0 turns the limit off")
	f.IntVar(&g.burst, "grant-burst", g.burst, "grant API requests one caller may make at once before the rate limit applies")
	f.DurationVar(&g.reapInterval, "grant-reap-interval", g.reapInterval, "how often the leader expires grants and removes ended ones from their cells")
	f.DurationVar(&g.retention, "grant-retention", g.retention, "how long a finished grant record is kept for reading")
	f.StringVar(&g.slackSigningSecretFile, "slack-signing-secret-file", "", "file holding the Slack app's signing secret; set to accept approvals from Slack")
	f.StringVar(&g.slackBotTokenFile, "slack-bot-token-file", "", "file holding the Slack bot token used to post approval requests")
	f.StringVar(&g.slackChannel, "slack-channel", "", "Slack channel approval requests are posted to")
	f.StringVar(&g.slackAPIURL, "slack-api-url", g.slackAPIURL, "Slack Web API base URL")
}

// build wires the grant service into the manager and returns the server
// options that mount it.
func (g *grantFlags) build(mgr manager.Manager, cfg hub.Config, connect grants.Connector, log *slog.Logger) ([]hub.Option, error) {
	grantMetrics, err := metrics.NewGrants(ctrlmetrics.Registry)
	if err != nil {
		return nil, fmt.Errorf("registering grant metrics: %w", err)
	}

	opts := []grants.Option{
		grants.WithNotifiers(grantMetrics),
		grants.WithSweepObserver(grantMetrics.SetStale),
	}
	var serverOpts []hub.Option

	if g.slackSigningSecretFile != "" {
		secret, err := readSecretFile(g.slackSigningSecretFile)
		if err != nil {
			return nil, err
		}
		serverOpts = append(serverOpts, hub.WithSlackCallbacks(secret))
	}
	if g.slackBotTokenFile != "" {
		if g.slackChannel == "" {
			return nil, fmt.Errorf("--slack-bot-token-file needs --slack-channel")
		}
		token, err := readSecretFile(g.slackBotTokenFile)
		if err != nil {
			return nil, err
		}
		opts = append(opts, grants.WithApprovers(&grants.SlackApprover{
			APIURL: g.slackAPIURL, BotToken: string(token), Channel: g.slackChannel,
		}))
	}

	// Grants are read uncached: a decision taken against a cached grant is
	// taken against a phase that may already have changed. Policies, cells
	// and trust configuration come from the cache like everything else.
	svc := grants.New(mgr.GetClient(), mgr.GetAPIReader(), connect, nil, grants.Config{
		Namespace:    cfg.Namespace,
		TokenCeiling: cfg.TokenTTLCeiling,
		ReapInterval: g.reapInterval,
		SweepEvery:   grants.DefaultConfig().SweepEvery,
		Retention:    g.retention,
	}, log, opts...)

	// The reaper is a leader-elected runnable: one replica expires grants and
	// cleans cells, on the same lease the reconcilers hold.
	if err := mgr.Add(svc); err != nil {
		return nil, fmt.Errorf("adding the grant reaper: %w", err)
	}
	return append(serverOpts, hub.WithGrants(svc, g.rateLimit, g.burst)), nil
}

// readSecretFile reads a mounted secret. The contents never reach an error.
func readSecretFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	v := strings.TrimSpace(string(raw))
	if v == "" {
		return nil, fmt.Errorf("%s is empty", path)
	}
	return []byte(v), nil
}
