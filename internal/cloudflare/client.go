package cloudflare

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/origin_tls_client_auth"
	"github.com/cloudflare/cloudflare-go/v7/zones"
	"go.uber.org/fx"

	"go.saifmahmud.name/pkg/config/configvalue"
)

const (
	// DefaultCallTimeout bounds a call, its retries included, once its first request may go: a 429 asking for longer
	// fails the call, which the workqueue retries under backoff, instead of blocking a worker.
	DefaultCallTimeout = 30 * time.Second

	defaultBaseURL = "https://api.cloudflare.com/client/v4/"

	// maxRetries is the SDK's own default, kept explicit: retries happen inside the call's deadline.
	maxRetries = 2

	// perPage is the most zones a page of Cloudflare's zone list holds.
	perPage = 50
)

// Settings are the developer's settings for the client: the same in every environment, so code, not operator config.
// Each zero field means its default; tests set them.
type Settings struct {
	// BaseURL is the API's root. Empty means Cloudflare's.
	BaseURL string

	// CallTimeout bounds each call. Zero means DefaultCallTimeout.
	CallTimeout time.Duration

	// TokenReloadInterval is the least time between checks of a file-backed token. Zero means configvalue's default.
	TokenReloadInterval time.Duration
}

// WithSettings supplies the client's Settings.
func WithSettings(s Settings) fx.Option {
	return fx.Supply(s)
}

// Params is what New takes from the graph.
type Params struct {
	fx.In

	Config   Config
	Settings Settings `optional:"true"`
	Logger   *slog.Logger
}

// Client calls the slice of Cloudflare's API the controller needs. Every request, retries included, waits its turn
// on the rate limit, change-driven calls ahead of periodic ones, and carries the current token.
type Client struct {
	zones        *zones.ZoneService
	certificates *origin_tls_client_auth.HostnameCertificateService
	hostnames    *origin_tls_client_auth.HostnameService

	gate        *gate
	token       *configvalue.Reloader[string]
	callTimeout time.Duration
}

// New returns a Client for the configured token and rate. It opens the token, so a token file that can't be read
// fails startup. It builds only the services it calls, never the SDK's default client, which reads credentials, the
// base URL and extra headers from the environment.
func New(p Params) (*Client, error) {
	token, err := p.Config.APIToken.Open(configvalue.Options[string]{
		Name:     "cloudflare api token",
		Logger:   p.Logger,
		Interval: p.Settings.TokenReloadInterval,
	})
	if err != nil {
		return nil, fmt.Errorf("opening the API token: %w", err)
	}

	c := &Client{
		gate:        newGate(p.Config.RequestsPerSecond),
		token:       token,
		callTimeout: cmp.Or(p.Settings.CallTimeout, DefaultCallTimeout),
	}

	opts := []option.RequestOption{
		option.WithBaseURL(cmp.Or(p.Settings.BaseURL, defaultBaseURL)),
		option.WithHTTPClient(&http.Client{}),
		option.WithMaxRetries(maxRetries),
		option.WithMiddleware(c.prepare),
	}

	c.zones = zones.NewZoneService(opts...)
	c.certificates = origin_tls_client_auth.NewHostnameCertificateService(opts...)
	c.hostnames = origin_tls_client_auth.NewHostnameService(opts...)

	return c, nil
}

// ListZones returns every zone the token can list, one rate-limited call per page, or an error if any page fails. A
// name the token lists twice, as the same domain in two accounts, gives one zone: the active one, else the lowest ID.
func (c *Client) ListZones(ctx context.Context) ([]Zone, error) {
	var all []listedZone

	for page := 1; ; page++ {
		var res []zones.Zone

		err := c.call(ctx, "list zones", func(ctx context.Context) error {
			r, err := c.zones.List(ctx, zoneListParams(page))
			if err == nil {
				res = r.Result
			}

			return err
		})
		if err != nil {
			return nil, err
		}

		for _, z := range res {
			all = append(all, listedZone{ID: z.ID, Name: z.Name, active: z.Status == zones.ZoneStatusActive})
		}

		if len(res) < perPage {
			return onePerName(all), nil
		}
	}
}

// listedZone is a listed zone and whether it's active.
type listedZone struct {
	Zone

	active bool
}

// onePerName keeps one zone per name, in the order names first appear: an active zone over others, then the lowest ID.
func onePerName(listed []listedZone) []Zone {
	best := map[string]listedZone{}

	var names []string

	for _, z := range listed {
		kept, seen := best[z.Name]

		switch {
		case !seen:
			names = append(names, z.Name)
			best[z.Name] = z
		case z.active != kept.active:
			if z.active {
				best[z.Name] = z
			}
		case z.ID < kept.ID:
			best[z.Name] = z
		}
	}

	out := make([]Zone, 0, len(names))

	for _, name := range names {
		out = append(out, best[name].Zone)
	}

	return out
}

