package cmd_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.saifmahmud.name/cloudflare-aop-controller/cmd"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/config/configtest"
)

// TestVersion runs version with none of the required settings, no config file and no cluster: it prints the version
// and succeeds.
func TestVersion(t *testing.T) {
	configtest.Isolate(t)
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("KUBECONFIG", "/nonexistent")

	var out bytes.Buffer

	root := cmd.Root()
	root.SetArgs([]string{"version"})
	root.SetOut(&out)
	root.SetErr(&out)

	require.NoError(t, root.Execute())
	assert.Contains(t, out.String(), "cloudflare-aop-controller")
}
