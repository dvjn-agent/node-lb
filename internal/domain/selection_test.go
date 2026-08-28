package domain

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestUnlabelledServiceSelectsDefaultGroup(t *testing.T) {
	service := &corev1.Service{}
	if got := ServiceGroup(service); got != DefaultGroup {
		t.Fatalf("got %q", got)
	}
	service.Labels = map[string]string{GroupLabel: "internal"}
	if got := ServiceGroup(service); got != "internal" {
		t.Fatalf("got %q", got)
	}
}

func TestIsCandidate(t *testing.T) {
	const ourClass = "node-lb.dvjn.dev/loadbalancer"
	foreignClass := "other.example/lb"
	ours := ourClass
	now := metav1.Now()

	loadBalancer := func(class *string) corev1.Service {
		return corev1.Service{Spec: corev1.ServiceSpec{
			Type:              corev1.ServiceTypeLoadBalancer,
			LoadBalancerClass: class,
		}}
	}

	cases := []struct {
		name    string
		class   string
		service corev1.Service
		want    bool
	}{
		{"load balancer", "", loadBalancer(nil), true},
		{"cluster ip", "", corev1.Service{Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP}}, false},
		{"deleting", "", corev1.Service{
			ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
			Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
		}, false},

		{"default mode, classless", "", loadBalancer(nil), true},
		{"default mode, foreign class", "", loadBalancer(&foreignClass), false},
		{"default mode, our class named explicitly", "", loadBalancer(&ours), false},

		{"class mode, matching class", ourClass, loadBalancer(&ours), true},
		{"class mode, foreign class", ourClass, loadBalancer(&foreignClass), false},
		{"class mode, classless", ourClass, loadBalancer(nil), false},
		{"class mode, cluster ip with matching class", ourClass, corev1.Service{Spec: corev1.ServiceSpec{
			Type:              corev1.ServiceTypeClusterIP,
			LoadBalancerClass: &ours,
		}}, false},
		{"class mode, deleting with matching class", ourClass, corev1.Service{
			ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
			Spec: corev1.ServiceSpec{
				Type:              corev1.ServiceTypeLoadBalancer,
				LoadBalancerClass: &ours,
			},
		}, false},
	}
	for _, testCase := range cases {
		if got := IsCandidate(&testCase.service, testCase.class); got != testCase.want {
			t.Errorf("%s: got %v, want %v", testCase.name, got, testCase.want)
		}
	}
}
