// Package domain computes load-balancer state without external side effects.
package domain

const (
	GroupAnnotationPrefix = "node-lb.dvjn.dev/group."

	GroupLabel = "node-lb.dvjn.dev/group"

	DefaultGroup = "default"

	// BoundAnnotation persists the keys won by a Service.
	BoundAnnotation = "node-lb.dvjn.dev/bound"
)
