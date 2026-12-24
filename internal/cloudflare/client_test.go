package cloudflare_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.saifmahmud.name/pkg/config/configvalue"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
)

var _ controller.Cloudflare = (*cloudflare.Client)(nil)

const token = "secret-token-that-must-never-show"

// request is what the fake API saw of one HTTP request.
type request struct {
	method string
	path   string
	query  map[string]string
	auth   string
	header http.Header
	body   []byte
	at     time.Time
}

// api is a fake of the slice of Cloudflare's API the client calls. handle answers each request; it defaults to an
// empty success.
type api struct {
	mu       sync.Mutex
	requests []request
	handle   func(w http.ResponseWriter, r request)
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	query := map[string]string{}

	for k, v := range r.URL.Query() {
		query[k] = v[0]
	}

	req := request{
		method: r.Method,
		path:   r.URL.Path,
		query:  query,
		auth:   r.Header.Get("Authorization"),
		header: r.Header.Clone(),
		body:   body,
		at:     time.Now(),
	}

	a.mu.Lock()
	a.requests = append(a.requests, req)
	handle := a.handle
	a.mu.Unlock()

	if handle == nil {
		respond(w, http.StatusOK, nil)

		return
	}

	handle(w, req)
}

func (a *api) seen() []request {
	a.mu.Lock()
	defer a.mu.Unlock()

	return slices.Clone(a.requests)
}

// respond writes Cloudflare's v4 envelope around result.
func respond(w http.ResponseWriter, status int, result any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":  status < 300,
		"errors":   []any{},
		"messages": []any{},
		"result":   result,
	})
}

type option func(*cloudflare.Params)

func withRate(rps float64) option {
	return func(p *cloudflare.Params) { p.Config.RequestsPerSecond = rps }
}

func withToken(v configvalue.String) option {
	return func(p *cloudflare.Params) { p.Config.APIToken = v }
}

func withCallTimeout(d time.Duration) option {
	return func(p *cloudflare.Params) { p.Settings.CallTimeout = d }
}

// serve starts the fake API and a client against it, with a rate high enough not to pace unless an option lowers it.
func serve(t *testing.T, handle func(w http.ResponseWriter, r request), opts ...option) (*cloudflare.Client, *api) {
	t.Helper()

	a := &api{handle: handle}
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)

	p := cloudflare.Params{
		Config: cloudflare.Config{
			APIToken:          configvalue.Literal(token),
			RequestsPerSecond: 1000,
		},
		Settings: cloudflare.Settings{BaseURL: srv.URL + "/client/v4/", TokenReloadInterval: 10 * time.Millisecond},
		Logger:   slog.New(slog.DiscardHandler),
	}

	for _, o := range opts {
		o(&p)
	}

	c, err := cloudflare.New(p)
	require.NoError(t, err)

	return c, a
}

func TestWriteHostname(t *testing.T) {
	tests := []struct {
		name        string
		write       cloudflare.Write
		wantEnabled any
	}{
		{
			name:        "link",
			write:       cloudflare.Write{Hostname: "new.example.com", CertificateID: "cert-1"},
			wantEnabled: true,
		},
		{
			name:        "void sends null, never false",
			write:       cloudflare.Write{Hostname: "old.example.com", CertificateID: "cert-1", Void: true},
			wantEnabled: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, a := serve(t, func(w http.ResponseWriter, _ request) { respond(w, http.StatusOK, []any{}) })

			require.NoError(t, c.WriteHostname(t.Context(), "zone-1", tt.write))

			reqs := a.seen()
			require.Len(t, reqs, 1, "one hostname per write")
			assert.Equal(t, http.MethodPut, reqs[0].method)
			assert.Equal(t, "/client/v4/zones/zone-1/origin_tls_client_auth/hostnames", reqs[0].path)

			var body struct {
				Config []map[string]any `json:"config"`
			}

			require.NoError(t, json.Unmarshal(reqs[0].body, &body))
			require.Len(t, body.Config, 1)
			assert.Equal(t, tt.write.Hostname, body.Config[0]["hostname"])
			assert.Equal(t, "cert-1", body.Config[0]["cert_id"])
			require.Contains(t, body.Config[0], "enabled", "enabled is always sent")
			assert.Equal(t, tt.wantEnabled, body.Config[0]["enabled"])
		})
	}
}

