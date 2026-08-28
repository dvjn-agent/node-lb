package domain

import corev1 "k8s.io/api/core/v1"

func ServiceGroup(service *corev1.Service) string {
	if group := service.Labels[GroupLabel]; group != "" {
		return group
	}
	return DefaultGroup
}

// IsCandidate reports whether this class setting manages the Service.
func IsCandidate(service *corev1.Service, class string) bool {
	if service.Spec.Type != corev1.ServiceTypeLoadBalancer {
		return false
	}
	if service.DeletionTimestamp != nil {
		return false
	}
	if class == "" {
		return service.Spec.LoadBalancerClass == nil
	}
	return service.Spec.LoadBalancerClass != nil && *service.Spec.LoadBalancerClass == class
}
