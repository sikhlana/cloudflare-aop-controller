package links_test

import (
	"crypto/x509/pkix"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves/leavestest"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
)

var now = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

// link is an enabled link to certificatePEM with status.
func link(certificatePEM string, status cloudflare.Status) cloudflare.Link {
	return cloudflare.Link{
		Hostname:       "api.example.com",
		Linked:         true,
		CertificateID:  "cert-1",
		CertificatePEM: certificatePEM,
		Enabled:        cloudflare.EnabledTrue,
		Status:         status,
	}
}

func withEnabled(l cloudflare.Link, e cloudflare.Enabled) cloudflare.Link {
	l.Enabled = e

	return l
}

func TestDecide(t *testing.T) {
	previous := leavestest.NewCA(t, "eu-1 2026a", now.Add(365*day))
	current := leavestest.NewCA(t, "eu-1 2026b", now.Add(365*day))
	sibling := leavestest.NewCA(t, "us-1 2026a", now.Add(365*day))
	rogue := leavestest.NewCA(t, "rogue", now.Add(365*day))

	policy := leaves.Policy{
		Name:        "eu-1",
		Bundle:      leavestest.Bundle(t, previous, current, sibling),
		RenewBefore: 10 * day,
	}

	own := current.Leaf(t, "eu-1", now.Add(20*day))
	ownStale := previous.Leaf(t, "eu-1", now.Add(25*day))
	siblings := sibling.Leaf(t, "us-1", now.Add(25*day))
	siblingInWindow := sibling.Leaf(t, "us-1", now.Add(7*day))
	siblingNearExpiry := sibling.Leaf(t, "us-1", now.Add(3*day))
	siblingExpired := sibling.Leaf(t, "us-1", now.Add(-day))
	outside := rogue.Issue(t, pkix.Name{CommonName: "someone else"}, now.Add(25*day))
	ownNameOutside := rogue.Leaf(t, "eu-1", now.Add(25*day))

	type tc struct {
		name    string
		link    cloudflare.Link
		desired bool
		want    links.Action
	}

	tests := []tc{
		{name: "unlinked", link: cloudflare.Link{Hostname: "api.example.com"}, desired: true, want: links.Claim},
		{
			name:    "voided",
			link:    withEnabled(link(siblings, cloudflare.StatusActive), cloudflare.EnabledNull),
			desired: true,
			want:    links.Claim,
		},
		{
			name:    "disabled",
			link:    withEnabled(link(own, cloudflare.StatusActive), cloudflare.EnabledFalse),
			desired: true,
			want:    links.Claim,
		},
		{name: "outside the bundle", link: link(outside, cloudflare.StatusActive), desired: true, want: links.Claim},
		{
			name: "own name outside the bundle", link: link(ownNameOutside, cloudflare.StatusActive), desired: true,
			want: links.Claim,
		},
		{
			name:    "unreadable certificate",
			link:    link("not PEM", cloudflare.StatusActive),
			desired: true,
			want:    links.Claim,
		},
		{
			name: "sibling within half the renewal point", link: link(siblingNearExpiry, cloudflare.StatusActive),
			desired: true, want: links.Claim,
		},
		{
			name: "expired sibling", link: link(siblingExpired, cloudflare.StatusActive), desired: true,
			want: links.Claim,
		},
		{
			name: "sibling inside its owner's renewal window", link: link(siblingInWindow, cloudflare.StatusActive),
			desired: true, want: links.Adopt,
		},
		{name: "undesired own", link: link(own, cloudflare.StatusActive), want: links.Void},
		{
			name: "undesired own, disabled",
			link: withEnabled(link(own, cloudflare.StatusActive), cloudflare.EnabledFalse),
			want: links.Void,
		},
		{name: "undesired own stale", link: link(ownStale, cloudflare.StatusActive), want: links.Void},
		{name: "undesired own, deploying", link: link(own, cloudflare.StatusPendingDeployment), want: links.Void},
		{name: "undesired sibling", link: link(siblings, cloudflare.StatusActive), want: links.Forget},
		{name: "undesired unlinked", link: cloudflare.Link{Hostname: "api.example.com"}, want: links.Forget},
		{
			name: "undesired voided", link: withEnabled(link(own, cloudflare.StatusActive), cloudflare.EnabledNull),
			want: links.Forget,
		},
		{name: "undesired outside the bundle", link: link(outside, cloudflare.StatusActive), want: links.Forget},
		{
			name: "undesired own name outside the bundle", link: link(ownNameOutside, cloudflare.StatusActive),
			want: links.Forget,
		},
	}

	inProgress := []cloudflare.Status{
		cloudflare.StatusActive, cloudflare.StatusInitializing, cloudflare.StatusPendingDeployment,
	}
	failedOrGoing := []cloudflare.Status{
		cloudflare.StatusDeploymentTimedOut, cloudflare.StatusPendingDeletion, cloudflare.StatusDeleted,
		cloudflare.StatusDeletionTimedOut,
	}

	for _, s := range inProgress {
		tests = append(tests,
			tc{name: "own fresh " + string(s), link: link(own, s), desired: true, want: links.Keep},
			tc{name: "own stale " + string(s), link: link(ownStale, s), desired: true, want: links.AwaitRotation},
			tc{name: "fresh sibling " + string(s), link: link(siblings, s), desired: true, want: links.Adopt},
		)
	}

	for _, s := range failedOrGoing {
		tests = append(tests,
			tc{name: "own " + string(s), link: link(own, s), desired: true, want: links.Rewrite},
			tc{name: "own stale " + string(s), link: link(ownStale, s), desired: true, want: links.Rewrite},
			tc{name: "fresh sibling " + string(s), link: link(siblings, s), desired: true, want: links.Claim},
		)
	}

	ca := current.Parse(t)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, links.Decide(tt.link, tt.desired, policy, &ca, now))
		})
	}
}

// TestDecideWithoutAUsableCA keeps own links when no CA can say whether they're stale: nothing could be minted to
// replace them anyway.
func TestDecideWithoutAUsableCA(t *testing.T) {
	previous := leavestest.NewCA(t, "eu-1 2026a", now.Add(365*day))
	policy := leaves.Policy{Name: "eu-1", Bundle: leavestest.Bundle(t, previous), RenewBefore: 10 * day}
	own := previous.Leaf(t, "eu-1", now.Add(5*day))

	assert.Equal(t, links.Keep, links.Decide(link(own, cloudflare.StatusActive), true, policy, nil, now))
	assert.Equal(t, links.Rewrite, links.Decide(link(own, cloudflare.StatusDeploymentTimedOut), true, policy, nil, now))
}

func TestActionWrites(t *testing.T) {
	writes := map[links.Action]bool{
		links.Keep: false, links.AwaitRotation: false, links.Adopt: false, links.Forget: false,
		links.Rewrite: true, links.Claim: true, links.Void: true,
	}

	for a, want := range writes {
		assert.Equal(t, want, a.Writes(), a.String())
	}
}
