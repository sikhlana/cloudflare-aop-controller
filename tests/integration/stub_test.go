package integration_test

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
)

const (
	// stubPrefix is the API's root path on the stub.
	stubPrefix = "/client/v4/"

	// stubMaxCertificates is Cloudflare's cap on hostname certificates per zone.
	stubMaxCertificates = 10
)

// stub is an httptest server standing in for the six Cloudflare endpoints the controller calls, with in-memory zones,
// hostname certificates and links. A written link reads as pending deployment until its activation delay has passed,
// then as active; a hostname with no association answers 404; a zone holds at most 10 certificates; a certificate a
// link holds can't be deleted; and scripted failures answer chosen requests.
type stub struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	zones      []cloudflare.Zone
	certs      map[string][]*stubCert
	links      map[string]map[string]*stubLink
	activation time.Duration
	nextID     int
	failures   []*stubFailure
	keys       []string
	calls      []stubCall

	// onRequest, when set, runs before each request is answered, outside the stub's lock.
	onRequest func(stubCall)
}

type stubCert struct {
	id      string
	pem     string
	expires time.Time

	// status, when set, is listed instead of active.
	status cloudflare.Status
}

type stubLink struct {
	certID  string
	enabled bool
	written time.Time

	// status, when set, is reported instead of the status the activation delay gives.
	status cloudflare.Status
}

// stubCall is one request the stub answered: who sent it, by its token, its method and path, the hostname it names,
// if any, its status, and for a read the link status it reported.
type stubCall struct {
	who        string
	method     string
	path       string
	hostname   string
	status     int
	linkStatus cloudflare.Status
}

// stubFailure answers matching requests with status: those with its method, or any method when it's empty, and a path
// containing its path. It lets after of them through first, then fails times of them; times below 0 never runs out.
type stubFailure struct {
	method     string
	path       string
	status     int
	retryAfter string
	after      int
	times      int
}

// newStub starts a stub whose links activate after activation.
func newStub(t *testing.T, activation time.Duration) *stub {
	t.Helper()

	s := &stub{
		t:          t,
		certs:      map[string][]*stubCert{},
		links:      map[string]map[string]*stubLink{},
		activation: activation,
	}
	s.srv = httptest.NewServer(s)
	t.Cleanup(s.srv.Close)

	return s
}

// baseURL is the API root to give the controller's client.
func (s *stub) baseURL() string {
	return s.srv.URL + stubPrefix
}

// addZone lists a zone and returns its ID.
func (s *stub) addZone(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := "zone-" + strings.ReplaceAll(name, ".", "-")
	s.zones = append(s.zones, cloudflare.Zone{ID: id, Name: name})

	return id
}

// addCertificate uploads a certificate to a zone as another cluster would, and returns its ID.
func (s *stub) addCertificate(zoneID, certPEM string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.addCertificateLocked(zoneID, certPEM)
}

// link links a hostname to a certificate, enabled and already active, as another cluster would.
func (s *stub) link(zoneID, hostname, certID string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.linksOf(zoneID)[hostname] = &stubLink{certID: certID, enabled: true, status: cloudflare.StatusActive}
}

// void removes a hostname's link, as a sibling's void or someone in the dashboard would.
func (s *stub) void(zoneID, hostname string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.linksOf(zoneID), hostname)
}

// setCertificateStatus makes a certificate listed with status from now on, as Cloudflare lists one it's deleting.
func (s *stub) setCertificateStatus(zoneID, id string, status cloudflare.Status) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.cert(zoneID, id).status = status
}

// setStatus makes a hostname's link report status from now on.
func (s *stub) setStatus(zoneID, hostname string, status cloudflare.Status) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.linksOf(zoneID)[hostname].status = status
}

// fail answers the next times requests matching method and a path containing path with status, changing nothing.
func (s *stub) fail(method, path string, status, times int) {
	s.failAfter(method, path, status, 0, times)
}

// failAfter lets after requests matching method and path through, then answers the next times with status.
func (s *stub) failAfter(method, path string, status, after, times int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.failures = append(
		s.failures,
		&stubFailure{method: method, path: path, status: status, after: after, times: times},
	)
}

// rateLimit answers the next times requests matching method and path with 429, asking to wait retryAfter seconds.
func (s *stub) rateLimit(method, path string, retryAfter, times int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.failures = append(s.failures, &stubFailure{
		method:     method,
		path:       path,
		status:     http.StatusTooManyRequests,
		retryAfter: strconv.Itoa(retryAfter),
		times:      times,
	})
}

// beforeEach runs hook before each request the stub answers from now on.
func (s *stub) beforeEach(hook func(stubCall)) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.onRequest = hook
}

// clearFailures stops every scripted failure.
func (s *stub) clearFailures() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.failures = nil
}

// linked returns the certificate each enabled hostname in the zone links to.
func (s *stub) linked(zoneID string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := map[string]string{}

	for h, l := range s.links[zoneID] {
		if l.enabled {
			out[h] = l.certID
		}
	}

	return out
}

