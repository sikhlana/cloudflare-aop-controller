// Package config holds the operator config: every value an operator can change through the config file or the
// environment, and nothing else.
package config

import (
	"go.uber.org/fx"

	"go.saifmahmud.name/pkg/http/httphealth"
	"go.saifmahmud.name/pkg/telemetry"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cleanup"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/metrics"
)

// Config is the program's operator config. It embeds fx.Out, so each section reaches its module as that module's own
// Config type. It has no Validate of its own: each section owns its rules, as validate tags and a Validate method, and
// configvalidator's walk reaches every section's on its own, so a new section needs listing nowhere else.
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
	Cleanup        cleanup.Config            `mapstructure:"cleanup"`
}
