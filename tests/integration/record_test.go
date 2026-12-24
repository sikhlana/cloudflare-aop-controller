package integration_test

import (
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
)

const recordName = "cloudflare-aop-controller-record"

// newRecord returns a record in the test's namespace, read and written through an unstarted manager, as the leader's
// is: its API reader bypasses the cache and its client writes straight to the API server.
func newRecord(t *testing.T, c cluster) *links.Record {
	t.Helper()

	mgr, err := ctrl.NewManager(c.config, ctrl.Options{
		Scheme:                 testScheme(t),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	require.NoError(t, err)

	return links.NewRecord(links.RecordParams{
		Manager:   mgr,
		Namespace: kube.Namespace(c.namespace),
		Config:    links.RecordConfig{Name: recordName},
	})
}

// recorded reads the record ConfigMap's data straight from the API server.
func recorded(t *testing.T, c cluster) map[string]string {
	t.Helper()

	var cm corev1.ConfigMap
	require.NoError(t, c.client.Get(t.Context(), client.ObjectKey{Namespace: c.namespace, Name: recordName}, &cm))

	return cm.Data
}

func TestRecordCreatedOnFirstWrite(t *testing.T) {
	c := startCluster(t)
	r := newRecord(t, c)

	loaded, err := r.Load(t.Context())
	require.NoError(t, err)
	assert.Empty(t, loaded, "no record yet reads as empty")

	err = c.client.Get(t.Context(), client.ObjectKey{Namespace: c.namespace, Name: recordName}, &corev1.ConfigMap{})
	require.True(t, apierrors.IsNotFound(err), "loading creates nothing")

	require.NoError(t, r.Add(t.Context(), "example.com", "api.example.com"))
	assert.Equal(t, map[string]string{"example.com": "api.example.com\n"}, recorded(t, c),
		"the hostname is recorded once Add returns, before any link write")
}

func TestRecordKeepsOneKeyPerZone(t *testing.T) {
	c := startCluster(t)
	r := newRecord(t, c)

	require.NoError(t, r.Add(t.Context(), "example.com", "www.example.com", "api.example.com"))
	require.NoError(t, r.Add(t.Context(), "example.org", "shop.example.org"))
	require.NoError(t, r.Add(t.Context(), "example.com", "api.example.com"))

	assert.Equal(t, map[string]string{
		"example.com": "api.example.com\nwww.example.com\n",
		"example.org": "shop.example.org\n",
	}, recorded(t, c))
	assert.Equal(t, []string{"api.example.com", "www.example.com"}, r.Hostnames("example.com"))
}

func TestRecordRemovesAfterVoid(t *testing.T) {
	c := startCluster(t)
	r := newRecord(t, c)

	require.NoError(t, r.Add(t.Context(), "example.com", "api.example.com", "old.example.com"))
	require.NoError(t, r.Add(t.Context(), "example.org", "shop.example.org"))

	require.NoError(t, r.Remove(t.Context(), "example.com", "old.example.com"))
	assert.Equal(t, map[string]string{
		"example.com": "api.example.com\n",
		"example.org": "shop.example.org\n",
	}, recorded(t, c), "the voided hostname is forgotten once Remove returns")

	require.NoError(t, r.Remove(t.Context(), "example.org", "shop.example.org"))
	assert.Equal(
		t,
		map[string]string{"example.com": "api.example.com\n"},
		recorded(t, c),
		"an empty zone loses its key",
	)
}

func TestRecordLoadsAfterARestart(t *testing.T) {
	c := startCluster(t)

	require.NoError(t, newRecord(t, c).Add(t.Context(), "example.com", "api.example.com", "www.example.com"))

	restarted := newRecord(t, c)

	loaded, err := restarted.Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"example.com": {"api.example.com", "www.example.com"}}, loaded)
	assert.Equal(t, []string{"api.example.com", "www.example.com"}, restarted.Hostnames("example.com"))
}

// recordExists reports whether the record ConfigMap exists.
func recordExists(t *testing.T, c cluster) bool {
	t.Helper()

	err := c.client.Get(t.Context(), client.ObjectKey{Namespace: c.namespace, Name: recordName}, &corev1.ConfigMap{})
	require.NoError(t, client.IgnoreNotFound(err))

	return err == nil
}

