package kube

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"go.uber.org/fx"
)

// inClusterNamespacePath is where Kubernetes mounts the namespace of a pod's service account.
const inClusterNamespacePath = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// ErrNoNamespace is a controller running outside a cluster with no kubernetes.namespace set.
var ErrNoNamespace = errors.New("no namespace: set kubernetes.namespace when running outside a cluster")

// Namespace is the namespace the controller runs in: it holds the lease, the record, and by default the CA Secret and
// the trust bundle.
type Namespace string

// NamespaceParams is what NewNamespace takes from the graph.
type NamespaceParams struct {
	fx.In

	Config Config
}

// NewNamespace returns the configured namespace, or the pod's own when the controller runs in a cluster. It fails with
// ErrNoNamespace when there's neither.
func NewNamespace(p NamespaceParams) (Namespace, error) {
	return resolveNamespace(p.Config, inClusterNamespacePath)
}

func resolveNamespace(c Config, inClusterPath string) (Namespace, error) {
	if c.Namespace != "" {
		return Namespace(c.Namespace), nil
	}

	b, err := os.ReadFile(inClusterPath)

	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNoNamespace
	}

	if err != nil {
		return "", fmt.Errorf("reading the in-cluster namespace: %w", err)
	}

	return Namespace(strings.TrimSpace(string(b))), nil
}

// orNamespace returns namespace, or the controller's own when it's empty.
func orNamespace(namespace string, own Namespace) string {
	if namespace == "" {
		return string(own)
	}

	return namespace
}
