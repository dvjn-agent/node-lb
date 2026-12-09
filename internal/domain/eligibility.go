package domain

import corev1 "k8s.io/api/core/v1"

// NodeEligible reports whether a node's addresses may be advertised, and why
// not. Withdrawing the addresses of a failed or cordoned node lets DNS and
// clients move to the remaining nodes. The exclude-from-external-load-balancers
// label is not honored: kubeadm sets it on every control-plane node, and the
// group annotation already opts a node in.
func NodeEligible(node *corev1.Node) (bool, string) {
	switch {
	case node.DeletionTimestamp != nil:
		return false, "node is being deleted"
	case node.Spec.Unschedulable:
		return false, "node is cordoned"
	}
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			if condition.Status == corev1.ConditionTrue {
				return true, ""
			}
			return false, "node is not Ready"
		}
	}
	return false, "node has no Ready condition"
}
