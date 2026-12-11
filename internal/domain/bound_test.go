package domain

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestExistingOwnersComeFromBoundAnnotationOnly(t *testing.T) {
	service := loadBalancerService("default", "web", "", "", time.Unix(1000, 0), 443)
	service.Spec.Ports = append(service.Spec.Ports, corev1.ServicePort{Port: 8080, Protocol: corev1.ProtocolTCP})
	service.Annotations = map[string]string{BoundAnnotation: "203.0.113.141/TCP/443"}
	service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.141"}}

	owners, conflicts := ExistingOwners([]*corev1.Service{service})

	if len(conflicts) != 0 {
		t.Fatalf("conflicts = %v, want none", conflicts)
	}
	if len(owners) != 1 {
		t.Fatalf("owners = %v, want exactly the annotated key", owners)
	}
	for key := range owners {
		if key.Port != 443 {
			t.Fatalf("owned port = %d, want 443", key.Port)
		}
	}
}

func TestBoundAnnotationConflictPrefersOlderService(t *testing.T) {
	older := loadBalancerService("default", "older", "", "", time.Unix(1000, 0), 443)
	older.Annotations = map[string]string{BoundAnnotation: "203.0.113.141/TCP/443"}
	younger := loadBalancerService("default", "younger", "", "", time.Unix(2000, 0), 443)
	younger.Annotations = map[string]string{BoundAnnotation: "203.0.113.141/TCP/443"}

	owners, conflicts := ExistingOwners([]*corev1.Service{younger, older})

	olderName := types.NamespacedName{Namespace: "default", Name: "older"}
	youngerName := types.NamespacedName{Namespace: "default", Name: "younger"}
	if len(owners) != 1 {
		t.Fatalf("owners = %v, want one", owners)
	}
	for _, owner := range owners {
		if owner != olderName {
			t.Fatalf("owner = %v, want %v", owner, olderName)
		}
	}
	if len(conflicts) != 1 || conflicts[0].Dropped != youngerName || conflicts[0].Kept != olderName {
		t.Fatalf("conflicts = %v, want younger dropped in favor of older", conflicts)
	}
}
