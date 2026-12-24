package cleanup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	coordinationv1client "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
)

// ErrLeaseLost is a cleanup command that lost the controller's lease part-way, so it wrote nothing more.
var ErrLeaseLost = errors.New("lost the controller's lease")

// lease is the lease the controller's replicas lead with, taken by the cleanup command with client-go's leader
// election, the library controller-runtime's own uses, at the manager's timings.
type lease struct {
	config leaderelection.LeaderElectionConfig
	name   string
	logger *slog.Logger
}

// newLease returns the Lease named by the leader election id in the controller's namespace, taken even with leader
// election off, so two cleanup runs never overlap.
func newLease(
	restConfig *rest.Config,
	namespace kube.Namespace,
	election kube.LeaderElectionConfig,
	settings kube.Settings,
	logger *slog.Logger,
) (*lease, error) {
	duration, renew, retry := leaseTimings(settings)

	// As controller-runtime does, a hung request times out within the renew deadline instead of losing the lease.
	cfg := rest.AddUserAgent(rest.CopyConfig(restConfig), "leader-election")
	cfg.Timeout = max(renew/2, time.Second)

	client, err := coordinationv1client.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("creating the lease client: %w", err)
	}

	host, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("naming the lease holder: %w", err)
	}

	name := cmp.Or(election.ID, kube.DefaultLeaderElectionID)

	return &lease{
		config: leaderelection.LeaderElectionConfig{
			Lock: &resourcelock.LeaseLock{
				LeaseMeta:  metav1.ObjectMeta{Namespace: string(namespace), Name: name},
				Client:     client,
				LockConfig: resourcelock.ResourceLockConfig{Identity: host + "_" + string(uuid.NewUUID())},
			},
			LeaseDuration:   duration,
			RenewDeadline:   renew,
			RetryPeriod:     retry,
			ReleaseOnCancel: true,
			Name:            name,
		},
		name:   name,
		logger: logger,
	}, nil
}

// hold waits for the lease, runs work while holding it and releases it once work returns. Losing the lease cancels
// work's context and fails the run with [ErrLeaseLost]; ctx ending, before or after the lease is taken, returns its
// cause. Work runs on this goroutine only, so nothing it does outlives hold.
func (l *lease) hold(ctx context.Context, work func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The elector starts its leading callback on a goroutine of its own and may return before it runs, so the
	// callback only hands its context over, never blocking, and work runs here.
	leading := make(chan context.Context, 1)
	config := l.config
	config.Callbacks = leaderelection.LeaderCallbacks{
		OnStartedLeading: func(leadCtx context.Context) { leading <- leadCtx },
		OnStoppedLeading: func() {},
	}

	elector, err := leaderelection.NewLeaderElector(config)
	if err != nil {
		return fmt.Errorf("creating the lease's elector: %w", err)
	}

	elected := make(chan struct{})

	go func() {
		defer close(elected)

		elector.Run(ctx)
	}()

	// Waits for the elector to release the lease, whatever ends the run.
	defer func() {
		cancel()
		<-elected
	}()

	l.logger.InfoContext(ctx, "waiting for the controller's lease; the controller must stop first",
		slog.String("lease", l.name))

	select {
	case leadCtx := <-leading:
		l.logger.InfoContext(ctx, "holding the controller's lease", slog.String("lease", l.name))

		err = work(leadCtx)

		switch {
		case ctx.Err() != nil:
			return context.Cause(ctx)
		case leadCtx.Err() != nil:
			return ErrLeaseLost
		default:
			return err
		}
	case <-elected:
		// The elector stops trying only once ctx ends, or once it has lost a lease it held.
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}

		return ErrLeaseLost
	}
}
