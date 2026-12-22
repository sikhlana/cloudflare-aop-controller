package kube

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"go.uber.org/fx"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"go.saifmahmud.name/pkg/http/httphealth"
)

var (
	// ErrManagerNotRunning is a readiness failure before the manager has started its caches, or once it's stopping.
	ErrManagerNotRunning = errors.New("manager not running")

	// ErrCacheNotSynced is a readiness failure while an informer the controller asked for hasn't synced.
	ErrCacheNotSynced = errors.New("caches not synced")
)

// CacheCheckParams is what NewCacheCheck takes from the graph.
type CacheCheckParams struct {
	fx.In

	Manager manager.Manager
}

// NewCacheCheck returns the readiness check on the manager's caches, which passes on every replica, leader or not,
// once its caches have synced. It fails before the manager starts and from the moment it starts stopping: it adds a
// runnable to the manager, run on every replica, that follows the manager's run, since a stopped cache still reports
// itself synced.
func NewCacheCheck(p CacheCheckParams) (httphealth.CheckFunc, error) {
	c := &cacheCheck{cache: p.Manager.GetCache()}

	if err := p.Manager.Add(c); err != nil {
		return nil, fmt.Errorf("adding the cache check to the manager: %w", err)
	}

	return c.check, nil
}

type cacheCheck struct {
	cache   cache.Cache
	running atomic.Bool
}

// Start marks the manager running until its context ends. The manager starts it once its caches have synced.
func (c *cacheCheck) Start(ctx context.Context) error {
	c.running.Store(true)
	<-ctx.Done()
	c.running.Store(false)

	return nil
}

// NeedLeaderElection is false, so every replica runs it.
func (*cacheCheck) NeedLeaderElection() bool {
	return false
}

func (c *cacheCheck) check(ctx context.Context) error {
	if !c.running.Load() {
		return ErrManagerNotRunning
	}

	if !c.cache.WaitForCacheSync(ctx) {
		return ErrCacheNotSynced
	}

	return nil
}
