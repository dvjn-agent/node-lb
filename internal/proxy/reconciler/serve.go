// Package reconciler runs the proxy's serve and status loops.
package reconciler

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

// ServeReconciler runs on every pod and loads the config the local Caddy
// serves. It only reads from the cluster.
type ServeReconciler struct {
	Client  client.Reader
	Loader  Loader
	Options gatewayapi.Options
	Proxy   proxy.Options
	DataDir string
}

func (r *ServeReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	snapshot, err := cluster.Read(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	plan := gatewayapi.Resolve(snapshot, r.Options).Plan()
	config, err := caddyconfig.Render(plan, proxy.ServedPorts(plan, snapshot.Services, r.Proxy), r.DataDir)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("rendering Caddy config: %w", err)
	}
	if err := r.Loader.Load(config); err != nil {
		return ctrl.Result{}, fmt.Errorf("loading Caddy config: %w", err)
	}
	return ctrl.Result{}, nil
}

func (r *ServeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return cluster.Watch(ctrl.NewControllerManagedBy(mgr).
		Named("proxy-serve").
		WithOptions(controller.Options{NeedLeaderElection: ptr.To(false)})).
		Complete(r)
}
