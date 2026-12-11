// Package forwarder programs controller-approved bindings on each node.
package forwarder

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/dvjn/node-lb/internal/controller/service"
	"github.com/dvjn/node-lb/internal/domain"
	"github.com/dvjn/node-lb/internal/endpoints"
	"github.com/dvjn/node-lb/internal/nft"
)

// Reconciler programs one node from controller-owned Service state.
type Reconciler struct {
	client.Client
	NodeName string
	NFT      nft.Interface

	// LoadBalancerClass must match the controller.
	LoadBalancerClass string

	// HostAddresses lists the node's interface addresses; nil skips the check.
	HostAddresses func() ([]netip.Addr, error)

	// Heartbeat learns of every sync; nil skips it.
	Heartbeat *Heartbeat

	lastMissing string
}

func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	var serviceList corev1.ServiceList
	if err := r.List(ctx, &serviceList); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing services: %w", err)
	}
	var nodeList corev1.NodeList
	if err := r.List(ctx, &nodeList); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing nodes: %w", err)
	}
	var sliceList discoveryv1.EndpointSliceList
	if err := r.List(ctx, &sliceList); err != nil {
		return ctrl.Result{}, fmt.Errorf("listing endpointslices: %w", err)
	}

	var services []*corev1.Service
	for i := range serviceList.Items {
		services = append(services, &serviceList.Items[i])
	}

	bindings := NodeBindings(services, nodeList.Items, sliceList.Items, r.NodeName, r.LoadBalancerClass)
	err := r.NFT.Sync(ctx, bindings)
	if r.Heartbeat != nil {
		r.Heartbeat.Synced(err)
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("syncing nftables: %w", err)
	}
	r.warnMissingLocalAddresses(ctx, bindings)
	return ctrl.Result{}, nil
}

// warnMissingLocalAddresses flags bindings that can never match because their
// local address is not on this node, typically a mistyped translation.
func (r *Reconciler) warnMissingLocalAddresses(ctx context.Context, bindings []domain.Binding) {
	if r.HostAddresses == nil {
		return
	}
	logger := log.FromContext(ctx)
	present, err := r.HostAddresses()
	if err != nil {
		logger.Error(err, "listing host addresses")
		return
	}
	missing := MissingLocalAddresses(bindings, present)
	fingerprint := strings.Join(missing, ",")
	if fingerprint == r.lastMissing {
		return
	}
	r.lastMissing = fingerprint
	if len(missing) > 0 {
		logger.Info("local addresses of bound Services are not on this node; their traffic cannot match",
			"addresses", missing)
	}
}

// MissingLocalAddresses returns the sorted local addresses of bindings that
// are not among present.
func MissingLocalAddresses(bindings []domain.Binding, present []netip.Addr) []string {
	var missing []string
	for _, binding := range bindings {
		local := binding.Local
		if !local.IsValid() {
			local = binding.Key.Addr
		}
		if slices.Contains(present, local) || slices.Contains(missing, local.String()) {
			continue
		}
		missing = append(missing, local.String())
	}
	slices.Sort(missing)
	return missing
}

// InterfaceAddresses lists the addresses on the host's interfaces.
func InterfaceAddresses() ([]netip.Addr, error) {
	interfaceAddrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	var addresses []netip.Addr
	for _, interfaceAddr := range interfaceAddrs {
		prefix, err := netip.ParsePrefix(interfaceAddr.String())
		if err != nil {
			continue
		}
		addresses = append(addresses, prefix.Addr().Unmap())
	}
	return addresses, nil
}

// NodeBindings returns bindings present in both owned state and advertised status.
func NodeBindings(services []*corev1.Service, nodes []corev1.Node, slices []discoveryv1.EndpointSlice, nodeName, class string) []domain.Binding {
	var candidates []*corev1.Service
	for _, service := range services {
		if domain.IsCandidate(service, class) {
			candidates = append(candidates, service)
		}
	}

	var groups []domain.NodeGroups
	for i := range nodes {
		if eligible, _ := domain.NodeEligible(&nodes[i]); !eligible {
			continue
		}
		parsed, _ := domain.ParseNodeGroups(nodes[i].Name, nodes[i].Annotations)
		groups = append(groups, parsed)
	}

	programmable := map[types.NamespacedName]map[netip.Addr]bool{}
	for _, service := range candidates {
		bound, isOurs := domain.BoundAddresses(service)
		if !isOurs {
			continue
		}
		name := types.NamespacedName{Namespace: service.Namespace, Name: service.Name}
		addresses := map[netip.Addr]bool{}
		for _, ingress := range service.Status.LoadBalancer.Ingress {
			addr, err := netip.ParseAddr(ingress.IP)
			if err != nil {
				continue
			}
			if bound[addr.Unmap()] {
				addresses[addr.Unmap()] = true
			}
		}
		programmable[name] = addresses
	}

	owners, _ := domain.ExistingOwners(candidates)
	lookup := endpoints.NewLookup(candidates, slices)
	desired := domain.ComputeDesired(candidates, groups, lookup, owners)

	var bindings []domain.Binding
	for _, binding := range desired.Bindings[nodeName] {
		if programmable[binding.Service][binding.Key.Addr] {
			bindings = append(bindings, binding)
		}
	}
	return bindings
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	enqueueSelf := func(context.Context, client.Object) []reconcile.Request {
		// Every event recomputes the node's complete state.
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: r.NodeName}}}
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("forwarder").
		For(&corev1.Service{}, builder.WithPredicates(service.LoadBalancerServicePredicate())).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(enqueueSelf),
			builder.WithPredicates(service.NodeChangePredicate())).
		Watches(&discoveryv1.EndpointSlice{}, handler.EnqueueRequestsFromMapFunc(enqueueSelf)).
		Complete(r)
}
