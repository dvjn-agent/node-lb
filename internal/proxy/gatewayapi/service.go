package gatewayapi

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/dvjn/node-lb/internal/domain"
	"github.com/dvjn/node-lb/internal/proxy"
)

// ServiceName derives a valid DNS-1035 label of at most 63 characters from a
// group name.
func ServiceName(group string) string {
	sum := sha256.Sum256([]byte(group))
	sanitized := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return '-'
	}, group)
	if len(sanitized) > 48 {
		sanitized = sanitized[:48]
	}
	return "proxy-" + sanitized + "-" + hex.EncodeToString(sum[:4])
}

// DesiredService is the Service that exposes a group's internal ports
// through node-lb. It is nil when nothing is allocated.
func DesiredService(group *Group, ports map[int32]int32, o proxy.Options) *corev1.Service {
	if len(ports) == 0 {
		return nil
	}
	var members []string
	for _, gateway := range group.Gateways {
		if gateway.Served() {
			members = append(members, gateway.Key.String())
		}
	}
	slices.Sort(members)

	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: o.Namespace,
			Name:      ServiceName(group.Name),
			Labels: map[string]string{
				ManagedByLabel:    ManagedByValue,
				domain.GroupLabel: group.Name,
			},
			Annotations: map[string]string{GatewaysAnnotation: strings.Join(members, ",")},
		},
		Spec: corev1.ServiceSpec{
			Type:                          corev1.ServiceTypeLoadBalancer,
			ExternalTrafficPolicy:         corev1.ServiceExternalTrafficPolicyLocal,
			Selector:                      map[string]string{PodLabel: PodLabelValue},
			AllocateLoadBalancerNodePorts: ptr.To(false),
		},
	}
	if o.LoadBalancerClass != "" {
		service.Spec.LoadBalancerClass = ptr.To(o.LoadBalancerClass)
	}
	for _, port := range slices.Sorted(maps.Keys(ports)) {
		service.Spec.Ports = append(service.Spec.Ports, corev1.ServicePort{
			Name:       fmt.Sprintf("tcp-%d", port),
			Protocol:   corev1.ProtocolTCP,
			Port:       port,
			TargetPort: intstr.FromInt32(ports[port]),
		})
	}
	return service
}

// MergeService applies the fields the gateway owns onto a copy of the live
// Service. Foreign annotations, such as node-lb's bound record, survive.
// loadBalancerClass is immutable and left alone.
func MergeService(live, desired *corev1.Service) (*corev1.Service, bool) {
	merged := live.DeepCopy()
	merged.Labels = maps.Clone(desired.Labels)
	if merged.Annotations == nil {
		merged.Annotations = map[string]string{}
	}
	merged.Annotations[GatewaysAnnotation] = desired.Annotations[GatewaysAnnotation]
	merged.Spec.Type = desired.Spec.Type
	merged.Spec.ExternalTrafficPolicy = desired.Spec.ExternalTrafficPolicy
	merged.Spec.Selector = maps.Clone(desired.Spec.Selector)
	merged.Spec.AllocateLoadBalancerNodePorts = desired.Spec.AllocateLoadBalancerNodePorts

	livePorts := map[int32]corev1.ServicePort{}
	for _, port := range live.Spec.Ports {
		livePorts[port.Port] = port
	}
	merged.Spec.Ports = nil
	for _, port := range desired.Spec.Ports {
		if current, ok := livePorts[port.Port]; ok {
			port.NodePort = current.NodePort
		}
		merged.Spec.Ports = append(merged.Spec.Ports, port)
	}
	return merged, !equality.Semantic.DeepEqual(live, merged)
}
