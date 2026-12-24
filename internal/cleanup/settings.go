package cleanup

import (
	"cmp"
	"time"

	"go.uber.org/fx"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
)

const (
	// DefaultPoll is how long the cleanup command waits after a pass that left something before the next, the same as
	// the controller's activation poll.
	DefaultPoll = 30 * time.Second

	// DefaultLimit is how long the cleanup command goes on without a void, a forget or a delete before it gives up,
	// checked when a pass ends.
	DefaultLimit = 5 * time.Minute

	// The manager's leader election timings when kube.Settings leaves them zero: controller-runtime's defaults.
	defaultLeaseDuration = 15 * time.Second
	defaultRenewDeadline = 10 * time.Second
	defaultRetryPeriod   = 2 * time.Second
)

// Settings are the developer's settings for the cleanup command: the same in every environment, so code, not operator
// config. Each zero field means its default; tests shorten them. The lease takes the manager's timings, kube.Settings.
type Settings struct {
	// Poll is how long to wait after a pass that left something. Zero means DefaultPoll.
	Poll time.Duration

	// Limit is how long to go on without progress before giving up. Zero means DefaultLimit.
	Limit time.Duration
}

// WithSettings supplies the cleanup command's Settings.
func WithSettings(s Settings) fx.Option {
	return fx.Supply(s)
}

func (s Settings) poll() time.Duration {
	return cmp.Or(s.Poll, DefaultPoll)
}

func (s Settings) limit() time.Duration {
	return cmp.Or(s.Limit, DefaultLimit)
}

// leaseTimings returns the manager's lease duration, renew deadline and retry period.
func leaseTimings(s kube.Settings) (time.Duration, time.Duration, time.Duration) {
	return cmp.Or(s.LeaseDuration, defaultLeaseDuration),
		cmp.Or(s.RenewDeadline, defaultRenewDeadline),
		cmp.Or(s.RetryPeriod, defaultRetryPeriod)
}
