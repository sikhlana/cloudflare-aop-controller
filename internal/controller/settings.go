package controller

import (
	"cmp"
	"time"

	"go.uber.org/fx"
)

const (
	// DefaultActivationPoll is how often a link the controller wrote, a rotation's repoints included, is re-read until
	// it's active.
	DefaultActivationPoll = 30 * time.Second

	// maxConcurrentZones bounds the zones reconciled at once.
	maxConcurrentZones = 4
)

// Settings are the developer's settings for the reconciler: the same in every environment, so code, not operator
// config. Each zero field means its default; tests set them.
type Settings struct {
	// Now is the clock. Nil means time.Now.
	Now func() time.Time

	// ActivationPoll is how often a written link that isn't active yet is re-read. Zero means DefaultActivationPoll.
	ActivationPoll time.Duration

	// SkipNameValidation lets the zone controller register in a process that already has one, as tests running several
	// managers in one process need. Production keeps controller-runtime's check that controller names are unique.
	SkipNameValidation bool
}

// WithSettings supplies the reconciler's Settings.
func WithSettings(s Settings) fx.Option {
	return fx.Supply(s)
}

func (s Settings) clock() func() time.Time {
	if s.Now == nil {
		return time.Now
	}

	return s.Now
}

func (s Settings) activationPoll() time.Duration {
	return cmp.Or(s.ActivationPoll, DefaultActivationPoll)
}
