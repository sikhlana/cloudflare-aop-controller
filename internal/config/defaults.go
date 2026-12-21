package config

import (
	"go.saifmahmud.name/pkg/http/httphealth"
	"go.saifmahmud.name/pkg/http/httpserver"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/metrics"
)

// DefaultHealthPort is the health server's port: the orchestrator's probes.
const DefaultHealthPort = 9090

// defaults returns the values an operator inherits when they set nothing. The cluster name, the API token, the CA
// Secret and the trust bundle have none.
func defaults() Config {
	return Config{
		Cloudflare:     cloudflare.Config{RequestsPerSecond: cloudflare.DefaultRequestsPerSecond},
		TrustBundle:    kube.TrustBundleConfig{Key: kube.DefaultTrustBundleKey},
		Record:         links.RecordConfig{Name: links.DefaultRecordName},
		LeaderElection: kube.LeaderElectionConfig{Enabled: true, ID: kube.DefaultLeaderElectionID},
		Timing: controller.TimingConfig{
			ResyncInterval:         controller.DefaultResyncInterval,
			AdoptedRecheckInterval: controller.DefaultAdoptedRecheckInterval,
		},
		Leaves:  leaves.Config{Lifetime: leaves.DefaultLifetime, RenewBefore: leaves.DefaultRenewBefore},
		Metrics: metrics.Config{Config: httpserver.Config{Port: metrics.DefaultPort}},
		Health:  httphealth.Config{Config: httpserver.Config{Port: DefaultHealthPort}},
	}
}
