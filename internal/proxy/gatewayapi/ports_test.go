package gatewayapi

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

func groupService(group string, ports map[int32]int32) corev1.Service {
	svc := corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Namespace: testProxyOptions.Namespace, Name: ServiceName(group),
		Labels: map[string]string{ManagedByLabel: ManagedByValue},
	}}
	for port, target := range ports {
		svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{Port: port, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(target)})
	}
	return svc
}

func twoGroups() Model {
	return Resolve(Snapshot{GatewayClasses: []gatewayv1.GatewayClass{ourClass()},
		Gateways: []gatewayv1.Gateway{
			gateway("apps", "public", "", 0, httpListener("http", 80, "a.example"), httpsListener("https", 443, "a.example", "missing")),
			gateway("apps", "public-too", "", 1, httpListener("http", 80, "b.example")),
			gateway("apps", "internal", "internal", 2, httpListener("http", 80, "")),
		}}, testOptions)
}

func TestAllocatePortsIsPerGroupAndPort(t *testing.T) {
	ports, exhausted := AllocatePorts(twoGroups(), nil, testProxyOptions)
	if len(exhausted) != 0 {
		t.Fatalf("exhausted = %v", exhausted)
	}
	if len(ports) != 2 || len(ports["default"]) != 2 || len(ports["internal"]) != 1 {
		t.Fatalf("ports = %v, want 80 and 443 for default, 80 for internal", ports)
	}
	seen := map[int32]bool{}
	for _, byPort := range ports {
		for _, target := range byPort {
			if target < InternalPortMin || target >= InternalPortMin+InternalPortSize || seen[target] {
				t.Errorf("internal port %d out of range or reused: %v", target, ports)
			}
			seen[target] = true
		}
	}
}

func TestAllocatePortsKeepsPublishedPorts(t *testing.T) {
	m := twoGroups()
	services := []corev1.Service{
		groupService("default", map[int32]int32{80: 12345, 443: 12346}),
		groupService("internal", map[int32]int32{80: 15000}),
	}
	ports, _ := AllocatePorts(m, services, testProxyOptions)
	if ports["default"][80] != 12345 || ports["default"][443] != 12346 || ports["internal"][80] != 15000 {
		t.Errorf("published ports not kept: %v", ports)
	}
}

func TestAllocatePortsOlderGroupWinsADuplicate(t *testing.T) {
	services := []corev1.Service{
		groupService("default", map[int32]int32{80: 12345}),
		groupService("internal", map[int32]int32{80: 12345}),
	}
	ports, _ := AllocatePorts(twoGroups(), services, testProxyOptions)
	if ports["default"][80] != 12345 || ports["internal"][80] == 12345 {
		t.Errorf("duplicate internal port not resolved for the older group: %v", ports)
	}
}

func TestAllocatePortsHashPreferredAndProbing(t *testing.T) {
	m := twoGroups()
	ports, _ := AllocatePorts(m, nil, testProxyOptions)
	preferred := ports["internal"][80]

	again, _ := AllocatePorts(m, nil, testProxyOptions)
	if again["internal"][80] != preferred {
		t.Errorf("allocation is not deterministic: %d then %d", preferred, again["internal"][80])
	}

	taken := groupService("default", map[int32]int32{80: preferred})
	probed, _ := AllocatePorts(m, []corev1.Service{taken}, testProxyOptions)
	if probed["internal"][80] == preferred || probed["default"][80] != preferred {
		t.Errorf("a taken preferred port was not probed past: %v", probed)
	}
}

func TestAllocatePortsExhaustion(t *testing.T) {
	m := twoGroups()
	full := map[int32]bool{}
	for port := int32(InternalPortMin); port < InternalPortMin+InternalPortSize; port++ {
		full[port] = true
	}
	if _, ok := freePort("internal/80", full); ok {
		t.Fatal("freePort found a port in a full range")
	}
	big := map[int32]int32{}
	for i := int32(0); i < InternalPortSize; i++ {
		big[20000+i] = InternalPortMin + i
	}
	hog := groupService("default", big)
	m.Groups[0].Ports = nil
	for port := range big {
		m.Groups[0].Ports = append(m.Groups[0].Ports, port)
	}
	_, exhausted := AllocatePorts(m, []corev1.Service{hog}, testProxyOptions)
	if !exhausted["internal"] || exhausted["default"] {
		t.Errorf("exhausted = %v, want only internal", exhausted)
	}
}

func TestServedPorts(t *testing.T) {
	m := twoGroups()
	unmanaged := groupService("internal", map[int32]int32{80: 15000})
	delete(unmanaged.Labels, ManagedByLabel)
	elsewhere := groupService("internal", map[int32]int32{80: 15000})
	elsewhere.Namespace = "other"
	stale := groupService("gone", map[int32]int32{80: 16000})
	published := groupService("default", map[int32]int32{80: 12345, 8080: 12347})

	served := ServedPorts(m, []corev1.Service{unmanaged, elsewhere, stale, published}, testProxyOptions)
	if len(served) != 1 || served["default"][80] != 12345 || len(served["default"]) != 1 {
		t.Errorf("served = %v, want only default 80 -> 12345", served)
	}

	clash := ServedPorts(m, []corev1.Service{
		groupService("default", map[int32]int32{80: 12345}),
		groupService("internal", map[int32]int32{80: 12345}),
	}, testProxyOptions)
	if clash["default"][80] != 12345 || len(clash["internal"]) != 0 {
		t.Errorf("one internal port served for two groups: %v", clash)
	}
}
