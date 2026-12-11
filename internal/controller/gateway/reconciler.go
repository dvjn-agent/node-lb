// Package gateway runs the controller's Gateway API part: the group
// Services and every Gateway API status.
package gateway

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/proxy"
	"github.com/dvjn/node-lb/internal/proxy/gatewayapi"
	"github.com/dvjn/node-lb/internal/proxy/gatewayapi/cluster"
)

// Reconciler runs on the elected leader only. It allocates internal ports,
// owns the group Services and writes every status.
type Reconciler struct {
	Client  client.Client
	Options gatewayapi.Options
	Proxy   proxy.Options
	// ClassName names a GatewayClass the reconciler creates when no class
	// of that name exists; empty creates none.
	ClassName string

	lastClassMismatch string
}

func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	snapshot, err := cluster.Read(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	if created, err := r.ensureClass(ctx, snapshot); err != nil || created {
		return ctrl.Result{}, err
	}
	model := gatewayapi.Resolve(snapshot, r.Options)
	plan := model.Plan()
	ports, exhausted := proxy.AllocatePorts(plan, snapshot.Services, r.Proxy)

	if err := r.syncServices(ctx, plan, snapshot, ports); err != nil {
		return ctrl.Result{}, err
	}

	now := metav1.Now()
	for _, class := range model.Classes {
		updated := class.Class.DeepCopy()
		if gatewayapi.ApplyClassStatus(updated, gatewayapi.ClassConditions(class), now) {
			if err := r.Client.Status().Update(ctx, updated); err != nil {
				return ctrl.Result{}, fmt.Errorf("updating status of GatewayClass %s: %w", updated.Name, err)
			}
		}
	}
	for _, g := range model.Gateways {
		updated := g.Gateway.DeepCopy()
		want := gatewayapi.GatewayStatus(g, proxy.GroupService(snapshot.Services, g.Group, r.Proxy), exhausted[g.Group])
		if gatewayapi.ApplyGatewayStatus(updated, want, now) {
			if err := r.Client.Status().Update(ctx, updated); err != nil {
				return ctrl.Result{}, fmt.Errorf("updating status of Gateway %s: %w", g.Key, err)
			}
		}
	}
	for _, route := range model.Routes {
		updated := route.Route.DeepCopy()
		if gatewayapi.ApplyRouteStatus(updated, gatewayapi.RouteParents(route, r.Options.ControllerName), r.Options.ControllerName, now) {
			if err := r.Client.Status().Update(ctx, updated); err != nil {
				return ctrl.Result{}, fmt.Errorf("updating status of HTTPRoute %s: %w", route.Key, err)
			}
		}
	}
	return ctrl.Result{}, nil
}

// ensureClass creates the class when it is missing. It never touches an
// existing class, whichever controller it names. Creating it ends the
// reconcile: the class's own event brings a snapshot that holds it, so its
// Gateways never look unmanaged for one pass.
func (r *Reconciler) ensureClass(ctx context.Context, snapshot gatewayapi.Snapshot) (bool, error) {
	if r.ClassName == "" || slices.ContainsFunc(snapshot.GatewayClasses, func(c gatewayv1.GatewayClass) bool { return c.Name == r.ClassName }) {
		return false, nil
	}
	class := &gatewayv1.GatewayClass{
		ObjectMeta: metav1.ObjectMeta{Name: r.ClassName},
		Spec:       gatewayv1.GatewayClassSpec{ControllerName: r.Options.ControllerName},
	}
	err := r.Client.Create(ctx, class)
	if apierrors.IsAlreadyExists(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("creating GatewayClass %s: %w", r.ClassName, err)
	}
	log.FromContext(ctx).Info("created GatewayClass", "gatewayClass", r.ClassName, "controllerName", r.Options.ControllerName)
	return true, nil
}

// syncServices creates and updates one Service per group and deletes the
// managed Services of groups that no longer need one.
func (r *Reconciler) syncServices(ctx context.Context, plan proxy.Plan, snapshot gatewayapi.Snapshot, ports proxy.PortMap) error {
	logger := log.FromContext(ctx)
	wanted := map[string]bool{}
	var mismatched []string
	for _, group := range plan.Groups {
		desired := proxy.DesiredService(group, ports[group.Name], r.Proxy)
		if desired == nil {
			continue
		}
		wanted[desired.Name] = true
		live := proxy.GroupService(snapshot.Services, group.Name, r.Proxy)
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
		if merged, changed := proxy.MergeService(live, desired); changed {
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
		if service.Namespace != r.Proxy.Namespace || service.Labels[proxy.ManagedByLabel] != proxy.ManagedByValue ||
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

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return cluster.Watch(ctrl.NewControllerManagedBy(mgr).Named("gateway-api"), "gateway-api").Complete(r)
}
