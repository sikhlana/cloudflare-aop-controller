package controller

//go:generate go tool mockgen -destination=mock_record_test.go -package=controller_test . Record

import "context"

// Record is the leader's record of the hostnames it has linked or is about to link, per zone. internal/links' Record
// implements it.
type Record interface {
	// Load reads the record and returns each zone's hostnames.
	Load(ctx context.Context) (map[string][]string, error)

	// Hostnames returns the zone's recorded hostnames, sorted.
	Hostnames(zone string) []string

	// Add records hostnames under zone, returning once the record holds them.
	Add(ctx context.Context, zone string, hostnames ...string) error

	// Remove forgets hostnames under zone, returning once the record no longer holds them.
	Remove(ctx context.Context, zone string, hostnames ...string) error
}
