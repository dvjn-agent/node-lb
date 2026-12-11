package gatewayapi

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/dvjn/node-lb/internal/domain"
	"github.com/dvjn/node-lb/internal/proxy"
)

var update = flag.Bool("update", false, "rewrite golden files")

var groupIPs = map[string]string{"default": "192.0.2.1", "internal": "198.51.100.1"}

func checkGolden(t *testing.T, name string, value any) {
	t.Helper()
	got, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("output differs from %s (run with -update to accept):\n%s", path, got)
	}
}

// TestStatusGolden pins every status the leader writes for the rich
// fixture: what 0.2.0 wrote is what any later release must write.
func TestStatusGolden(t *testing.T) {
	s := richSnapshot(t)
	m := Resolve(s, testOptions)
	plan := m.Plan()
	ports, exhausted := proxy.AllocatePorts(plan, nil, testProxyOptions)
	var services []corev1.Service
	for _, group := range plan.Groups {
		if svc := proxy.DesiredService(group, ports[group.Name], testProxyOptions); svc != nil {
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: groupIPs[group.Name]}}
			services = append(services, *svc)
		}
	}

	golden := struct {
		Classes  map[string]gatewayv1.GatewayClassStatus
		Gateways map[string]gatewayv1.GatewayStatus
		Routes   map[string]gatewayv1.HTTPRouteStatus
	}{map[string]gatewayv1.GatewayClassStatus{}, map[string]gatewayv1.GatewayStatus{}, map[string]gatewayv1.HTTPRouteStatus{}}
	for name, class := range m.Classes {
		updated := class.Class.DeepCopy()
		ApplyClassStatus(updated, ClassConditions(class), now)
		golden.Classes[name] = updated.Status
	}
	for _, g := range m.Gateways {
		updated := g.Gateway.DeepCopy()
		ApplyGatewayStatus(updated, GatewayStatus(g, proxy.GroupService(services, g.Group, testProxyOptions), exhausted[g.Group]), now)
		golden.Gateways[g.Key.String()] = updated.Status
	}
	for _, r := range m.Routes {
		updated := r.Route.DeepCopy()
		ApplyRouteStatus(updated, RouteParents(r, DefaultControllerName), DefaultControllerName, now)
		golden.Routes[r.Key.String()] = updated.Status
	}
	checkGolden(t, "status.json", golden)
}

// TestServicesGolden pins port allocation and the group Services, both
// from nothing and over Services an earlier leader published.
func TestServicesGolden(t *testing.T) {
	o := testProxyOptions
	o.LoadBalancerClass = "node-lb.dvjn.dev/lb"
	plan := Resolve(richSnapshot(t), testOptions).Plan()

	fresh, freshExhausted := proxy.AllocatePorts(plan, nil, o)
	var desired []*corev1.Service
	for _, group := range plan.Groups {
		desired = append(desired, proxy.DesiredService(group, fresh[group.Name], o))
	}

	live := groupService("default", map[int32]int32{80: 12345, 9999: 12399})
	live.ResourceVersion = "7"
	live.Labels[domain.GroupLabel] = "default"
	live.Labels["stray"] = "x"
	live.Annotations = map[string]string{domain.BoundAnnotation: "192.0.2.1/TCP/80", proxy.MembersAnnotation: "infra/old"}
	live.Spec.Type = corev1.ServiceTypeLoadBalancer
	live.Spec.ClusterIP = "10.96.0.20"
	live.Spec.Ports[0].Name = "tcp-80"
	live.Spec.Ports[0].NodePort = 30080
	live.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "192.0.2.1"}}
	taken := groupService("internal", map[int32]int32{443: 12345})
	taken.Spec.Ports = append(taken.Spec.Ports, corev1.ServicePort{Port: 80, TargetPort: intstr.FromString("http")})
	published := []corev1.Service{live, taken}

	kept, keptExhausted := proxy.AllocatePorts(plan, published, o)
	var merged []*corev1.Service
	var changed []bool
	for _, group := range plan.Groups {
		want := proxy.DesiredService(group, kept[group.Name], o)
		if current := proxy.GroupService(published, group.Name, o); current != nil {
			result, didChange := proxy.MergeService(current, want)
			merged, changed = append(merged, result), append(changed, didChange)
		}
	}

	checkGolden(t, "services.json", struct {
		Fresh          proxy.PortMap
		FreshExhausted map[string]bool
		Desired        []*corev1.Service
		Kept           proxy.PortMap
		KeptExhausted  map[string]bool
		Merged         []*corev1.Service
		Changed        []bool
	}{fresh, freshExhausted, desired, kept, keptExhausted, merged, changed})
}