// ListCertificates returns every hostname certificate uploaded to the zone, with its PEM, one call per page.
func (c *Client) ListCertificates(ctx context.Context, zoneID string) ([]Certificate, error) {
	var all []Certificate

	for page := 1; ; page++ {
		var res []origin_tls_client_auth.HostnameCertificateListResponse

		err := c.call(ctx, "list certificates", func(ctx context.Context) error {
			r, err := c.certificates.List(ctx, certificateListParams(zoneID, page))
			if err == nil {
				res = r.Result
			}

			return err
		})
		if err != nil {
			return nil, err
		}

		for _, cert := range res {
			all = append(all, Certificate{
				ID:        cert.ID,
				PEM:       cert.Certificate,
				Status:    Status(cert.Status),
				ExpiresOn: cert.ExpiresOn,
			})
		}

		if len(res) < perPage {
			return all, nil
		}
	}
}

// Upload uploads a leaf and its private key to the zone as a hostname certificate.
func (c *Client) Upload(ctx context.Context, zoneID, certificatePEM, privateKeyPEM string) (Certificate, error) {
	var cert Certificate

	err := c.call(ctx, "upload certificate", func(ctx context.Context) error {
		r, err := c.certificates.New(ctx, certificateNewParams(zoneID, certificatePEM, privateKeyPEM))
		if err == nil {
			cert = Certificate{ID: r.ID, PEM: r.Certificate, Status: Status(r.Status), ExpiresOn: r.ExpiresOn}
		}

		return err
	})

	return cert, err
}

// Delete deletes a hostname certificate from the zone.
func (c *Client) Delete(ctx context.Context, zoneID, certificateID string) error {
	return c.call(ctx, "delete certificate", func(ctx context.Context) error {
		_, err := c.certificates.Delete(ctx, certificateID, certificateDeleteParams(zoneID))

		return err
	})
}

// ReadHostname reads a hostname's link. A hostname with no association, which Cloudflare answers with 404, reads as
// unlinked rather than as an error, and a null enabled field reads as EnabledNull rather than false.
func (c *Client) ReadHostname(ctx context.Context, zoneID, hostname string) (Link, error) {
	var res *origin_tls_client_auth.AuthenticatedOriginPull

	err := c.call(ctx, "read hostname", func(ctx context.Context) error {
		var err error

		res, err = c.hostnames.Get(ctx, hostname, hostnameGetParams(zoneID))

		return err
	})

	if isNotFound(err) {
		return Link{Hostname: hostname}, nil
	}

	if err != nil {
		return Link{}, err
	}

	enabled := EnabledFalse

	switch {
	case res.JSON.Enabled.IsNull():
		enabled = EnabledNull
	case res.Enabled:
		enabled = EnabledTrue
	}

	return Link{
		Hostname:       hostname,
		Linked:         true,
		CertificateID:  res.CERTID,
		CertificatePEM: res.Certificate,
		Enabled:        enabled,
		Status:         Status(res.Status),
		ExpiresOn:      res.ExpiresOn,
	}, nil
}

// WriteHostname writes one hostname's link: enabled true, or null to void it.
func (c *Client) WriteHostname(ctx context.Context, zoneID string, w Write) error {
	return c.call(ctx, "write hostname", func(ctx context.Context) error {
		_, err := c.hostnames.Update(ctx, hostnameUpdateParams(zoneID, w))

		return err
	})
}

// call waits for the call's turn on the rate limit, which only ctx bounds, then makes it under the call timeout, its
// first request already paced.
func (c *Client) call(ctx context.Context, op string, fn func(context.Context) error) error {
	if err := c.gate.wait(ctx, laneOf(ctx)); err != nil {
		return fmt.Errorf("%s: waiting for the rate limit: %w", op, err)
	}

	ctx, cancel := context.WithTimeout(ctx, c.callTimeout)
	defer cancel()

	if err := fn(withPrepaid(ctx)); err != nil {
		return wrap(op, err)
	}

	return nil
}

// prepare runs before every request the SDK sends, retries included: it waits for the request's turn unless its call
// already took it, and sets the current token.
func (c *Client) prepare(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	ctx := req.Context()

	if !takePrepaid(ctx) {
		if err := c.gate.wait(ctx, laneOf(ctx)); err != nil {
			return nil, err
		}
	}

	req.Header.Set("Authorization", "Bearer "+c.token.Get(ctx))

	return next(req)
}
