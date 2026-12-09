package domain

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func readyNode() *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a"},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
		}},
	}
}

func TestNodeEligible(t *testing.T) {
	now := metav1.Now()
	cases := map[string]struct {
		mutate func(*corev1.Node)
		want   bool
	}{
		"ready":              {func(*corev1.Node) {}, true},
		"not ready":          {func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionFalse }, false},
		"unknown":            {func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionUnknown }, false},
		"no ready condition": {func(n *corev1.Node) { n.Status.Conditions = nil }, false},
		"cordoned":           {func(n *corev1.Node) { n.Spec.Unschedulable = true }, false},
		"deleting":           {func(n *corev1.Node) { n.DeletionTimestamp = &now }, false},
		"kubeadm exclusion label": {func(n *corev1.Node) {
			n.Labels = map[string]string{"node.kubernetes.io/exclude-from-external-load-balancers": ""}
		}, true},
	}
	for name, c := range cases {
		node := readyNode()
		c.mutate(node)
		got, reason := NodeEligible(node)
		if got != c.want {
			t.Errorf("%s: eligible = %v (%s), want %v", name, got, reason, c.want)
		}
		if !got && reason == "" {
			t.Errorf("%s: ineligible node needs a reason", name)
		}
	}
}
