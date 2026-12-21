package app_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/app"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/config/configtest"
)

// lockedBuffer is a bytes.Buffer safe for the concurrent writes loggers may make.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.Write(p)
}

func (b *lockedBuffer) messages(t *testing.T) []string {
	t.Helper()

	b.mu.Lock()
	defer b.mu.Unlock()

	var msgs []string

	for line := range strings.Lines(b.buf.String()) {
		var record struct {
			Msg string `json:"msg"`
		}

		require.NoError(t, json.Unmarshal([]byte(line), &record), line)

		msgs = append(msgs, record.Msg)
	}

	return msgs
}

// TestInfrastructureInstallsLoggers builds the infrastructure tier with a logger writing JSON to a buffer, and checks
// that controller-runtime's and klog's process-wide loggers write through it once the app is built.
func TestInfrastructureInstallsLoggers(t *testing.T) {
	configtest.Isolate(t)

	var out lockedBuffer

	fxApp := fxtest.New(t,
		app.InfrastructureModules(),
		fx.Supply(slog.New(slog.NewJSONHandler(&out, nil))),
	)

	fxApp.RequireStart()
	defer fxApp.RequireStop()

	ctrl.Log.WithName("test").Info("from controller-runtime")
	klog.InfoS("from klog")
	klog.Flush()

	msgs := out.messages(t)
	assert.Contains(t, msgs, "from controller-runtime")
	assert.Contains(t, msgs, "from klog")
}
