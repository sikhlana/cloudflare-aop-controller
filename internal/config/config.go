// Package config holds the operator config: every value an operator can change through the config file or the
// environment, and nothing else.
package config

import (
	"errors"

	"go.uber.org/fx"

	"go.saifmahmud.name/pkg/config/configvalidator"
	"go.saifmahmud.name/pkg/http/httphealth"
	"go.saifmahmud.name/pkg/telemetry"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/metrics"
)

// Config is the program's operator config. It embeds fx.Out, so each section reaches its module as that module's own
// Config type.
type Config struct {
	fx.Out

	ClusterName    leaves.ClusterName        `mapstructure:"cluster_name"    validate:"required"`
	Cloudflare     cloudflare.Config         `mapstructure:"cloudflare"`
	Gateways       discovery.Config          `mapstructure:"gateways"`
	CASecret       kube.CASecretConfig       `mapstructure:"ca_secret"`
	TrustBundle    kube.TrustBundleConfig    `mapstructure:"trust_bundle"`
	Record         links.RecordConfig        `mapstructure:"record"`
	Kubernetes     kube.Config               `mapstructure:"kubernetes"`
	LeaderElection kube.LeaderElectionConfig `mapstructure:"leader_election"`
	Timing         controller.TimingConfig   `mapstructure:"timing"`
	Leaves         leaves.Config             `mapstructure:"leaves"`
	Metrics        metrics.Config            `mapstructure:"metrics"`
	Health         httphealth.Config         `mapstructure:"health"`
	Telemetry      telemetry.Config          `mapstructure:"telemetry"`
}

// Validate owns the whole tree's checks: configvalidator calls only the outermost Validate in each branch, so this one
// runs every section's own through ValidateField, and a section added to Config must be listed here too. It also
// returns ErrSharedPort under health.port when the health server shares the metrics server's port; port 0 picks a free
// one and never clashes.
func (c Config) Validate() error {
	errs := []error{
		configvalidator.ValidateField(&c, &c.ClusterName),
		configvalidator.ValidateField(&c, &c.Cloudflare),
		configvalidator.ValidateField(&c, &c.Gateways),
		configvalidator.ValidateField(&c, &c.CASecret),
		configvalidator.ValidateField(&c, &c.TrustBundle),
		configvalidator.ValidateField(&c, &c.Record),
		configvalidator.ValidateField(&c, &c.Kubernetes),
		configvalidator.ValidateField(&c, &c.LeaderElection),
		configvalidator.ValidateField(&c, &c.Timing),
		configvalidator.ValidateField(&c, &c.Leaves),
		configvalidator.ValidateField(&c, &c.Metrics),
		configvalidator.ValidateField(&c, &c.Health),
		configvalidator.ValidateField(&c, &c.Telemetry),
	}

	if c.Health.Port != 0 && c.Health.Port == c.Metrics.Port {
		errs = append(errs, &configvalidator.Error{Key: "health.port", Err: ErrSharedPort})
	}

	return errors.Join(errs...)
}