// status returns a hostname's link status as a read reports it, or "" when it has none.
func (s *stub) status(zoneID, hostname string) cloudflare.Status {
	s.mu.Lock()
	defer s.mu.Unlock()

	l, ok := s.links[zoneID][hostname]

	if !ok {
		return ""
	}

	return s.statusLocked(l)
}

// certificates returns the zone's certificates by ID, as PEM.
func (s *stub) certificates(zoneID string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := map[string]string{}

	for _, c := range s.certs[zoneID] {
		out[c.id] = c.pem
	}

	return out
}

// owned returns the IDs of the zone's certificates whose subject names cluster.
func (s *stub) owned(zoneID, cluster string) []string {
	s.t.Helper()

	var out []string

	for id, certPEM := range s.certificates(zoneID) {
		cert, err := leaves.ParseCertificate(certPEM)
		require.NoError(s.t, err)

		if cert.Subject.CommonName == cluster {
			out = append(out, id)
		}
	}

	slices.Sort(out)

	return out
}

// privateKeys returns every private key uploaded.
func (s *stub) privateKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.keys)
}

// requests returns the requests answered so far.
func (s *stub) requests() []stubCall {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.calls)
}

// writes returns the uploads, deletes and link writes who made that succeeded; empty who means anyone.
func (s *stub) writes(who string) []stubCall {
	var out []stubCall

	for _, c := range s.requests() {
		if c.method != http.MethodGet && c.status < 300 && (who == "" || c.who == who) {
			out = append(out, c)
		}
	}

	return out
}

// uploads returns how many leaves who uploaded.
func (s *stub) uploads(who string) int {
	n := 0

	for _, c := range s.writes(who) {
		if c.method == http.MethodPost {
			n++
		}
	}

	return n
}

func (s *stub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, stubPrefix)
	call := stubCall{
		who:    strings.TrimSuffix(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "-token"),
		method: r.Method,
		path:   path,
	}

	s.mu.Lock()
	hook := s.onRequest
	s.mu.Unlock()

	if hook != nil {
		hook(call)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if f := s.failureLocked(r.Method, path); f != nil {
		if f.retryAfter != "" {
			w.Header().Set("Retry-After", f.retryAfter)
		}

		call.status = f.status
		s.calls = append(s.calls, call)

		respondStub(w, f.status, nil, "scripted failure")

		return
	}

	status, result, msg := s.route(r, path, &call)
	call.status = status
	s.calls = append(s.calls, call)

	respondStub(w, status, result, msg)
}

func (s *stub) route(r *http.Request, path string, call *stubCall) (int, any, string) {
	if path == "zones" && r.Method == http.MethodGet {
		return http.StatusOK, page(r, s.zoneList()), ""
	}

	zoneID, rest, ok := strings.Cut(strings.TrimPrefix(path, "zones/"), "/origin_tls_client_auth/hostnames")

	if !ok || !strings.HasPrefix(path, "zones/") || !s.hasZone(zoneID) {
		return http.StatusNotFound, nil, "no such route or zone"
	}

	switch {
	case rest == "/certificates" && r.Method == http.MethodGet:
		return http.StatusOK, page(r, s.certificateList(zoneID)), ""
	case rest == "/certificates" && r.Method == http.MethodPost:
		return s.upload(r, zoneID)
	case strings.HasPrefix(rest, "/certificates/") && r.Method == http.MethodDelete:
		return s.delete(zoneID, strings.TrimPrefix(rest, "/certificates/"))
	case rest == "" && r.Method == http.MethodPut:
		return s.write(r, zoneID, call)
	case strings.HasPrefix(rest, "/") && r.Method == http.MethodGet:
		call.hostname = strings.TrimPrefix(rest, "/")

		if l, linked := s.links[zoneID][call.hostname]; linked {
			call.linkStatus = s.statusLocked(l)
		}

		return s.read(zoneID, call.hostname)
	default:
		return http.StatusNotFound, nil, "no such route"
	}
}

func (s *stub) upload(r *http.Request, zoneID string) (int, any, string) {
	var body struct {
		Certificate string `json:"certificate"`
		PrivateKey  string `json:"private_key"`
	}

	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return http.StatusBadRequest, nil, err.Error()
	}

	if len(s.certs[zoneID]) >= stubMaxCertificates {
		return http.StatusBadRequest, nil, "the zone holds the most hostname certificates allowed"
	}

	s.keys = append(s.keys, body.PrivateKey)
	id := s.addCertificateLocked(zoneID, body.Certificate)

	return http.StatusOK, s.certificateJSON(s.cert(zoneID, id), cloudflare.StatusPendingDeployment), ""
}

func (s *stub) delete(zoneID, id string) (int, any, string) {
	if s.cert(zoneID, id) == nil {
		return http.StatusNotFound, nil, "no such certificate"
	}

	for _, l := range s.links[zoneID] {
		if l.certID == id {
			return http.StatusBadRequest, nil, "the certificate is linked to a hostname"
		}
	}

	s.certs[zoneID] = slices.DeleteFunc(s.certs[zoneID], func(c *stubCert) bool { return c.id == id })

	return http.StatusOK, map[string]any{"id": id}, ""
}

