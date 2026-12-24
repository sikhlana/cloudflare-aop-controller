package cleanup

import "time"

// Config is the operator config for the cleanup command. The chart sets it in the uninstall hook Job's environment,
// never in the shared config file, so run never sees it.
type Config struct {
	// Deployment names the controller's Deployment, in the controller's namespace, which the command scales to 0
	// before it takes the lease. Empty stops nothing.
	Deployment string `mapstructure:"deployment"`

	// StopWait is how long the command waits after stopping the Deployment before it takes the lease, when leader
	// election is off and no lease tells it the controller has stopped.
	StopWait time.Duration `mapstructure:"stop_wait"`
}
