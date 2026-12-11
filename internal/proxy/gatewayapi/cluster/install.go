package cluster

import (
	"context"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// RequiredKinds are the Gateway API kinds the snapshot reads.
var RequiredKinds = []string{"GatewayClass", "Gateway", "HTTPRoute"}

// Installed reports whether the API server serves every required kind.
func Installed(d discovery.DiscoveryInterface) (bool, error) {
	resources, err := d.ServerResourcesForGroupVersion(gatewayv1.GroupVersion.String())
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, kind := range RequiredKinds {
		if !slices.ContainsFunc(resources.APIResources, func(r metav1.APIResource) bool { return r.Kind == kind }) {
			return false, nil
		}
	}
	return true, nil
}

// RecheckInterval is how often a component without the CRDs checks again.
const RecheckInterval = 30 * time.Second

// Watcher polls Installed until it reports true, then calls OnInstalled and
// returns. Every replica runs it, leader or not.
type Watcher struct {
	Installed   func() (bool, error)
	Interval    time.Duration
	OnInstalled func()
}

func (w *Watcher) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("gateway-api-watcher")
	ticker := time.NewTicker(w.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		installed, err := w.Installed()
		if err != nil {
			logger.Error(err, "checking for the Gateway API CRDs")
			continue
		}
		if installed {
			w.OnInstalled()
			return nil
		}
	}
}

func (w *Watcher) NeedLeaderElection() bool { return false }
