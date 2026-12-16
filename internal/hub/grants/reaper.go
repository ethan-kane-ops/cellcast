package grants

import (
	"context"
	"log/slog"
	"regexp"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	cellcastv1beta1 "github.com/ethan-kane-ops/cellcast/api/v1beta1"
	"github.com/ethan-kane-ops/cellcast/internal/hub/audit"
)

var grantNamePattern = regexp.MustCompile(`^g-[a-z2-7]{20}$`)

// reaper is who the trail names for the transitions nobody asked for.
var reaper = Caller{}

// Start runs the reaper until ctx ends. It satisfies controller-runtime's
// Runnable, and NeedLeaderElection keeps it to one replica, the same lease the
// reconcilers hold (docs/architecture.md ADR-011).
func (s *Service) Start(ctx context.Context) error {
	interval := s.cfg.ReapInterval
	if interval <= 0 {
		interval = DefaultConfig().ReapInterval
	}
	every := max(s.cfg.SweepEvery, 1)

	t := time.NewTicker(interval)
	defer t.Stop()
	for n := 0; ; n++ {
		s.Reap(ctx)
		if n%every == 0 {
			s.Sweep(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (s *Service) NeedLeaderElection() bool { return true }

// Reap expires grants whose time is up and removes the objects of every grant
// that has ended.
func (s *Service) Reap(ctx context.Context) {
	var grants cellcastv1beta1.CredentialGrantList
	if err := s.live.List(ctx, &grants, client.InNamespace(s.cfg.Namespace)); err != nil {
		s.log.WarnContext(ctx, "listing grants to reap failed", slog.Any("error", err))
		return
	}
	now := s.now()
	for i := range grants.Items {
		g := &grants.Items[i]
		switch {
		case g.DeletionTimestamp != nil || g.Status.Phase.Terminal():
			if hasFinalizer(g) {
				s.finish(ctx, g)
				continue
			}
			if g.Status.Phase.Terminal() && now.Sub(g.CreationTimestamp.Time) > s.cfg.Retention+g.Spec.TTL.Duration {
				if err := s.hub.Delete(ctx, g); client.IgnoreNotFound(err) != nil {
					s.log.WarnContext(ctx, "deleting a finished grant failed", slog.String("grant", g.Name), slog.Any("error", err))
				}
			}
		case g.Status.Phase == cellcastv1beta1.GrantPending && s.pendingExpired(g),
			g.Status.Phase == cellcastv1beta1.GrantIssued && g.Status.ExpiresAt != nil && !now.Before(g.Status.ExpiresAt.Time):
			s.expire(ctx, g)
		}
	}
}

func (s *Service) expire(ctx context.Context, g *cellcastv1beta1.CredentialGrant) {
	was := g.Status.Phase
	out, err := s.updateStatusRetry(ctx, g.Name, func(g *cellcastv1beta1.CredentialGrant) error {
		if g.Status.Phase != was {
			return errAlreadyDecided
		}
		g.Status.Phase = cellcastv1beta1.GrantExpired
		return nil
	})
	if err != nil {
		return
	}
	d := &audit.GrantDetail{}
	r := s.base(reaper, audit.EventGrantExpire, audit.OutcomeGranted, d)
	fill(&r, d, out)
	s.audit.Record(ctx, r)
	s.finish(ctx, out)
}

// finish removes a grant's objects from its cell and then its finalizer. A
// failure leaves the finalizer, so the next run tries again and the record
// stays visible as unfinished.
func (s *Service) finish(ctx context.Context, g *cellcastv1beta1.CredentialGrant) {
	if !hasFinalizer(g) {
		return
	}
	d := &audit.GrantDetail{}
	r := s.base(reaper, audit.EventGrantCleanup, audit.OutcomeGranted, d)
	fill(&r, d, g)

	err := s.cleanupSpoke(ctx, g)
	if err != nil {
		r.Outcome, r.Error = audit.OutcomeRefused, err.Error()
		s.audit.Record(ctx, r)
		return
	}
	for range 3 {
		var cur cellcastv1beta1.CredentialGrant
		if err = s.live.Get(ctx, client.ObjectKeyFromObject(g), &cur); err != nil {
			break
		}
		controllerutil.RemoveFinalizer(&cur, finalizer)
		if err = s.hub.Update(ctx, &cur); !apierrors.IsConflict(err) {
			break
		}
	}
	if client.IgnoreNotFound(err) != nil {
		r.Outcome, r.Error = audit.OutcomeRefused, err.Error()
	}
	s.audit.Record(ctx, r)
}

func (s *Service) cleanupSpoke(ctx context.Context, g *cellcastv1beta1.CredentialGrant) error {
	var cell cellcastv1beta1.Cluster
	if err := s.hub.Get(ctx, client.ObjectKey{Namespace: s.cfg.Namespace, Name: g.Spec.Cell}, &cell); err != nil {
		if apierrors.IsNotFound(err) {
			// Deregistered: the hub can no longer reach it, and nothing it
			// does here can change that. The cell's own sweep is gone with
			// it, which is stated in the threat model (T-15).
			s.log.WarnContext(ctx, "grant's cell is no longer registered; nothing to clean", slog.String("grant", g.Name))
			return nil
		}
		return err
	}
	var trust cellcastv1beta1.TrustConfig
	if err := s.hub.Get(ctx, client.ObjectKey{Namespace: s.cfg.Namespace, Name: cell.Spec.TrustConfigRef.Name}, &trust); err != nil {
		return err
	}
	saNS := g.Status.ServiceAccountNamespace
	if saNS == "" && trust.Spec.Kubernetes != nil && trust.Spec.Kubernetes.Grants != nil {
		saNS = trust.Spec.Kubernetes.Grants.Namespace
	}
	cs, err := s.connect(ctx, &cell, &trust)
	if err != nil {
		return err
	}
	return cleanup(ctx, cs, g.Name, saNS, g.Spec.Namespace)
}

// Sweep removes grant objects past their expiry from every cell that accepts
// grants, whatever the hub's records say.
func (s *Service) Sweep(ctx context.Context) {
	var cells cellcastv1beta1.ClusterList
	if err := s.hub.List(ctx, &cells, client.InNamespace(s.cfg.Namespace)); err != nil {
		s.log.WarnContext(ctx, "listing cells to sweep failed", slog.Any("error", err))
		return
	}
	total := 0
	for i := range cells.Items {
		cell := &cells.Items[i]
		var trust cellcastv1beta1.TrustConfig
		if err := s.hub.Get(ctx, client.ObjectKey{Namespace: s.cfg.Namespace, Name: cell.Spec.TrustConfigRef.Name}, &trust); err != nil {
			continue
		}
		if trust.Spec.Kubernetes == nil || trust.Spec.Kubernetes.Grants == nil {
			continue
		}
		cs, err := s.connect(ctx, cell, &trust)
		if err != nil {
			s.log.WarnContext(ctx, "reaching a cell to sweep failed", slog.String("cell", cell.Name), slog.Any("error", err))
			continue
		}
		n, err := sweep(ctx, cs, trust.Spec.Kubernetes.Grants.Namespace, s.now())
		total += n
		if err != nil {
			s.log.WarnContext(ctx, "sweeping a cell failed", slog.String("cell", cell.Name), slog.Any("error", err))
		}
	}
	if s.onSweep != nil {
		s.onSweep(total)
	}
}
