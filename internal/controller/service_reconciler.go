// Package controller arbitrates address claims and writes Service state.
package controller

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/dvjn/node-lb/internal/domain"
	"github.com/dvjn/node-lb/internal/endpoints"
)

// ServiceReconciler computes all bindings because ownership is global.
type ServiceReconciler struct {
	client.Client
	Recorder record.EventRecorder

	// LoadBalancerClass must match every agent.
	LoadBalancerClass string

	// Event fingerprints prevent repeated warnings for unchanged state.
	lastNodeWarnings  map[string]string
	lastServiceEvents map[types.NamespacedName]string
}

type OwnershipConflict struct {
	Key     domain.PortKey
	Kept    types.NamespacedName
	Dropped types.NamespacedName
}

func (r *ServiceReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	if r.lastNodeWarnings == nil {
		r.lastNodeWarnings = map[string]string{}
	}
	if r.lastServiceEvents == nil {
		r.lastServiceEvents = map[types.NamespacedName]string{}
	}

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

	var candidates []*corev1.Service
	var released []*corev1.Service
	for i := range serviceList.Items {
		service := &serviceList.Items[i]
		switch {
		case domain.IsCandidate(service, r.LoadBalancerClass):
			candidates = append(candidates, service)
		case service.DeletionTimestamp == nil && service.Annotations[domain.BoundAnnotation] != "":
			// Release Services that leave this deployment's selection.
			released = append(released, service)
		}
	}

	var groups []domain.NodeGroups
	skippedByNode := map[string][]domain.SkippedAddress{}
	withdrawnByNode := map[string]string{}
	for i := range nodeList.Items {
		node := &nodeList.Items[i]
		parsed, skipped := domain.ParseNodeGroups(node.Name, node.Annotations)
		skippedByNode[node.Name] = skipped
		if eligible, reason := domain.NodeEligible(node); !eligible {
			if len(parsed.Groups) > 0 {
				withdrawnByNode[node.Name] = reason
			}
			continue
		}
		groups = append(groups, parsed)
	}

	owners, ownershipConflicts := ExistingOwners(candidates)
	lookup := endpoints.NewLookup(candidates, sliceList.Items)
	desired := domain.ComputeDesired(candidates, groups, lookup, owners)

	r.emitNodeWarnings(&nodeList, skippedByNode, withdrawnByNode, desired.DuplicateAddresses)

	lossesByService := map[types.NamespacedName][]domain.ConflictLoss{}
	for _, loss := range desired.Losses {
		lossesByService[loss.Claim.Service] = append(lossesByService[loss.Claim.Service], loss)
	}
	ownershipByService := map[types.NamespacedName][]OwnershipConflict{}
	for _, conflict := range ownershipConflicts {
		ownershipByService[conflict.Dropped] = append(ownershipByService[conflict.Dropped], conflict)
	}

	liveServices := map[types.NamespacedName]bool{}
	for _, service := range candidates {
		name := types.NamespacedName{Namespace: service.Namespace, Name: service.Name}
		liveServices[name] = true
		wantIngress := ingressFor(desired.Ingress[name])

		r.emitServiceEvents(service, name, lossesByService[name], ownershipByService[name], desired.Pending[name])

		// Never clear ingress written by another implementation.
		if len(wantIngress) == 0 && len(service.Status.LoadBalancer.Ingress) > 0 &&
			!statusIsOurs(service) {
			continue
		}

		// Record ownership before advertising it.
		wantBound := boundAnnotationValue(service, desired.Ingress[name])
		if service.Annotations[domain.BoundAnnotation] != wantBound {
			if wantBound == "" {
				delete(service.Annotations, domain.BoundAnnotation)
			} else {
				if service.Annotations == nil {
					service.Annotations = map[string]string{}
				}
				service.Annotations[domain.BoundAnnotation] = wantBound
			}
			if err := r.Update(ctx, service); err != nil {
				return ctrl.Result{}, fmt.Errorf("updating bound annotation of %s: %w", name, err)
			}
		}

		// Avoid triggering our own watch with an unchanged write.
		if ingressEqual(service.Status.LoadBalancer.Ingress, wantIngress) {
			continue
		}
		service.Status.LoadBalancer.Ingress = wantIngress
		if err := r.Status().Update(ctx, service); err != nil {
			return ctrl.Result{}, fmt.Errorf("updating status of %s: %w", name, err)
		}
		logger.Info("updated service status", "service", name.String(), "ingress", wantIngress)
	}

	for _, service := range released {
		if err := r.release(ctx, service); err != nil {
			return ctrl.Result{}, err
		}
	}

	for name := range r.lastServiceEvents {
		if !liveServices[name] {
			delete(r.lastServiceEvents, name)
		}
	}

	return ctrl.Result{}, nil
}