// TestRecordDeletedOnceEmpty deletes the record once it names no hostname, and counts a record that's already gone,
// or was never created, as deleted.
func TestRecordDeletedOnceEmpty(t *testing.T) {
	c := startCluster(t)
	r := newRecord(t, c)

	require.NoError(t, r.Delete(t.Context()), "a record never created counts as deleted")

	require.NoError(t, r.Add(t.Context(), "example.com", "api.example.com"))
	require.NoError(t, r.Remove(t.Context(), "example.com", "api.example.com"))
	require.True(t, recordExists(t, c), "an emptied record stays until it's deleted")

	require.NoError(t, r.Delete(t.Context()))
	assert.False(t, recordExists(t, c))
	require.NoError(t, r.Delete(t.Context()), "deleting it again is done already")
}

func TestRecordNamingAHostnameIsKept(t *testing.T) {
	c := startCluster(t)
	r := newRecord(t, c)

	require.NoError(t, r.Add(t.Context(), "example.com", "old.example.com"))
	require.NoError(t, r.Delete(t.Context()))

	assert.Equal(t, map[string]string{"example.com": "old.example.com\n"}, recorded(t, c))
}

// TestRecordDeleteLosesNoConcurrentWrite has another writer record a hostname after the record was emptied: the delete
// fails with a conflict and the hostname stays recorded.
func TestRecordDeleteLosesNoConcurrentWrite(t *testing.T) {
	c := startCluster(t)
	r := newRecord(t, c)

	require.NoError(t, r.Add(t.Context(), "example.com", "api.example.com"))
	require.NoError(t, r.Remove(t.Context(), "example.com", "api.example.com"))

	update(t, c, types.NamespacedName{Namespace: c.namespace, Name: recordName}, &corev1.ConfigMap{},
		func(cm *corev1.ConfigMap) { cm.Data = map[string]string{"example.org": "shop.example.org\n"} })

	err := r.Delete(t.Context())
	require.Error(t, err)
	assert.True(t, apierrors.IsConflict(err), "%v", err)
	assert.Equal(t, map[string]string{"example.org": "shop.example.org\n"}, recorded(t, c))
}

// TestRecordAppliesConcurrentZoneChanges records from many zone workers at once and checks every change lands, written
// one at a time by the record's single writer.
func TestRecordAppliesConcurrentZoneChanges(t *testing.T) {
	c := startCluster(t)
	r := newRecord(t, c)

	_, err := r.Load(t.Context())
	require.NoError(t, err)

	const zones = 20

	var wg sync.WaitGroup

	for i := range zones {
		wg.Go(func() {
			zone := fmt.Sprintf("example-%d.com", i)
			assert.NoError(t, r.Add(t.Context(), zone, "api."+zone))
		})
	}

	wg.Wait()

	data := recorded(t, c)
	require.Len(t, data, zones)

	for i := range zones {
		zone := fmt.Sprintf("example-%d.com", i)
		assert.Equal(t, "api."+zone+"\n", data[zone])
	}
}

// TestRecordRetriesAConflictingUpdate has a stale former leader record a hostname after this leader loaded the record,
// and checks this leader's next write retries on the conflict and keeps the stale leader's entry, since a lost entry
// could hide a link nobody would void.
func TestRecordRetriesAConflictingUpdate(t *testing.T) {
	c := startCluster(t)
	r := newRecord(t, c)

	require.NoError(t, r.Add(t.Context(), "example.com", "api.example.com"))

	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cm corev1.ConfigMap

		if err := c.client.Get(
			t.Context(),
			client.ObjectKey{Namespace: c.namespace, Name: recordName},
			&cm,
		); err != nil {
			return err
		}

		cm.Data["example.com"] += "stale.example.com\n"
		cm.Data["example.net"] = "shop.example.net\n"

		return c.client.Update(t.Context(), &cm)
	}))

	require.NoError(t, r.Add(t.Context(), "example.com", "new.example.com"))
	assert.Equal(t, map[string]string{
		"example.com": "api.example.com\nnew.example.com\nstale.example.com\n",
		"example.net": "shop.example.net\n",
	}, recorded(t, c))
}
