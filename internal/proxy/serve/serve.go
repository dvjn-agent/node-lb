// Package serve loads the proxy's Caddy config on every pod.
package serve

import (
	"context"
	"fmt"

	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	"github.com/dvjn/node-lb/internal/proxy"
	"github.com/dvjn/node-lb/internal/proxy/caddyconfig"
	"github.com/dvjn/node-lb/internal/proxy/gatewayapi"
	"github.com/dvjn/node-lb/internal/proxy/gatewayapi/cluster"
)

type Loader interface {
	Load(config []byte) error
}

// Reconciler runs on every pod and loads the config the local Caddy serves.
// It only reads from the cluster.
type Reconciler struct {
	Client  client.Reader
	Loader  Loader
	Options gatewayapi.Options
	Proxy   proxy.Options
	Caddy   caddyconfig.Options
}

func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	snapshot, err := cluster.Read(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	plan := gatewayapi.Resolve(snapshot, r.Options).Plan()
	config, err := caddyconfig.Render(plan, proxy.ServedPorts(plan, snapshot.Services, r.Proxy), r.Caddy)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("rendering Caddy config: %w", err)
	}
	if err := r.Loader.Load(config); err != nil {
		return ctrl.Result{}, fmt.Errorf("loading Caddy config: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return cluster.Watch(ctrl.NewControllerManagedBy(mgr).
		Named("proxy-serve").
		WithOptions(controller.Options{NeedLeaderElection: ptr.To(false)}), "proxy-serve").
		Complete(r)
}
