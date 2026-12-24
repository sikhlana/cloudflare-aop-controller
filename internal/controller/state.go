package controller

//go:generate go tool mockgen -destination=mock_state_test.go -package=controller_test . ClusterState

import (
	"context"
	"errors"
	"fmt"

	"go.uber.org/fx"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
)

// The CA Secret's keys, as a kubernetes.io/tls Secret holds them.
const (
	secretCertificateKey = "tls.crt"
	secretPrivateKeyKey  = "tls.key"
)

// ErrMissingKey is a CA Secret or trust bundle ConfigMap without the key the controller reads.
var ErrMissingKey = errors.New("missing key")

// PKI is what the CA Secret and the trust bundle hold, each with the error reading it: the CA when CAErr is nil, and
// the bundle when BundleErr is nil.
type PKI struct {
	CA        leaves.CA
	CAErr     error
	Bundle    leaves.Bundle
	BundleErr error
}

// ClusterState is what the controller reads from the cluster, through the manager's cache: the desired hostnames and
// the PKI.
type ClusterState interface {
	// Desired returns each managed zone's desired hostnames and the hostnames skipped, from the cached Gateways, routes
	// and Namespaces.
	Desired(ctx context.Context) (discovery.Result, error)

	// PKI reads the CA Secret and the trust bundle.
	PKI(ctx context.Context) PKI

	// Bundle reads the trust bundle alone, failing when it's missing, unreadable or holds no certificate.
	Bundle(ctx context.Context) (leaves.Bundle, error)

	// Reference refers to the Gateway or route of kind at key, as an Event's regarding object, with its UID and resource
	// version from the cache when it's there, so kubectl describe finds the Event.
	Reference(ctx context.Context, kind string, key types.NamespacedName) *corev1.ObjectReference
}

// ClusterStateParams is what NewClusterState takes from the graph.
type ClusterStateParams struct {
	fx.In

	Manager     manager.Manager
	Discovery   *discovery.Discovery
	Namespace   kube.Namespace
	CASecret    kube.CASecretConfig
	TrustBundle kube.TrustBundleConfig
}

// NewClusterState returns the ClusterState read from the manager's cache, which holds the CA Secret and the bundle
// ConfigMap by name only.
func NewClusterState(p ClusterStateParams) ClusterState {
	return NewClusterStateOn(p.Manager.GetClient(), p)
}

// NewClusterStateOn returns the ClusterState read through reader, such as the manager's API reader, which needs no
// started cache, for a command that starts none. It takes everything but the manager from p.
func NewClusterStateOn(reader client.Reader, p ClusterStateParams) ClusterState {
	return &clusterState{
		reader:    reader,
		discovery: p.Discovery,
		caSecret:  p.CASecret.Key(p.Namespace),
		bundle:    p.TrustBundle.ConfigMap(p.Namespace),
		bundleKey: p.TrustBundle.Key,
	}
}

type clusterState struct {
	reader    client.Reader
	discovery *discovery.Discovery
	caSecret  types.NamespacedName
	bundle    types.NamespacedName
	bundleKey string
}

func (s *clusterState) Desired(ctx context.Context) (discovery.Result, error) {
	var (
		gateways   gatewayv1.GatewayList
		httpRoutes gatewayv1.HTTPRouteList
		grpcRoutes gatewayv1.GRPCRouteList
		namespaces corev1.NamespaceList
	)

	for _, list := range []client.ObjectList{&gateways, &httpRoutes, &grpcRoutes, &namespaces} {
		if err := s.reader.List(ctx, list); err != nil {
			return discovery.Result{}, fmt.Errorf("listing from the cache: %w", err)
		}
	}

	return s.discovery.Desired(discovery.Input{
		Gateways:   gateways.Items,
		HTTPRoutes: httpRoutes.Items,
		GRPCRoutes: grpcRoutes.Items,
		Namespaces: namespaces.Items,
	}), nil
}

func (s *clusterState) Reference(ctx context.Context, kind string, key types.NamespacedName) *corev1.ObjectReference {
	ref := &corev1.ObjectReference{
		APIVersion: gatewayv1.GroupVersion.String(),
		Kind:       kind,
		Namespace:  key.Namespace,
		Name:       key.Name,
	}

	var obj client.Object

	switch kind {
	case gatewayKind:
		obj = &gatewayv1.Gateway{}
	case discovery.KindHTTPRoute:
		obj = &gatewayv1.HTTPRoute{}
	case discovery.KindGRPCRoute:
		obj = &gatewayv1.GRPCRoute{}
	default:
		return ref
	}

	if err := s.reader.Get(ctx, key, obj); err == nil {
		ref.UID, ref.ResourceVersion = obj.GetUID(), obj.GetResourceVersion()
	}

	return ref
}

func (s *clusterState) PKI(ctx context.Context) PKI {
	var p PKI

	p.CA, p.CAErr = s.ca(ctx)
	p.Bundle, p.BundleErr = s.Bundle(ctx)

	return p
}

func (s *clusterState) ca(ctx context.Context) (leaves.CA, error) {
	var secret corev1.Secret

	if err := s.reader.Get(ctx, s.caSecret, &secret); err != nil {
		return leaves.CA{}, fmt.Errorf("reading the CA Secret %s: %w", s.caSecret, err)
	}

	certPEM, keyPEM := secret.Data[secretCertificateKey], secret.Data[secretPrivateKeyKey]

	if len(certPEM) == 0 || len(keyPEM) == 0 {
		return leaves.CA{}, fmt.Errorf("reading the CA Secret %s: %w %s or %s", s.caSecret, ErrMissingKey,
			secretCertificateKey, secretPrivateKeyKey)
	}

	ca, err := leaves.ParseCA(certPEM, keyPEM)
	if err != nil {
		return leaves.CA{}, fmt.Errorf("reading the CA Secret %s: %w", s.caSecret, err)
	}

	return ca, nil
}

func (s *clusterState) Bundle(ctx context.Context) (leaves.Bundle, error) {
	var cm corev1.ConfigMap

	if err := s.reader.Get(ctx, s.bundle, &cm); err != nil {
		return leaves.Bundle{}, fmt.Errorf("reading the trust bundle %s: %w", s.bundle, err)
	}

	value, ok := cm.Data[s.bundleKey]

	if !ok {
		return leaves.Bundle{}, fmt.Errorf("reading the trust bundle %s: %w %s", s.bundle, ErrMissingKey, s.bundleKey)
	}

	bundle, err := leaves.ParseBundle([]byte(value))
	if err != nil {
		return leaves.Bundle{}, fmt.Errorf("reading the trust bundle %s: %w", s.bundle, err)
	}

	return bundle, nil
}