func (s *stub) write(r *http.Request, zoneID string, call *stubCall) (int, any, string) {
	var body struct {
		Config []struct {
			Hostname string `json:"hostname"`
			CertID   string `json:"cert_id"`
			Enabled  *bool  `json:"enabled"`
		} `json:"config"`
	}

	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return http.StatusBadRequest, nil, err.Error()
	}

	var result []any

	for _, c := range body.Config {
		call.hostname = c.Hostname

		if c.Enabled == nil {
			delete(s.linksOf(zoneID), c.Hostname)

			call.path += " void"

			continue
		}

		if s.cert(zoneID, c.CertID) == nil {
			return http.StatusBadRequest, nil, "no such certificate"
		}

		l := &stubLink{certID: c.CertID, enabled: *c.Enabled, written: time.Now()}
		s.linksOf(zoneID)[c.Hostname] = l
		result = append(result, s.linkJSON(zoneID, c.Hostname, l))
	}

	return http.StatusOK, result, ""
}

func (s *stub) read(zoneID, hostname string) (int, any, string) {
	l, ok := s.links[zoneID][hostname]

	if !ok {
		return http.StatusNotFound, nil, "no association for the hostname"
	}

	return http.StatusOK, s.linkJSON(zoneID, hostname, l), ""
}

func (s *stub) linkJSON(zoneID, hostname string, l *stubLink) map[string]any {
	out := map[string]any{
		"hostname": hostname,
		"cert_id":  l.certID,
		"enabled":  l.enabled,
		"status":   s.statusLocked(l),
	}

	if c := s.cert(zoneID, l.certID); c != nil {
		out["certificate"] = c.pem
		out["expires_on"] = c.expires.UTC().Format(time.RFC3339)
	}

	return out
}

func (s *stub) statusLocked(l *stubLink) cloudflare.Status {
	switch {
	case l.status != "":
		return l.status
	case time.Since(l.written) < s.activation:
		return cloudflare.StatusPendingDeployment
	default:
		return cloudflare.StatusActive
	}
}

func (s *stub) failureLocked(method, path string) *stubFailure {
	for _, f := range s.failures {
		if f.times == 0 || (f.method != "" && f.method != method) || !strings.Contains(path, f.path) {
			continue
		}

		if f.after > 0 {
			f.after--

			continue
		}

		if f.times > 0 {
			f.times--
		}

		return f
	}

	return nil
}

func (s *stub) addCertificateLocked(zoneID, certPEM string) string {
	s.t.Helper()

	cert, err := leaves.ParseCertificate(certPEM)
	require.NoError(s.t, err)

	s.nextID++
	id := fmt.Sprintf("cert-%03d", s.nextID)
	s.certs[zoneID] = append(s.certs[zoneID], &stubCert{id: id, pem: certPEM, expires: cert.NotAfter})

	return id
}

func (s *stub) cert(zoneID, id string) *stubCert {
	for _, c := range s.certs[zoneID] {
		if c.id == id {
			return c
		}
	}

	return nil
}

func (s *stub) linksOf(zoneID string) map[string]*stubLink {
	if s.links[zoneID] == nil {
		s.links[zoneID] = map[string]*stubLink{}
	}

	return s.links[zoneID]
}

func (s *stub) hasZone(id string) bool {
	return slices.ContainsFunc(s.zones, func(z cloudflare.Zone) bool { return z.ID == id })
}

func (s *stub) zoneList() []any {
	out := make([]any, 0, len(s.zones))

	for _, z := range s.zones {
		out = append(out, map[string]any{"id": z.ID, "name": z.Name})
	}

	return out
}

func (s *stub) certificateList(zoneID string) []any {
	out := make([]any, 0, len(s.certs[zoneID]))

	for _, c := range s.certs[zoneID] {
		out = append(out, s.certificateJSON(c, cmp.Or(c.status, cloudflare.StatusActive)))
	}

	return out
}

func (*stub) certificateJSON(c *stubCert, status cloudflare.Status) map[string]any {
	return map[string]any{
		"id":          c.id,
		"certificate": c.pem,
		"status":      status,
		"expires_on":  c.expires.UTC().Format(time.RFC3339),
	}
}

// page returns the page of items the request's page and per_page ask for.
func page(r *http.Request, items []any) []any {
	n, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("per_page"))

	n, size = max(n, 1), max(size, 1)
	from := min((n-1)*size, len(items))

	return items[from:min(from+size, len(items))]
}

// respondStub writes Cloudflare's v4 envelope.
func respondStub(w http.ResponseWriter, status int, result any, msg string) {
	errs := []any{}

	if status >= 300 {
		errs = append(errs, map[string]any{"code": status * 10, "message": msg})
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"success":  status < 300,
		"errors":   errs,
		"messages": []any{},
		"result":   result,
	})
}