func (r *ServiceReconciler) emitNodeWarnings(nodeList *corev1.NodeList, skippedByNode map[string][]domain.SkippedAddress, withdrawnByNode map[string]string, duplicates []domain.DuplicateAddress) {
	liveNodes := map[string]bool{}
	for i := range nodeList.Items {
		node := &nodeList.Items[i]
		liveNodes[node.Name] = true

		var messages []string
		for _, skip := range skippedByNode[node.Name] {
			messages = append(messages, fmt.Sprintf("address %q in group %q skipped: %s", skip.Raw, skip.Group, skip.Reason))
		}
		for _, duplicate := range duplicates {
			if slices.Contains(duplicate.Nodes, node.Name) && node.Name != duplicate.KeptNode {
				messages = append(messages, fmt.Sprintf("address %s is also annotated on node %s; that node retains ownership", duplicate.Addr, duplicate.KeptNode))
			}
		}

		withdrawn := withdrawnByNode[node.Name]
		if withdrawn != "" {
			messages = append(messages, "addresses withdrawn: "+withdrawn)
		}

		fingerprint := strings.Join(messages, "\n")
		if r.lastNodeWarnings[node.Name] == fingerprint {
			continue
		}
		r.lastNodeWarnings[node.Name] = fingerprint

		if withdrawn != "" {
			r.Recorder.Eventf(node, corev1.EventTypeNormal, "AddressesWithdrawn",
				"group addresses are not advertised: %s", withdrawn)
		}

		for _, skip := range skippedByNode[node.Name] {
			r.Recorder.Eventf(node, corev1.EventTypeWarning, "InvalidGroupAddress",
				"address %q in group %q skipped: %s", skip.Raw, skip.Group, skip.Reason)
		}
		for _, duplicate := range duplicates {
			if slices.Contains(duplicate.Nodes, node.Name) && node.Name != duplicate.KeptNode {
				r.Recorder.Eventf(node, corev1.EventTypeWarning, "DuplicateGroupAddress",
					"address %s is also annotated on node %s; that node retains ownership", duplicate.Addr, duplicate.KeptNode)
			}
		}
	}

	for node := range r.lastNodeWarnings {
		if !liveNodes[node] {
			delete(r.lastNodeWarnings, node)
		}
	}
}

func (r *ServiceReconciler) emitServiceEvents(service *corev1.Service, name types.NamespacedName, losses []domain.ConflictLoss, ownershipConflicts []OwnershipConflict, pendingReason string) {
	var messages []string
	for _, loss := range losses {
		messages = append(messages, fmt.Sprintf("%s is held by Service %s", portKeyString(loss.Claim.Key), loss.Owner))
	}
	for _, conflict := range ownershipConflicts {
		messages = append(messages, fmt.Sprintf("bound annotation claims %s, which is recorded for Service %s", portKeyString(conflict.Key), conflict.Kept))
	}
	if pendingReason != "" && len(losses) == 0 {
		messages = append(messages, "pending: "+pendingReason)
	}

	fingerprint := strings.Join(messages, "\n")
	if r.lastServiceEvents[name] == fingerprint {
		return
	}
	r.lastServiceEvents[name] = fingerprint

	for _, loss := range losses {
		r.Recorder.Eventf(service, corev1.EventTypeWarning, "AddressConflict",
			"%s is held by Service %s", portKeyString(loss.Claim.Key), loss.Owner)
	}
	for _, conflict := range ownershipConflicts {
		r.Recorder.Eventf(service, corev1.EventTypeWarning, "BoundAnnotationConflict",
			"bound annotation claims %s, which is recorded for Service %s", portKeyString(conflict.Key), conflict.Kept)
	}
	if pendingReason != "" && len(losses) == 0 {
		r.Recorder.Eventf(service, corev1.EventTypeNormal, "Pending", "%s", pendingReason)
	}
}

