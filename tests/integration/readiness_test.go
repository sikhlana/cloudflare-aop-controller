package integration_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReadinessFollowsTheManager runs two replicas: readiness fails before each one's manager starts, passes once its
// caches have synced, on the leader and on the standby alike, and fails again once the run is cancelled.
func TestReadinessFollowsTheManager(t *testing.T) {
	file := configure(t, startCluster(t))

	leader := startReplica(t, file)
	assert.Equal(t, http.StatusServiceUnavailable, leader.readiness(t), "ready before the manager started")
	assert.Equal(t, http.StatusOK, leader.liveness(t), "live before the caches sync")

	leader.release()
	require.Eventually(t, leader.elected, eventually, 50*time.Millisecond, "the first replica never led")
	require.Eventually(t, func() bool {
		return leader.readiness(t) == http.StatusOK
	}, eventually, 50*time.Millisecond, "the leader never became ready")

	standby := startReplica(t, file)
	assert.Equal(t, http.StatusServiceUnavailable, standby.readiness(t), "ready before the manager started")

	standby.release()
	require.Eventually(t, func() bool {
		return standby.readiness(t) == http.StatusOK
	}, eventually, 50*time.Millisecond, "the standby never became ready")
	assert.False(t, standby.elected(), "the standby took the lease while the leader held it")

	leader.cancel()
	require.Eventually(t, func() bool {
		return leader.readiness(t) == http.StatusServiceUnavailable
	}, eventually, 20*time.Millisecond, "readiness kept passing after the run was cancelled")
	require.NoError(t, leader.stop(t))
}
