package cloudflare

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"golang.org/x/time/rate"
)

// lane orders the calls waiting on the rate limit.
type lane int

const (
	// changeLane holds the calls a change needs: reads before a claim or void, link writes, uploads and deletes.
	changeLane lane = iota

	// periodicLane holds adopted re-checks and resync reads, served only when no change-driven call waits.
	periodicLane

	lanes = iota
)

type laneKey struct{}

// Periodic marks the calls made with ctx as periodic re-reads, adopted re-checks and resyncs, which wait behind every
// change-driven call queued on the rate limit. Calls are change-driven unless marked.
func Periodic(ctx context.Context) context.Context {
	return context.WithValue(ctx, laneKey{}, periodicLane)
}

// IsPeriodic reports whether Periodic marked ctx, so the calls made with it wait behind change-driven ones.
func IsPeriodic(ctx context.Context) bool {
	return laneOf(ctx) == periodicLane
}

func laneOf(ctx context.Context) lane {
	if l, ok := ctx.Value(laneKey{}).(lane); ok {
		return l
	}

	return changeLane
}

// gate paces requests through a token bucket with a burst of one. One waiter at a time holds the gate and waits for
// the next token; when it's taken, the gate passes to the first change-driven waiter, else the first periodic one.
type gate struct {
	limiter *rate.Limiter

	mu      sync.Mutex
	held    bool
	waiting [lanes][]*waiter
}

type waiter struct {
	ready    chan struct{}
	promoted bool
}

func newGate(rps float64) *gate {
	return &gate{limiter: rate.NewLimiter(rate.Limit(rps), 1)}
}

// wait returns once the caller may send a request, or with ctx's error, or the limiter's when the next token would
// come after ctx's deadline.
func (g *gate) wait(ctx context.Context, l lane) error {
	w := &waiter{ready: make(chan struct{})}

	g.mu.Lock()
	g.waiting[l] = append(g.waiting[l], w)
	g.promoteLocked()
	g.mu.Unlock()

	select {
	case <-w.ready:
	case <-ctx.Done():
		g.mu.Lock()
		defer g.mu.Unlock()

		if w.promoted {
			g.held = false
			g.promoteLocked()
		} else {
			g.waiting[l] = slices.DeleteFunc(g.waiting[l], func(o *waiter) bool { return o == w })
		}

		return ctx.Err()
	}

	err := g.limiter.Wait(ctx)

	g.mu.Lock()
	g.held = false
	g.promoteLocked()
	g.mu.Unlock()

	return err
}

func (g *gate) promoteLocked() {
	if g.held {
		return
	}

	for l := range g.waiting {
		if len(g.waiting[l]) == 0 {
			continue
		}

		w := g.waiting[l][0]
		g.waiting[l] = g.waiting[l][1:]
		w.promoted = true
		g.held = true

		close(w.ready)

		return
	}
}

// queued returns how many waiters queue behind the one holding the gate.
func (g *gate) queued() int {
	g.mu.Lock()
	defer g.mu.Unlock()

	var n int

	for _, ws := range g.waiting {
		n += len(ws)
	}

	return n
}

type prepaidKey struct{}

// withPrepaid marks ctx's next request as already paced, for the first request of a call, whose token the call took
// before its deadline started. Retries and later requests wait at the gate.
func withPrepaid(ctx context.Context) context.Context {
	paid := new(atomic.Bool)
	paid.Store(true)

	return context.WithValue(ctx, prepaidKey{}, paid)
}

func takePrepaid(ctx context.Context) bool {
	paid, ok := ctx.Value(prepaidKey{}).(*atomic.Bool)

	return ok && paid.CompareAndSwap(true, false)
}
