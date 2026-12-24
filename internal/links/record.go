package links

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"go.uber.org/fx"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
)

// writeAttempts bounds the writes one change makes when a stale former leader keeps writing the record too.
const writeAttempts = 5

// RecordParams is what NewRecord takes from the graph.
type RecordParams struct {
	fx.In

	Manager   manager.Manager
	Namespace kube.Namespace
	Config    RecordConfig
}

// Record is the leader's record of the hostnames it has linked or is about to link, per zone, in a ConfigMap in its
// namespace. Cloudflare can't list a zone's links, so the record says which hostnames to re-read; Cloudflare stays the
// truth for where each points. Only the leader touches it, through the uncached API reader, and keeps it in memory;
// changes are written one at a time, each before its call returns.
type Record struct {
	reader client.Reader
	writer client.Client
	key    types.NamespacedName

	mu              sync.Mutex
	loaded          bool
	exists          bool
	resourceVersion string
	zones           map[string]map[string]bool
}

// NewRecord returns the record named in the config, in the controller's namespace. Nothing is read until Load or the
// first change.
func NewRecord(p RecordParams) *Record {
	return &Record{
		reader: p.Manager.GetAPIReader(),
		writer: p.Manager.GetClient(),
		key:    types.NamespacedName{Namespace: string(p.Namespace), Name: p.Config.Name},
	}
}

// Load reads the record, replacing what's in memory, and returns each zone's hostnames, sorted. A record not created
// yet reads as empty.
func (r *Record) Load(ctx context.Context) (map[string][]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := r.readLocked(ctx); err != nil {
		return nil, err
	}

	out := make(map[string][]string, len(r.zones))

	for zone, hostnames := range r.zones {
		out[zone] = slices.Sorted(maps.Keys(hostnames))
	}

	return out, nil
}

// Hostnames returns the zone's recorded hostnames, sorted.
func (r *Record) Hostnames(zone string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()

	return slices.Sorted(maps.Keys(r.zones[zone]))
}

// Add records hostnames under zone and returns once the record holds them, so a link write after it is never missed.
func (r *Record) Add(ctx context.Context, zone string, hostnames ...string) error {
	return r.change(ctx, zone, hostnames, true)
}

// Remove forgets hostnames under zone, after their links were voided or found pointing elsewhere, and returns once the
// record no longer holds them. A zone left with none loses its key.
func (r *Record) Remove(ctx context.Context, zone string, hostnames ...string) error {
	return r.change(ctx, zone, hostnames, false)
}

// Delete deletes the record ConfigMap while it names no hostname, and keeps it otherwise. The resource version of the
// record read or written last makes a delete that another write raced fail with a conflict, so the write is never
// lost; a record that doesn't exist counts as deleted.
func (r *Record) Delete(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.loaded {
		if err := r.readLocked(ctx); err != nil {
			return err
		}
	}

	if !r.exists || len(r.zones) > 0 {
		return nil
	}

	cm := &corev1.ConfigMap{}
	cm.Namespace, cm.Name = r.key.Namespace, r.key.Name

	err := r.writer.Delete(ctx, cm, client.Preconditions{ResourceVersion: &r.resourceVersion})

	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting the record: %w", err)
	}

	r.exists, r.resourceVersion = false, ""

	return nil
}

func (r *Record) change(ctx context.Context, zone string, hostnames []string, add bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.loaded {
		if err := r.readLocked(ctx); err != nil {
			return err
		}
	}

	for attempt := 1; ; attempt++ {
		next := applied(r.zones, zone, hostnames, add)

		err := r.writeLocked(ctx, next)
		if err == nil {
			r.zones = next

			return nil
		}

		if (!apierrors.IsConflict(err) && !apierrors.IsAlreadyExists(err)) || attempt == writeAttempts {
			return fmt.Errorf("writing the record: %w", err)
		}

		// A stale former leader wrote the record since it was read: keep its entries as well as this leader's, since an
		// extra entry costs only a read and a missing one could hide a link nobody voids.
		mine := r.zones

		if readErr := r.readLocked(ctx); readErr != nil {
			return readErr
		}

		for zone, hostnames := range mine {
			for h := range hostnames {
				r.zones = applied(r.zones, zone, []string{h}, true)
			}
		}
	}
}

func (r *Record) readLocked(ctx context.Context) error {
	var cm corev1.ConfigMap

	err := r.reader.Get(ctx, r.key, &cm)

	switch {
	case apierrors.IsNotFound(err):
		r.zones, r.exists, r.resourceVersion = map[string]map[string]bool{}, false, ""
	case err != nil:
		return fmt.Errorf("reading the record: %w", err)
	default:
		r.zones, r.exists, r.resourceVersion = parseRecord(cm.Data), true, cm.ResourceVersion
	}

	r.loaded = true

	return nil
}

// writeLocked writes zones over the record read last, creating it on the first write; the resource version makes a
// write that a stale former leader raced fail with a conflict.
func (r *Record) writeLocked(ctx context.Context, zones map[string]map[string]bool) error {
	cm := &corev1.ConfigMap{Data: formatRecord(zones)}
	cm.Namespace, cm.Name, cm.ResourceVersion = r.key.Namespace, r.key.Name, r.resourceVersion

	write := r.writer.Update

	if !r.exists {
		write = func(ctx context.Context, obj client.Object, _ ...client.UpdateOption) error {
			return r.writer.Create(ctx, obj)
		}
	}

	if err := write(ctx, cm); err != nil {
		return err
	}

	r.exists, r.resourceVersion = true, cm.ResourceVersion

	return nil
}

// applied returns a copy of zones with hostnames added to or removed from zone, dropping a zone left empty.
func applied(zones map[string]map[string]bool, zone string, hostnames []string, add bool) map[string]map[string]bool {
	out := make(map[string]map[string]bool, len(zones)+1)

	for z, hs := range zones {
		out[z] = maps.Clone(hs)
	}

	if out[zone] == nil {
		out[zone] = map[string]bool{}
	}

	for _, h := range hostnames {
		if add {
			out[zone][h] = true
		} else {
			delete(out[zone], h)
		}
	}

	if len(out[zone]) == 0 {
		delete(out, zone)
	}

	return out
}

// parseRecord reads one key per zone, its value the zone's hostnames one per line.
func parseRecord(data map[string]string) map[string]map[string]bool {
	zones := make(map[string]map[string]bool, len(data))

	for zone, value := range data {
		for line := range strings.Lines(value) {
			if h := strings.TrimSpace(line); h != "" {
				if zones[zone] == nil {
					zones[zone] = map[string]bool{}
				}

				zones[zone][h] = true
			}
		}
	}

	return zones
}

func formatRecord(zones map[string]map[string]bool) map[string]string {
	data := make(map[string]string, len(zones))

	for zone, hostnames := range zones {
		var b strings.Builder

		for _, h := range slices.Sorted(maps.Keys(hostnames)) {
			b.WriteString(h)
			b.WriteByte('\n')
		}

		data[zone] = b.String()
	}

	return data
}
