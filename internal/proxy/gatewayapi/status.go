package gatewayapi

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

var httpRouteKind = gatewayv1.RouteGroupKind{Group: ptr.To(gatewayv1.Group(gatewayv1.GroupName)), Kind: "HTTPRoute"}

// ClassConditions is the status a managed GatewayClass should carry.
func ClassConditions(c *Class) []metav1.Condition {
	return []metav1.Condition{condition(string(gatewayv1.GatewayClassConditionStatusAccepted),
		c.Accepted, c.Reason, c.Message, c.Class.Generation)}
}

// GatewayStatus is the status a Gateway should carry. service is its group's
// Service, or nil; exhausted reports that the group ran out of internal ports.
func GatewayStatus(g *Gateway, service *corev1.Service, exhausted bool) gatewayv1.GatewayStatus {
	generation := g.Gateway.Generation
	var status gatewayv1.GatewayStatus

	reason := g.Reason
	if g.Accepted {
		for _, listener := range g.Listeners {
			if !listener.Served() {
				reason = string(gatewayv1.GatewayReasonListenersNotValid)
			}
		}
	}
	accepted := condition(string(gatewayv1.GatewayConditionAccepted), g.Accepted, reason, g.Message, generation)

	var programmed metav1.Condition
	switch {
	case !g.Accepted:
		programmed = condition(string(gatewayv1.GatewayConditionProgrammed), false,
			string(gatewayv1.GatewayReasonInvalid), "the Gateway is not accepted", generation)
	case exhausted:
		programmed = condition(string(gatewayv1.GatewayConditionProgrammed), false,
			string(gatewayv1.GatewayReasonNoResources), "no free internal port is left for this Gateway's group", generation)
	case !g.Served():
		programmed = condition(string(gatewayv1.GatewayConditionProgrammed), false,
			string(gatewayv1.GatewayReasonInvalid), "no listener of this Gateway is served", generation)
	case service == nil || len(service.Status.LoadBalancer.Ingress) == 0:
		programmed = condition(string(gatewayv1.GatewayConditionProgrammed), false,
			string(gatewayv1.GatewayReasonAddressNotAssigned), "node-lb has not assigned an address to the group's Service", generation)
	default:
		programmed = condition(string(gatewayv1.GatewayConditionProgrammed), true,
			string(gatewayv1.GatewayReasonProgrammed), "", generation)
		for _, ingress := range service.Status.LoadBalancer.Ingress {
			switch {
			case ingress.IP != "":
				status.Addresses = append(status.Addresses, gatewayv1.GatewayStatusAddress{
					Type: ptr.To(gatewayv1.IPAddressType), Value: ingress.IP})
			case ingress.Hostname != "":
				status.Addresses = append(status.Addresses, gatewayv1.GatewayStatusAddress{
					Type: ptr.To(gatewayv1.HostnameAddressType), Value: ingress.Hostname})
			}
		}
	}
	status.Conditions = []metav1.Condition{accepted, programmed}

	for _, listener := range g.Listeners {
		status.Listeners = append(status.Listeners, listenerStatus(listener, g.Accepted && !exhausted, generation))
	}
	return status
}

func listenerStatus(l *Listener, programmable bool, generation int64) gatewayv1.ListenerStatus {
	status := gatewayv1.ListenerStatus{Name: l.Name, AttachedRoutes: int32(len(l.Routes))}
	if l.Supported && l.HTTPRouteAllowed {
		status.SupportedKinds = []gatewayv1.RouteGroupKind{httpRouteKind}
	}

	accepted := condition(string(gatewayv1.ListenerConditionAccepted), true, string(gatewayv1.ListenerReasonAccepted), "", generation)
	if !l.Supported {
		accepted = condition(string(gatewayv1.ListenerConditionAccepted), false,
			l.UnsupportedReason, l.UnsupportedBy, generation)
	}

	conflicted := condition(string(gatewayv1.ListenerConditionConflicted), false, string(gatewayv1.ListenerReasonNoConflicts), "", generation)
	if l.Conflict != "" {
		conflicted = condition(string(gatewayv1.ListenerConditionConflicted), true, l.Conflict, l.ConflictMessage, generation)
	}

	resolved := condition(string(gatewayv1.ListenerConditionResolvedRefs), true, string(gatewayv1.ListenerReasonResolvedRefs), "", generation)
	switch {
	case l.CertReason != "":
		resolved = condition(string(gatewayv1.ListenerConditionResolvedRefs), false, l.CertReason, l.CertMessage, generation)
	case l.InvalidKinds:
		resolved = condition(string(gatewayv1.ListenerConditionResolvedRefs), false,
			string(gatewayv1.ListenerReasonInvalidRouteKinds), "only HTTPRoute is supported", generation)
	}

	programmed := condition(string(gatewayv1.ListenerConditionProgrammed), true, string(gatewayv1.ListenerReasonProgrammed), "", generation)
	if !programmable || !l.Served() {
		programmed = condition(string(gatewayv1.ListenerConditionProgrammed), false, string(gatewayv1.ListenerReasonInvalid), "", generation)
	}

	status.Conditions = []metav1.Condition{accepted, programmed, resolved, conflicted}
	return status
}

