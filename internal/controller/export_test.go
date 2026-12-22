package controller

import "go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"

// ZoneSet exposes the set of zones the watches enqueue.
type ZoneSet struct{ s *zoneSet }

func NewZoneSet() ZoneSet { return ZoneSet{s: &zoneSet{zones: map[string]cloudflare.Zone{}}} }

func (z ZoneSet) Add(zone cloudflare.Zone) { z.s.add(zone) }

func (z ZoneSet) List() []cloudflare.Zone { return z.s.list() }
