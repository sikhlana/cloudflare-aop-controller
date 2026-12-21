package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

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
// with an error, its leader-only work stops first, and it writes the lease no more.
func TestLeaseTakenEndsTheRun(t *testing.T) {
	c := startCluster(t)
	file := configure(t, c)

	leader := startReplica(t, file)

	leading := make(chan struct{})
	stopped := make(chan struct{})

	require.NoError(t, leader.manager.Add(manager.RunnableFunc(func(ctx context.Context) error {
		close(leading)
		<-ctx.Done()
		close(stopped)

		return nil
	})))

	leader.release()
	require.Eventually(t, leader.elected, eventually, 50*time.Millisecond, "the replica never led")
	<-leading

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

	select {
	case <-stopped:
	default:
		assert.Fail(t, "leader-only work was still running when the run ended")
	}

	after := lease(t, c)
	assert.Equal(t, "intruder", holder(after), "the old leader took the lease back")
	assert.Equal(t, taken.ResourceVersion, after.ResourceVersion, "the old leader wrote the lease after losing it")
}
