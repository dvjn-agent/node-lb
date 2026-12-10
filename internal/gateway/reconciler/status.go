package reconciler

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/dvjn/node-lb/internal/gateway"
)

// StatusReconciler runs on the elected leader only. It allocates internal
// ports, owns the group Services and writes every status.
type StatusReconciler struct {
	Client  client.Client
	Options gateway.Options

	lastClassMismatch string
}

func (r *StatusReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	snapshot, err := ReadSnapshot(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	model := gateway.Resolve(snapshot, r.Options)
	ports, exhausted := gateway.AllocatePorts(model, snapshot.Services, r.Options)

	if err := r.syncServices(ctx, model, snapshot, ports); err != nil {
		return ctrl.Result{}, err
	}

	now := metav1.Now()
	for _, class := range model.Classes {
		updated := class.Class.DeepCopy()
		if gateway.ApplyClassStatus(updated, gateway.ClassConditions(class), now) {
			if err := r.Client.Status().Update(ctx, updated); err != nil {
				return ctrl.Result{}, fmt.Errorf("updating status of GatewayClass %s: %w", updated.Name, err)
			}
		}
	}
	for _, g := range model.Gateways {
		updated := g.Gateway.DeepCopy()
		want := gateway.GatewayStatus(g, gateway.GroupService(snapshot.Services, g.Group, r.Options), exhausted[g.Group])
		if gateway.ApplyGatewayStatus(updated, want, now) {
			if err := r.Client.Status().Update(ctx, updated); err != nil {
				return ctrl.Result{}, fmt.Errorf("updating status of Gateway %s: %w", g.Key, err)
			}
		}
	}
	for _, route := range model.Routes {
		updated := route.Route.DeepCopy()
		if gateway.ApplyRouteStatus(updated, gateway.RouteParents(route, r.Options.ControllerName), r.Options.ControllerName, now) {
			if err := r.Client.Status().Update(ctx, updated); err != nil {
				return ctrl.Result{}, fmt.Errorf("updating status of HTTPRoute %s: %w", route.Key, err)
			}
		}
	}
	return ctrl.Result{}, nil
}

// syncServices creates and updates one Service per group and deletes the
// managed Services of groups that no longer need one.
func (r *StatusReconciler) syncServices(ctx context.Context, model gateway.Model, snapshot gateway.Snapshot, ports gateway.PortMap) error {
	logger := log.FromContext(ctx)
	wanted := map[string]bool{}
	var mismatched []string
	for _, group := range model.Groups {
		desired := gateway.DesiredService(group, ports[group.Name], r.Options)
		if desired == nil {
			continue
		}
		wanted[desired.Name] = true
		live := gateway.GroupService(snapshot.Services, group.Name, r.Options)
		if live == nil {
			if err := r.Client.Create(ctx, desired); err != nil {
				return fmt.Errorf("creating Service %s/%s: %w", desired.Namespace, desired.Name, err)
			}
			logger.Info("created group Service", "service", desired.Name, "group", group.Name)
			continue
		}
		if !equality.Semantic.DeepEqual(live.Spec.LoadBalancerClass, desired.Spec.LoadBalancerClass) {
			mismatched = append(mismatched, live.Name)
		}
		if merged, changed := gateway.MergeService(live, desired); changed {
			if err := r.Client.Update(ctx, merged); err != nil {
				return fmt.Errorf("updating Service %s/%s: %w", merged.Namespace, merged.Name, err)
			}
		}
	}
	if fingerprint := fmt.Sprint(mismatched); fingerprint != r.lastClassMismatch {
		r.lastClassMismatch = fingerprint
		if len(mismatched) > 0 {
			logger.Info("group Services carry another loadBalancerClass, which cannot change; delete them to recreate",
				"services", mismatched)
		}
	}

	for i := range snapshot.Services {
		service := &snapshot.Services[i]
		if service.Namespace != r.Options.Namespace || service.Labels[gateway.ManagedByLabel] != gateway.ManagedByValue ||
			wanted[service.Name] || service.DeletionTimestamp != nil {
			continue
		}
		if err := r.Client.Delete(ctx, service, client.Preconditions{UID: &service.UID}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting Service %s: %w", types.NamespacedName{Namespace: service.Namespace, Name: service.Name}, err)
		}
		logger.Info("deleted group Service", "service", service.Name)
	}
	return nil
}

func (r *StatusReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return watchAll(ctrl.NewControllerManagedBy(mgr).Named("gateway-status")).Complete(r)
}
