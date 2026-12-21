// Package kube connects the controller to the cluster's API server: its client, scheme, cache and leader election.
package kube

const (
	// DefaultTrustBundleKey is the ConfigMap key holding the trusted-siblings bundle.
	DefaultTrustBundleKey = "ca.crt"

	// DefaultLeaderElectionID names the lease replicas hold to lead.
	DefaultLeaderElectionID = "cloudflare-aop-controller"
)

// Config is the operator config for the controller's place in the cluster.
type Config struct {
	// Namespace is the namespace the controller runs in, holding its lease and its record. Empty detects it in the
	// cluster.
	Namespace string `mapstructure:"namespace"`
}

// CASecretConfig names the kubernetes.io/tls Secret holding the cluster's CA certificate and key.
type CASecretConfig struct {
	// Namespace holds the Secret. Empty means the controller's namespace.
	Namespace string `mapstructure:"namespace"`

	// Name is the Secret's name.
	Name string `mapstructure:"name" validate:"required"`
}

// TrustBundleConfig names the ConfigMap key holding the trusted-siblings bundle.
type TrustBundleConfig struct {
	// Namespace holds the ConfigMap. Empty means the controller's namespace.
	Namespace string `mapstructure:"namespace"`

	// Name is the ConfigMap's name.
	Name string `mapstructure:"name" validate:"required"`

	// Key is the ConfigMap key holding the PEM bundle.
	Key string `mapstructure:"key" validate:"required"`
}

// LeaderElectionConfig is how replicas elect the one that writes.
type LeaderElectionConfig struct {
	// Enabled turns leader election on. Off, the replica leads at once; run only one.
	Enabled bool `mapstructure:"enabled"`

	// ID names the lease, unique per release in the namespace.
	ID string `mapstructure:"id" validate:"required_if=Enabled true"`
}
