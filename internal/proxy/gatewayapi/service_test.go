package gatewayapi

import (
	"regexp"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/dvjn/node-lb/internal/domain"
)

func TestServiceName(t *testing.T) {
	dns1035 := regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)
	names := map[string]bool{}
	for _, group := range []string{"default", "internal", "Internal", "a.b", "a-b", "a_b", strings.Repeat("x", 63)} {
		name := ServiceName(group)
		if len(name) > 63 || !dns1035.MatchString(name) {
			t.Errorf("ServiceName(%q) = %q is not a DNS-1035 label", group, name)
		}
		if names[name] {
			t.Errorf("ServiceName(%q) = %q collides", group, name)
		}
		names[name] = true
	}
}

func TestDesiredService(t *testing.T) {
	m := twoGroups()
	o := testProxyOptions
	o.LoadBalancerClass = "node-lb.dvjn.dev/lb"
	svc := DesiredService(m.Groups[0], map[int32]int32{443: 10443, 80: 10080}, o)

	if svc.Namespace != o.Namespace || svc.Name != ServiceName("default") {
		t.Errorf("service %s/%s", svc.Namespace, svc.Name)
	}
	if svc.Labels[domain.GroupLabel] != "default" || svc.Labels[ManagedByLabel] != ManagedByValue || len(svc.Labels) != 2 {
		t.Errorf("labels = %v", svc.Labels)
	}
	if got := svc.Annotations[GatewaysAnnotation]; got != "apps/public,apps/public-too" {
		t.Errorf("members annotation = %q", got)
	}
	if svc.Spec.Type != corev1.ServiceTypeLoadBalancer || svc.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyLocal {
		t.Errorf("type %s policy %s", svc.Spec.Type, svc.Spec.ExternalTrafficPolicy)
	}
	if svc.Spec.Selector[PodLabel] != PodLabelValue || len(svc.Spec.Selector) != 1 {
		t.Errorf("selector = %v", svc.Spec.Selector)
	}
	if !ptr.Equal(svc.Spec.LoadBalancerClass, ptr.To(o.LoadBalancerClass)) || !ptr.Equal(svc.Spec.AllocateLoadBalancerNodePorts, ptr.To(false)) {
		t.Errorf("class %v nodeports %v", svc.Spec.LoadBalancerClass, svc.Spec.AllocateLoadBalancerNodePorts)
	}
	want := []corev1.ServicePort{
		{Name: "tcp-80", Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: intstr.FromInt32(10080)},
		{Name: "tcp-443", Protocol: corev1.ProtocolTCP, Port: 443, TargetPort: intstr.FromInt32(10443)},
	}
	if len(svc.Spec.Ports) != 2 || svc.Spec.Ports[0] != want[0] || svc.Spec.Ports[1] != want[1] {
		t.Errorf("ports = %+v, want %+v", svc.Spec.Ports, want)
	}

	if DesiredService(m.Groups[0], nil, o) != nil {
		t.Error("a group without allocated ports must have no Service")
	}
}

// Invariant: the leader writes only the fields it owns and keeps node-lb's
// bound record and any other foreign annotation.
func TestMergeServiceKeepsForeignFields(t *testing.T) {
	m := twoGroups()
	desired := DesiredService(m.Groups[0], map[int32]int32{80: 10080}, testProxyOptions)

	live := desired.DeepCopy()
	live.ResourceVersion = "7"
	live.Annotations[domain.BoundAnnotation] = "192.0.2.1/TCP/80"
	live.Annotations["example.com/note"] = "kept"
	live.Spec.ClusterIP = "10.96.0.20"
	live.Spec.Ports[0].NodePort = 0
	live.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.1"}}

	if _, changed := MergeService(live, desired); changed {
		t.Error("an unchanged Service reported a change")
	}

	live.Labels["stray"] = "x"
	live.Spec.Ports[0].TargetPort = intstr.FromInt32(10081)
	live.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyCluster
	live.Annotations[GatewaysAnnotation] = "apps/old"
	merged, changed := MergeService(live, desired)
	if !changed {
		t.Fatal("a drifted Service reported no change")
	}
	if merged.Annotations[domain.BoundAnnotation] != "192.0.2.1/TCP/80" || merged.Annotations["example.com/note"] != "kept" {
		t.Errorf("foreign annotations lost: %v", merged.Annotations)
	}
	if merged.Annotations[GatewaysAnnotation] != desired.Annotations[GatewaysAnnotation] || merged.Labels["stray"] != "" {
		t.Errorf("owned fields not restored: %v %v", merged.Annotations, merged.Labels)
	}
	if merged.Spec.Ports[0].TargetPort.IntVal != 10080 || merged.Spec.ExternalTrafficPolicy != corev1.ServiceExternalTrafficPolicyLocal {
		t.Errorf("spec not restored: %+v", merged.Spec)
	}
	if merged.Spec.ClusterIP != "10.96.0.20" || merged.ResourceVersion != "7" || len(merged.Status.LoadBalancer.Ingress) != 1 {
		t.Errorf("unowned fields changed: %+v", merged)
	}
	if live.Labels["stray"] != "x" {
		t.Error("MergeService mutated the live object")
	}
}