func TestReadHostname(t *testing.T) {
	expires := time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC)
	link := func(enabled string) func(w http.ResponseWriter, r request) {
		return func(w http.ResponseWriter, _ request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"success":true,"errors":[],"messages":[],"result":{"hostname":"api.example.com",`+
				`"cert_id":"cert-1","certificate":"PEM","status":"pending_deployment",`+
				`"expires_on":"2027-01-20T00:00:00Z"%s}}`, enabled)
		}
	}

	tests := []struct {
		name   string
		handle func(w http.ResponseWriter, r request)
		want   cloudflare.Link
	}{
		{
			name:   "enabled",
			handle: link(`,"enabled":true`),
			want: cloudflare.Link{
				Hostname:       "api.example.com",
				Linked:         true,
				CertificateID:  "cert-1",
				CertificatePEM: "PEM",
				Enabled:        cloudflare.EnabledTrue,
				Status:         "pending_deployment",
				ExpiresOn:      expires,
			},
		},
		{
			name:   "disabled",
			handle: link(`,"enabled":false`),
			want: cloudflare.Link{
				Hostname:       "api.example.com",
				Linked:         true,
				CertificateID:  "cert-1",
				CertificatePEM: "PEM",
				Enabled:        cloudflare.EnabledFalse,
				Status:         "pending_deployment",
				ExpiresOn:      expires,
			},
		},
		{
			name:   "null enabled reads as void, not false",
			handle: link(`,"enabled":null`),
			want: cloudflare.Link{
				Hostname:       "api.example.com",
				Linked:         true,
				CertificateID:  "cert-1",
				CertificatePEM: "PEM",
				Enabled:        cloudflare.EnabledNull,
				Status:         "pending_deployment",
				ExpiresOn:      expires,
			},
		},
		{
			name: "no association reads as unlinked, not an error",
			handle: func(w http.ResponseWriter, _ request) {
				respond(w, http.StatusNotFound, nil)
			},
			want: cloudflare.Link{Hostname: "api.example.com"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, a := serve(t, tt.handle)

			got, err := c.ReadHostname(t.Context(), "zone-1", "api.example.com")
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(
				t,
				"/client/v4/zones/zone-1/origin_tls_client_auth/hostnames/api.example.com",
				a.seen()[0].path,
			)
		})
	}
}

// paged answers a list endpoint from items, perPage at a time, as Cloudflare pages: a short page is the last.
func paged(items []map[string]any) func(w http.ResponseWriter, r request) {
	return func(w http.ResponseWriter, r request) {
		page, _ := strconv.Atoi(r.query["page"])
		perPage, _ := strconv.Atoi(r.query["per_page"])
		start := min((page-1)*perPage, len(items))
		end := min(start+perPage, len(items))

		respond(w, http.StatusOK, items[start:end])
	}
}

func TestListZonesReadsEveryPage(t *testing.T) {
	zones := make([]map[string]any, 107)

	for i := range zones {
		zones[i] = map[string]any{"id": fmt.Sprintf("zone-%d", i), "name": fmt.Sprintf("example-%d.com", i)}
	}

	c, a := serve(t, paged(zones))

	got, err := c.ListZones(t.Context())
	require.NoError(t, err)
	require.Len(t, got, 107)
	assert.Equal(t, cloudflare.Zone{ID: "zone-106", Name: "example-106.com"}, got[106])

	var pages []string

	for _, r := range a.seen() {
		pages = append(pages, r.query["page"])
	}

	assert.Equal(t, []string{"1", "2", "3"}, pages)
}

// TestListZonesKeepsOneZonePerName keeps one zone per name when the token lists the same domain twice, as for the same
// domain in two accounts with one pending: the active one, else the lowest ID, whatever order the pages come in.
func TestListZonesKeepsOneZonePerName(t *testing.T) {
	listed := []map[string]any{
		{"id": "zone-b", "name": "example.com", "status": "pending"},
		{"id": "zone-c", "name": "example.com", "status": "active"},
		{"id": "zone-e", "name": "example.org", "status": "pending"},
		{"id": "zone-d", "name": "example.org", "status": "moved"},
	}
	want := []cloudflare.Zone{{ID: "zone-c", Name: "example.com"}, {ID: "zone-d", Name: "example.org"}}

	c, _ := serve(t, paged(listed))
	got, err := c.ListZones(t.Context())
	require.NoError(t, err)
	assert.Equal(t, want, got)

	slices.Reverse(listed)

	c, _ = serve(t, paged(listed))
	got, err = c.ListZones(t.Context())
	require.NoError(t, err)
	assert.ElementsMatch(t, want, got, "the same zones in the other order")
}

func TestListZonesFailsOnAFailedPage(t *testing.T) {
	zones := make([]map[string]any, 60)

	for i := range zones {
		zones[i] = map[string]any{"id": strconv.Itoa(i), "name": "example.com"}
	}

	list := paged(zones)
	c, _ := serve(t, func(w http.ResponseWriter, r request) {
		if r.query["page"] == "2" {
			respond(w, http.StatusBadRequest, nil)

			return
		}

		list(w, r)
	})

	got, err := c.ListZones(t.Context())
	require.Error(t, err, "a partial listing is an error, never a shorter list")
	assert.Nil(t, got)
}

func TestListCertificates(t *testing.T) {
	c, a := serve(t, paged([]map[string]any{{
		"id":          "cert-1",
		"certificate": "-----BEGIN CERTIFICATE-----",
		"status":      "active",
		"expires_on":  "2027-01-20T00:00:00Z",
	}}))

	got, err := c.ListCertificates(t.Context(), "zone-1")
	require.NoError(t, err)
	assert.Equal(t, []cloudflare.Certificate{{
		ID:        "cert-1",
		PEM:       "-----BEGIN CERTIFICATE-----",
		Status:    cloudflare.StatusActive,
		ExpiresOn: time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC),
	}}, got)
	assert.Equal(t, "/client/v4/zones/zone-1/origin_tls_client_auth/hostnames/certificates", a.seen()[0].path)
}

func TestUploadAndDelete(t *testing.T) {
	c, a := serve(t, func(w http.ResponseWriter, r request) {
		if r.method == http.MethodPost {
			respond(w, http.StatusOK, map[string]any{
				"id": "cert-2", "certificate": "LEAF", "status": "initializing", "expires_on": "2027-01-20T00:00:00Z",
			})

			return
		}

		respond(w, http.StatusOK, map[string]any{"id": "cert-2"})
	})

	got, err := c.Upload(t.Context(), "zone-1", "LEAF", "KEY")
	require.NoError(t, err)
	assert.Equal(t, cloudflare.Certificate{
		ID: "cert-2", PEM: "LEAF", Status: cloudflare.StatusInitializing,
		ExpiresOn: time.Date(2027, 1, 20, 0, 0, 0, 0, time.UTC),
	}, got)

	require.NoError(t, c.Delete(t.Context(), "zone-1", "cert-2"))

	reqs := a.seen()
	require.Len(t, reqs, 2)
	assert.JSONEq(t, `{"certificate":"LEAF","private_key":"KEY"}`, string(reqs[0].body))
	assert.Equal(t, http.MethodDelete, reqs[1].method)
	assert.Equal(t, "/client/v4/zones/zone-1/origin_tls_client_auth/hostnames/certificates/cert-2", reqs[1].path)
}

func TestTokenFollowsARotatedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(path, []byte("first-token\n"), 0o600))

	var fromFile configvalue.String
	require.NoError(t, fromFile.UnmarshalText([]byte("file://"+path)))

	c, a := serve(t, nil, withToken(fromFile))

	_, err := c.ListZones(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Bearer first-token", a.seen()[0].auth)

	require.NoError(t, os.WriteFile(path, []byte("second-token\n"), 0o600))

	require.Eventually(t, func() bool {
		_, listErr := c.ListZones(t.Context())
		reqs := a.seen()

		return listErr == nil && reqs[len(reqs)-1].auth == "Bearer second-token"
	}, 5*time.Second, 20*time.Millisecond, "the rotated token was never sent")
}

// TestIgnoresTheSDKsEnvironment sets the variables cloudflare-go's default client reads, and checks the client still
// calls the configured API with the configured token and nothing else.
func TestIgnoresTheSDKsEnvironment(t *testing.T) {
	t.Setenv("CLOUDFLARE_BASE_URL", "http://127.0.0.1:1/")
	t.Setenv("CLOUDFLARE_API_TOKEN", "env-token")
	t.Setenv("CLOUDFLARE_API_KEY", "env-key")
	t.Setenv("CLOUDFLARE_EMAIL", "ops@example.com")
	t.Setenv("CLOUDFLARE_CUSTOM_HEADERS", "X-From-Env: 1")

	c, a := serve(t, nil)

	_, err := c.ListZones(t.Context())
	require.NoError(t, err)

	req := a.seen()[0]
	assert.Equal(t, "Bearer "+token, req.auth)
	assert.Empty(t, req.header.Get("X-Auth-Key"))
	assert.Empty(t, req.header.Get("X-Auth-Email"))
	assert.Empty(t, req.header.Get("X-From-Env"))
}

func TestRateLimitedBeyondTheDeadlineFailsAtTheDeadline(t *testing.T) {
	c, a := serve(t, func(w http.ResponseWriter, _ request) {
		w.Header().Set("Retry-After", "300")
		respond(w, http.StatusTooManyRequests, nil)
	}, withCallTimeout(300*time.Millisecond))

	start := time.Now()
	_, err := c.ReadHostname(t.Context(), "zone-1", "api.example.com")

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 5*time.Second, "the call waited out Retry-After instead of its deadline")
	assert.Len(t, a.seen(), 1)
}

func TestRateHoldsWithABurstOfOne(t *testing.T) {
	const (
		rps   = 20
		calls = 6
	)

	c, a := serve(t, nil, withRate(rps))

	var wg sync.WaitGroup

	start := time.Now()

	for i := range calls {
		wg.Go(func() {
			_, err := c.ReadHostname(t.Context(), "zone-1", fmt.Sprintf("h%d.example.com", i))
			assert.NoError(t, err)
		})
	}

	wg.Wait()

	reqs := a.seen()
	require.Len(t, reqs, calls)

	// A request can arrive late after its token, never early, so the k-th arrives at least k intervals after the
	// calls began: a burst above one would put the second inside the first interval.
	interval := time.Second / rps

	for k, r := range reqs {
		elapsed := r.at.Sub(start)
		assert.GreaterOrEqual(
			t,
			elapsed,
			time.Duration(k)*interval,
			"request %d arrived %s after the start",
			k,
			elapsed,
		)
	}
}

func TestIsPeriodic(t *testing.T) {
	assert.False(t, cloudflare.IsPeriodic(t.Context()), "calls are change-driven unless marked")
	assert.True(t, cloudflare.IsPeriodic(cloudflare.Periodic(t.Context())))
}

func TestChangeDrivenCallsOvertakePeriodicReads(t *testing.T) {
	c, a := serve(t, nil, withRate(5))

	var wg sync.WaitGroup

	for i := range 5 {
		wg.Go(func() {
			_, err := c.ReadHostname(
				cloudflare.Periodic(t.Context()),
				"zone-1",
				fmt.Sprintf("periodic-%d.example.com", i),
			)
			assert.NoError(t, err)
		})
	}

	// The first takes the token at once and the second holds the gate; the other three queue behind it. Three queued
	// alone could also mean the first still holds the gate with the fifth not yet arrived, letting the change-driven
	// read take the gate second, so wait for the server to see the first request too.
	require.Eventually(t, func() bool { return len(a.seen()) == 1 && c.Queued() == 3 }, 5*time.Second, time.Millisecond)

	wg.Go(func() {
		_, err := c.ReadHostname(t.Context(), "zone-1", "change.example.com")
		assert.NoError(t, err)
	})

	wg.Wait()

	var order []string

	for _, r := range a.seen() {
		order = append(order, strings.TrimPrefix(r.path, "/client/v4/zones/zone-1/origin_tls_client_auth/hostnames/"))
	}

	assert.Equal(t, 2, slices.Index(order, "change.example.com"),
		"the change-driven read went behind queued periodic reads: %v", order)
}

// TestErrorsNeverContainSecrets fails every call in several ways, with a fake that echoes the request's token and body
// back, and checks no error contains the token or the private key.
func TestErrorsNeverContainSecrets(t *testing.T) {
	const key = "-----BEGIN PRIVATE KEY----- must never show"

	echo := func(status int) func(w http.ResponseWriter, r request) {
		return func(w http.ResponseWriter, r request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After-Ms", "1")
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, `{"success":false,"errors":[{"code":10000,"message":"request failed"}],`+
				`"echo":{"authorization":%q,"body":%q}}`, r.auth, r.body)
		}
	}

	calls := map[string]func(c *cloudflare.Client, ctx context.Context) error{
		"list zones": func(c *cloudflare.Client, ctx context.Context) error {
			_, err := c.ListZones(ctx)

			return err
		},
		"list certificates": func(c *cloudflare.Client, ctx context.Context) error {
			_, err := c.ListCertificates(ctx, "zone-1")

			return err
		},
		"upload": func(c *cloudflare.Client, ctx context.Context) error {
			_, err := c.Upload(ctx, "zone-1", "LEAF", key)

			return err
		},
		"delete": func(c *cloudflare.Client, ctx context.Context) error {
			return c.Delete(ctx, "zone-1", "cert-1")
		},
		"read hostname": func(c *cloudflare.Client, ctx context.Context) error {
			_, err := c.ReadHostname(ctx, "zone-1", "api.example.com")

			return err
		},
		"write hostname": func(c *cloudflare.Client, ctx context.Context) error {
			return c.WriteHostname(
				ctx,
				"zone-1",
				cloudflare.Write{Hostname: "api.example.com", CertificateID: "cert-1"},
			)
		},
	}

	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusInternalServerError} {
		for name, call := range calls {
			t.Run(fmt.Sprintf("%s %d", name, status), func(t *testing.T) {
				c, _ := serve(t, echo(status))

				err := call(c, t.Context())
				require.Error(t, err)
				assert.NotContains(t, err.Error(), token)
				assert.NotContains(t, err.Error(), key)
				assert.Contains(t, err.Error(), strconv.Itoa(status), "the error still names the status")
			})
		}
	}

	// A dropped connection retries with the SDK's own backoff, so only the upload, whose body holds the key, and a read.
	t.Run("unreachable", func(t *testing.T) {
		c, _ := serve(t, func(w http.ResponseWriter, _ request) {
			conn, _, err := http.NewResponseController(w).Hijack()
			require.NoError(t, err)
			require.NoError(t, conn.Close())
		})

		for _, name := range []string{"upload", "read hostname"} {
			err := calls[name](c, t.Context())
			require.Error(t, err, name)
			assert.NotContains(t, err.Error(), token, name)
			assert.NotContains(t, err.Error(), key, name)
		}
	})
}
