package integration_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
)

// lease reads the replicas' Lease.
func lease(t *testing.T, c cluster) *coordinationv1.Lease {
	t.Helper()

	var l coordinationv1.Lease
	require.NoError(t, c.client.Get(t.Context(), client.ObjectKey{
		Namespace: c.namespace,
		Name:      kube.DefaultLeaderElectionID,
	}, &l))

	return &l
}

func holder(l *coordinationv1.Lease) string {
	if l.Spec.HolderIdentity == nil {
		return ""
	}

	return *l.Spec.HolderIdentity
}

// TestLeaseReleasedOnStop stops the leader and checks it cleared the lease's holder before its run returned nil, and
// that another replica then takes the lease.
func TestLeaseReleasedOnStop(t *testing.T) {
	c := startCluster(t)
	file := configure(t, c)

	first := startReplica(t, file)
	first.release()
	require.Eventually(t, first.elected, eventually, 50*time.Millisecond, "the first replica never led")

	firstHolder := holder(lease(t, c))
	require.NotEmpty(t, firstHolder)

	require.NoError(t, first.stop(t), "a cancelled run is a clean stop")
	assert.Empty(t, holder(lease(t, c)), "the stopped leader kept the lease")

	second := startReplica(t, file)
	second.release()
	require.Eventually(t, second.elected, eventually, 50*time.Millisecond, "the second replica never took the lease")

	secondHolder := holder(lease(t, c))
	assert.NotEmpty(t, secondHolder)
	assert.NotEqual(t, firstHolder, secondHolder)
}

// TestLeaseTakenEndsTheRun overwrites the leader's lease with another holder and checks that the leader's run ends
// with an error saying the lease was lost, and that it never writes the lease again. On a lease lost without being
// stopped, controller-runtime skips graceful shutdown, so nothing waits for its other leader-only work to stop first;
// the process exits on the error.
func TestLeaseTakenEndsTheRun(t *testing.T) {
	c := startCluster(t)
	file := configure(t, c)
	leader := startReplica(t, file)
	leader.release()

	require.Eventually(t, leader.elected, eventually, 50*time.Millisecond, "the replica never led")

	var taken *coordinationv1.Lease

	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		taken = lease(t, c)
		now := metav1.NowMicro()
		taken.Spec.HolderIdentity = new("intruder")
		taken.Spec.AcquireTime = &now
		taken.Spec.RenewTime = &now
		taken.Spec.LeaseDurationSeconds = new(int32(3600))

		return c.client.Update(t.Context(), taken)
	}))

	require.ErrorContains(t, leader.wait(t), "leader election lost")

	unchanged := func() bool {
		after := lease(t, c)

		return holder(after) == "intruder" && after.ResourceVersion == taken.ResourceVersion
	}

	require.True(t, unchanged(), "the old leader wrote the lease after losing it")

	// Watched for several retry periods, in which a leader elector still running would try to take the lease back.
	tick := time.NewTicker(fastLease.RetryPeriod / 4)
	defer tick.Stop()

	for deadline := time.Now().Add(5 * fastLease.RetryPeriod); time.Now().Before(deadline); <-tick.C {
		require.True(t, unchanged(), "the old leader wrote the lease after its run ended")
	}
}
