package integration_test

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.saifmahmud.name/pkg/config/configvalue"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves/leavestest"
)

// stubClient returns the controller's Cloudflare client pointed at the stub, fast enough not to pace.
func stubClient(t *testing.T, s *stub, callTimeout time.Duration) *cloudflare.Client {
	t.Helper()

	c, err := cloudflare.New(cloudflare.Params{
		Config: cloudflare.Config{
			APIToken:          configvalue.Literal("test-token"),
			RequestsPerSecond: 1000,
		},
		Settings: cloudflare.Settings{BaseURL: s.baseURL(), CallTimeout: callTimeout},
		Logger:   slog.New(slog.DiscardHandler),
	})
	require.NoError(t, err)

	return c
}

// TestStub checks each behaviour the integration scenarios rely on, through the controller's own Cloudflare client.
func TestStub(t *testing.T) {
	ca := leavestest.NewCA(t, "us-1", time.Now().Add(365*24*time.Hour))
	leafPEM := ca.Leaf(t, "us-1", time.Now().Add(30*24*time.Hour))

	t.Run("zone list pages", func(t *testing.T) {
		s := newStub(t, 0)

		for i := range 60 {
			s.addZone(fmt.Sprintf("zone%02d.example", i))
		}

		got, err := stubClient(t, s, 0).ListZones(t.Context())
		require.NoError(t, err)
		assert.Len(t, got, 60, "every page read")
	})

	t.Run("certificates listed with their PEM", func(t *testing.T) {
		s := newStub(t, 0)
		zone := s.addZone("example.com")
		id := s.addCertificate(zone, leafPEM)

		got, err := stubClient(t, s, 0).ListCertificates(t.Context(), zone)
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, id, got[0].ID)
		assert.Equal(t, leafPEM, got[0].PEM)
	})

	t.Run("a hostname with no association reads as unlinked", func(t *testing.T) {
		s := newStub(t, 0)
		zone := s.addZone("example.com")

		link, err := stubClient(t, s, 0).ReadHostname(t.Context(), zone, "new.example.com")
		require.NoError(t, err)
		assert.False(t, link.Linked)
		assert.Equal(t, http.StatusNotFound, s.requests()[0].status)
	})

	t.Run("a written link deploys, then is active", func(t *testing.T) {
		s := newStub(t, 300*time.Millisecond)
		zone := s.addZone("example.com")
		id := s.addCertificate(zone, leafPEM)
		c := stubClient(t, s, 0)

		require.NoError(
			t,
			c.WriteHostname(t.Context(), zone, cloudflare.Write{Hostname: "api.example.com", CertificateID: id}),
		)

		link, err := c.ReadHostname(t.Context(), zone, "api.example.com")
		require.NoError(t, err)
		assert.Equal(t, cloudflare.StatusPendingDeployment, link.Status)
		assert.Equal(t, cloudflare.EnabledTrue, link.Enabled)
		assert.Equal(t, leafPEM, link.CertificatePEM, "a read returns the linked certificate")

		require.Eventually(t, func() bool {
			got, readErr := c.ReadHostname(t.Context(), zone, "api.example.com")

			return readErr == nil && got.Status == cloudflare.StatusActive
		}, 5*time.Second, 50*time.Millisecond)

		require.NoError(t, c.WriteHostname(t.Context(), zone, cloudflare.Write{
			Hostname: "api.example.com", CertificateID: id, Void: true,
		}))

		link, err = c.ReadHostname(t.Context(), zone, "api.example.com")
		require.NoError(t, err)
		assert.False(t, link.Linked, "a voided hostname has no association")
	})

	t.Run("a zone holds ten certificates", func(t *testing.T) {
		s := newStub(t, 0)
		zone := s.addZone("example.com")
		c := stubClient(t, s, 0)

		for range 10 {
			_, err := c.Upload(t.Context(), zone, leafPEM, "KEY")
			require.NoError(t, err)
		}

		_, err := c.Upload(t.Context(), zone, leafPEM, "KEY")

		cfErr, ok := errors.AsType[*cloudflare.Error](err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, http.StatusBadRequest, cfErr.StatusCode)
		assert.Len(t, s.certificates(zone), 10)
	})

	t.Run("a linked certificate can't be deleted", func(t *testing.T) {
		s := newStub(t, 0)
		zone := s.addZone("example.com")
		id := s.addCertificate(zone, leafPEM)
		s.link(zone, "api.example.com", id)
		c := stubClient(t, s, 0)

		require.Error(t, c.Delete(t.Context(), zone, id))

		s.void(zone, "api.example.com")
		require.NoError(t, c.Delete(t.Context(), zone, id))
		assert.Empty(t, s.certificates(zone))
	})

	t.Run("scripted errors", func(t *testing.T) {
		s := newStub(t, 0)
		zone := s.addZone("example.com")
		c := stubClient(t, s, 0)

		s.fail(http.MethodGet, "/certificates", http.StatusInternalServerError, 3)

		_, err := c.ListCertificates(t.Context(), zone)
		require.Error(t, err, "three failures outlast the SDK's two retries")

		_, err = c.ListCertificates(t.Context(), zone)
		require.NoError(t, err, "the script ran out")
	})

	t.Run("scripted 429s", func(t *testing.T) {
		s := newStub(t, 0)
		zone := s.addZone("example.com")
		c := stubClient(t, s, time.Second)

		s.rateLimit(http.MethodGet, "/hostnames/api.example.com", 300, -1)

		began := time.Now()
		_, err := c.ReadHostname(t.Context(), zone, "api.example.com")
		require.Error(t, err)
		assert.Less(t, time.Since(began), 5*time.Second, "the call fails at its deadline")
		assert.Equal(t, http.StatusTooManyRequests, s.requests()[0].status)

		s.clearFailures()

		_, err = c.ReadHostname(t.Context(), zone, "api.example.com")
		require.NoError(t, err)
	})
}
