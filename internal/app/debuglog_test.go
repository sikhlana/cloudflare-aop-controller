package app_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"

	"go.saifmahmud.name/pkg/log"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/app"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/config/configtest"
)

const stopSequence = "error received after stop sequence was engaged"

type record struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
	Err   string `json:"err"`
}

// logThroughApp builds the app's logger, as log.Module does under kernel, with the infrastructure tier's middleware
// and debug switched as given, logs each entry through a controller-runtime style logr.Logger on its handler, and
// returns the records written.
func logThroughApp(t *testing.T, debug bool, entries func(logr.Logger)) []record {
	t.Helper()
	configtest.Isolate(t)

	var (
		out    bytes.Buffer
		logger *slog.Logger
	)

	fxtest.New(t,
		log.Module,
		log.WithDestination(&out),
		log.WithDebug(debug),
		app.InfrastructureModules(),
		fx.Populate(&logger),
	).RequireStart().RequireStop()

	entries(logr.FromSlogHandler(logger.Handler()))

	var records []record

	for line := range strings.Lines(out.String()) {
		var r record

		require.NoError(t, json.Unmarshal([]byte(line), &r), line)

		records = append(records, r)
	}

	return records
}

// TestCleanStopLeaseRecordIsDebug logs controller-runtime's report of the lease it releases on a clean stop, and the
// same message with another error, and checks only the first is lowered to Debug.
func TestCleanStopLeaseRecordIsDebug(t *testing.T) {
	entries := func(l logr.Logger) {
		l.Error(errors.New("leader election lost"), stopSequence)
		l.Error(errors.New("failed waiting for all runnables to end"), stopSequence)
		l.Error(errors.New("leader election lost"), "problem running manager")
	}

	t.Run("debug on", func(t *testing.T) {
		assert.Equal(t, []record{
			{Level: "DEBUG", Msg: stopSequence, Err: "leader election lost"},
			{Level: "ERROR", Msg: stopSequence, Err: "failed waiting for all runnables to end"},
			{Level: "ERROR", Msg: "problem running manager", Err: "leader election lost"},
		}, logThroughApp(t, true, entries))
	})

	t.Run("debug off", func(t *testing.T) {
		assert.Equal(t, []record{
			{Level: "ERROR", Msg: stopSequence, Err: "failed waiting for all runnables to end"},
			{Level: "ERROR", Msg: "problem running manager", Err: "leader election lost"},
		}, logThroughApp(t, false, entries))
	})
}

// TestReconcilerErrorRecordIsDebug logs controller-runtime's record of a failed zone reconcile beside the controller's
// own Warn line for the same failure, and another Error record, and checks only controller-runtime's is lowered.
func TestReconcilerErrorRecordIsDebug(t *testing.T) {
	const failed = "reconciling the zone failed; nothing after the failure was changed"

	cause := errors.New("list certificates: 500 Internal Server Error")
	entries := func(l logr.Logger) {
		l.WithValues("controller", "zones", "zone", "example.com").Error(cause, "Reconciler error")
		slog.New(logr.ToSlogHandler(l)).Warn(failed, slog.String("error", cause.Error()))
		l.Error(cause, "Reconciler failed to start")
	}

	t.Run("debug on", func(t *testing.T) {
		got := logThroughApp(t, true, entries)

		require.Len(t, got, 3)
		assert.Equal(t, record{Level: "DEBUG", Msg: "Reconciler error", Err: cause.Error()}, got[0])
		assert.Equal(t, record{Level: "WARN", Msg: failed}, got[1], "the controller's own line still appears")
		assert.Equal(t, record{Level: "ERROR", Msg: "Reconciler failed to start", Err: cause.Error()}, got[2])
	})

	t.Run("debug off", func(t *testing.T) {
		got := logThroughApp(t, false, entries)

		require.Len(t, got, 2)
		assert.Equal(t, record{Level: "WARN", Msg: failed}, got[0], "the controller's own line still appears")
		assert.Equal(t, record{Level: "ERROR", Msg: "Reconciler failed to start", Err: cause.Error()}, got[1])
	})
}
