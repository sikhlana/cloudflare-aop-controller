package metrics_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	otelmetric "go.opentelemetry.io/otel/metric"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"
	"k8s.io/client-go/util/workqueue"

	"go.saifmahmud.name/pkg/http/httpserver"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/app"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/config/configtest"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/metrics"
)

// typeLine is a metric family's TYPE line in the Prometheus text format, capturing the family's name.
var typeLine = regexp.MustCompile(`(?m)^# TYPE (\S+) `)

// TestMetricsServesEverything serves the metrics server from the app's graph on a free port, records a workqueue item
// through controller-runtime's metrics and a counter through the app's MeterProvider, and checks one scrape returns
// both, with Go and process metrics, and no family twice.
func TestMetricsServesEverything(t *testing.T) {
	configtest.Isolate(t)

	var (
		srv      *httpserver.Server
		provider otelmetric.MeterProvider
	)

	fxApp := fxtest.New(t,
		app.Modules(),
		fx.Supply(
			slog.New(slog.DiscardHandler),
			metrics.Config{Host: "127.0.0.1"},
		),
		fx.Populate(&provider),
		fx.Invoke(fx.Annotate(func(s *httpserver.Server) { srv = s }, fx.ParamTags(httpserver.NameTag(metrics.Name)))),
	)

	fxApp.RequireStart()
	defer fxApp.RequireStop()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	require.NoError(t, srv.Listen(ctx))

	done := make(chan error, 1)

	go func() { done <- srv.Serve(ctx) }()

	counter, err := provider.Meter("metrics-test").Int64Counter("aop_test_events")
	require.NoError(t, err)
	counter.Add(ctx, 3)

	queue := workqueue.NewTypedWithConfig(workqueue.TypedQueueConfig[string]{Name: "metrics-test"})
	defer queue.ShutDown()

	queue.Add("item")

	body := scrape(ctx, t, "http://"+srv.Addr().String()+"/metrics")

	families := map[string]int{}

	for _, m := range typeLine.FindAllStringSubmatch(body, -1) {
		families[m[1]]++
	}

	for name, n := range families {
		assert.Equal(t, 1, n, "family %s served more than once", name)
	}

	assert.Contains(t, families, "workqueue_adds_total", "controller-runtime's workqueue metrics")
	assert.Contains(t, families, "go_goroutines", "controller-runtime's Go collector")
	assert.Contains(t, families, "aop_test_events_total", "the app's OTel instruments")
	assert.Regexp(t, `(?m)^aop_test_events_total(\{[^}]*\})? 3$`, body)

	cancel()
	require.NoError(t, <-done)
}

func scrape(ctx context.Context, t *testing.T, url string) string {
	t.Helper()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	require.NoError(t, err)

	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer res.Body.Close()

	require.Equal(t, http.StatusOK, res.StatusCode)
	assert.True(t, strings.HasPrefix(res.Header.Get("Content-Type"), "text/plain"), res.Header.Get("Content-Type"))

	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)

	return string(b)
}