// statusIsOurs requires the controller-owned annotation, not ingress alone.
func statusIsOurs(service *corev1.Service) bool {
	_, bound := service.Annotations[domain.BoundAnnotation]
	return bound
}

// BoundAddresses returns recorded addresses and whether ownership exists.
func BoundAddresses(service *corev1.Service) (map[netip.Addr]bool, bool) {
	value, present := service.Annotations[domain.BoundAnnotation]
	if !present {
		return nil, false
	}
	addresses := map[netip.Addr]bool{}
	for _, key := range parseBoundKeys(value) {
		addresses[key.Addr] = true
	}
	return addresses, true
}

// release clears status before its ownership record.
func (r *ServiceReconciler) release(ctx context.Context, service *corev1.Service) error {
	name := types.NamespacedName{Namespace: service.Namespace, Name: service.Name}
	if len(service.Status.LoadBalancer.Ingress) > 0 {
		service.Status.LoadBalancer.Ingress = nil
		if err := r.Status().Update(ctx, service); err != nil {
			return fmt.Errorf("clearing status of %s: %w", name, err)
		}
	}
	delete(service.Annotations, domain.BoundAnnotation)
	if err := r.Update(ctx, service); err != nil {
		return fmt.Errorf("clearing bound annotation of %s: %w", name, err)
	}
	return nil
}

// ExistingOwners restores deterministic ownership from bound annotations.
func ExistingOwners(services []*corev1.Service) (map[domain.PortKey]types.NamespacedName, []OwnershipConflict) {
	sorted := append([]*corev1.Service(nil), services...)
	sort.Slice(sorted, func(i, j int) bool {
		if !sorted[i].CreationTimestamp.Equal(&sorted[j].CreationTimestamp) {
			return sorted[i].CreationTimestamp.Before(&sorted[j].CreationTimestamp)
		}
		return sorted[i].UID < sorted[j].UID
	})

	owners := map[domain.PortKey]types.NamespacedName{}
	var conflicts []OwnershipConflict
	for _, service := range sorted {
		name := types.NamespacedName{Namespace: service.Namespace, Name: service.Name}
		for _, key := range parseBoundKeys(service.Annotations[domain.BoundAnnotation]) {
			if owner, held := owners[key]; held {
				conflicts = append(conflicts, OwnershipConflict{Key: key, Kept: owner, Dropped: name})
				continue
			}
			owners[key] = name
		}
	}
	return owners, conflicts
}

func boundAnnotationValue(service *corev1.Service, addresses []netip.Addr) string {
	var keys []string
	for _, address := range addresses {
		for _, port := range service.Spec.Ports {
			proto := port.Protocol
			if proto == "" {
				proto = corev1.ProtocolTCP
			}
			keys = append(keys, fmt.Sprintf("%s/%s/%d", address, proto, port.Port))
		}
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// parseBoundKeys drops malformed annotation entries.
func parseBoundKeys(value string) []domain.PortKey {
	var keys []domain.PortKey
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.Split(entry, "/")
		if len(parts) != 3 {
			continue
		}
		addr, err := netip.ParseAddr(parts[0])
		if err != nil {
			continue
		}
		port, err := strconv.ParseInt(parts[2], 10, 32)
		if err != nil {
			continue
		}
		keys = append(keys, domain.PortKey{Addr: addr.Unmap(), Proto: corev1.Protocol(parts[1]), Port: int32(port)})
	}
	return keys
}

func (r *ServiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("service").
		For(&corev1.Service{}, builder.WithPredicates(LoadBalancerServicePredicate())).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.mapNodeToServices),
			builder.WithPredicates(NodeChangePredicate())).
		Watches(&discoveryv1.EndpointSlice{}, handler.EnqueueRequestsFromMapFunc(r.mapSliceToService)).
		Complete(r)
}