// RouteParents is our part of an HTTPRoute's status.parents.
func RouteParents(r *Route, controller gatewayv1.GatewayController) []gatewayv1.RouteParentStatus {
	generation := r.Route.Generation
	resolved := condition(string(gatewayv1.RouteConditionResolvedRefs), true, string(gatewayv1.RouteReasonResolvedRefs), "", generation)
	if r.RefsReason != "" {
		resolved = condition(string(gatewayv1.RouteConditionResolvedRefs), false, r.RefsReason, r.RefsMessage, generation)
	}
	var parents []gatewayv1.RouteParentStatus
	for _, parent := range r.Parents {
		parents = append(parents, gatewayv1.RouteParentStatus{
			ParentRef:      parent.Ref,
			ControllerName: controller,
			Conditions: []metav1.Condition{
				condition(string(gatewayv1.RouteConditionAccepted), parent.Accepted, parent.Reason, parent.Message, generation),
				resolved,
			},
		})
	}
	return parents
}

// ApplyClassStatus sets the desired conditions on class and reports a change.
func ApplyClassStatus(class *gatewayv1.GatewayClass, want []metav1.Condition, now metav1.Time) bool {
	before := class.Status.DeepCopy()
	class.Status.Conditions = mergeConditions(class.Status.Conditions, want, now)
	return !equality.Semantic.DeepEqual(before, &class.Status)
}

// ApplyGatewayStatus sets the desired status on gateway and reports a change.
func ApplyGatewayStatus(gateway *gatewayv1.Gateway, want gatewayv1.GatewayStatus, now metav1.Time) bool {
	before := gateway.Status.DeepCopy()
	existing := map[gatewayv1.SectionName][]metav1.Condition{}
	for _, listener := range gateway.Status.Listeners {
		existing[listener.Name] = listener.Conditions
	}
	for i := range want.Listeners {
		want.Listeners[i].Conditions = mergeConditions(existing[want.Listeners[i].Name], want.Listeners[i].Conditions, now)
	}
	want.Conditions = mergeConditions(gateway.Status.Conditions, want.Conditions, now)
	want.AttachedListenerSets = gateway.Status.AttachedListenerSets
	gateway.Status = want
	return !equality.Semantic.DeepEqual(before, &gateway.Status)
}

// ApplyRouteStatus replaces the parents written by controller and keeps
// every other controller's entries.
func ApplyRouteStatus(route *gatewayv1.HTTPRoute, want []gatewayv1.RouteParentStatus, controller gatewayv1.GatewayController, now metav1.Time) bool {
	before := route.Status.DeepCopy()
	var parents []gatewayv1.RouteParentStatus
	var ours []gatewayv1.RouteParentStatus
	for _, parent := range route.Status.Parents {
		if parent.ControllerName == controller {
			ours = append(ours, parent)
		} else {
			parents = append(parents, parent)
		}
	}
	for _, parent := range want {
		var previous []metav1.Condition
		for _, old := range ours {
			if equality.Semantic.DeepEqual(old.ParentRef, parent.ParentRef) {
				previous = old.Conditions
			}
		}
		parent.Conditions = mergeConditions(previous, parent.Conditions, now)
		parents = append(parents, parent)
	}
	route.Status.Parents = parents
	if route.Status.Parents == nil && before.Parents != nil {
		route.Status.Parents = []gatewayv1.RouteParentStatus{}
	}
	return !equality.Semantic.DeepEqual(before, &route.Status)
}

// mergeConditions returns want in order, keeping a previous transition time
// when the status did not change.
func mergeConditions(previous, want []metav1.Condition, now metav1.Time) []metav1.Condition {
	merged := make([]metav1.Condition, 0, len(want))
	for _, condition := range want {
		condition.LastTransitionTime = now
		for _, old := range previous {
			if old.Type == condition.Type && old.Status == condition.Status {
				condition.LastTransitionTime = old.LastTransitionTime
			}
		}
		merged = append(merged, condition)
	}
	return merged
}
