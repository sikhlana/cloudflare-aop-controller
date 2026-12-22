// Package links decides what to do with each hostname's Cloudflare link, and keeps the record of the hostnames this
// cluster has linked.
package links

// DefaultRecordName names the record ConfigMap.
const DefaultRecordName = "cloudflare-aop-controller-record"

// RecordConfig is the operator config for the record of linked hostnames.
type RecordConfig struct {
	// Name is the record ConfigMap's name, in the controller's namespace.
	Name string `mapstructure:"name" validate:"required"`
}