// LoadBalancerServicePredicate includes Services leaving LoadBalancer type.
func LoadBalancerServicePredicate() predicate.Funcs {
	isLoadBalancer := func(object client.Object) bool {
		service, isService := object.(*corev1.Service)
		return isService && service.Spec.Type == corev1.ServiceTypeLoadBalancer
	}
	predicates := predicate.NewPredicateFuncs(isLoadBalancer)
	predicates.UpdateFunc = func(e event.UpdateEvent) bool {
		return isLoadBalancer(e.ObjectOld) || isLoadBalancer(e.ObjectNew)
	}
	return predicates
}

// NodeChangePredicate ignores unrelated kubelet heartbeats.
func NodeChangePredicate() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, oldIsNode := e.ObjectOld.(*corev1.Node)
			newNode, newIsNode := e.ObjectNew.(*corev1.Node)
			if !oldIsNode || !newIsNode {
				return true
			}
			return !maps.Equal(oldNode.Annotations, newNode.Annotations) ||
				!slices.Equal(oldNode.Status.Addresses, newNode.Status.Addresses) ||
				eligibilityInputsChanged(oldNode, newNode)
		},
	}
}

// eligibilityInputsChanged compares only what domain.NodeEligible reads.
func eligibilityInputsChanged(oldNode, newNode *corev1.Node) bool {
	return oldNode.Spec.Unschedulable != newNode.Spec.Unschedulable ||
		(oldNode.DeletionTimestamp == nil) != (newNode.DeletionTimestamp == nil) ||
		readyStatus(oldNode) != readyStatus(newNode)
}

func readyStatus(node *corev1.Node) corev1.ConditionStatus {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status
		}
	}
	return ""
}

func (r *ServiceReconciler) mapNodeToServices(ctx context.Context, _ client.Object) []reconcile.Request {
	var serviceList corev1.ServiceList
	if err := r.List(ctx, &serviceList); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for i := range serviceList.Items {
		service := &serviceList.Items[i]
		if service.Spec.Type != corev1.ServiceTypeLoadBalancer {
			continue
		}
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Namespace: service.Namespace, Name: service.Name},
		})
	}
	return requests
}

// mapSliceToService prefers an unnecessary reconcile over a missed update.
func (r *ServiceReconciler) mapSliceToService(ctx context.Context, object client.Object) []reconcile.Request {
	serviceName := object.GetLabels()[endpoints.ServiceNameLabel]
	if serviceName == "" {
		return nil
	}
	name := types.NamespacedName{Namespace: object.GetNamespace(), Name: serviceName}
	var service corev1.Service
	if err := r.Get(ctx, name, &service); err == nil && service.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return nil
	}
	return []reconcile.Request{{NamespacedName: name}}
}

// ingressFor sets ipMode Proxy so kube-proxy leaves these addresses to the
// agents instead of programming them on every node.
func ingressFor(addresses []netip.Addr) []corev1.LoadBalancerIngress {
	var ingress []corev1.LoadBalancerIngress
	for _, address := range addresses {
		ingress = append(ingress, corev1.LoadBalancerIngress{
			IP:     address.String(),
			IPMode: ptr.To(corev1.LoadBalancerIPModeProxy),
		})
	}
	return ingress
}

func ingressEqual(current, want []corev1.LoadBalancerIngress) bool {
	if len(current) != len(want) {
		return false
	}
	for i := range current {
		if current[i].IP != want[i].IP || !ptr.Equal(current[i].IPMode, want[i].IPMode) {
			return false
		}
	}
	return true
}

func portKeyString(key domain.PortKey) string {
	return fmt.Sprintf("%s/%s/%d", key.Addr, strings.ToLower(string(key.Proto)), key.Port)
}
