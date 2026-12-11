package service

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dvjn/node-lb/internal/domain"
)

func agentLeftovers() []client.Object {
	namespaced := metav1.ObjectMeta{Namespace: leaseNamespace, Name: RetiredAgent}
	cluster := metav1.ObjectMeta{Name: RetiredAgent}
	return []client.Object{
		&appsv1.DaemonSet{ObjectMeta: namespaced},
		&corev1.ServiceAccount{ObjectMeta: namespaced},
		&rbacv1.ClusterRole{ObjectMeta: cluster},
		&rbacv1.ClusterRoleBinding{ObjectMeta: cluster},
	}
}

func remainingLeftovers(t *testing.T, c client.Client) []string {
	t.Helper()
	var remaining []string
	for _, object := range agentLeftovers() {
		err := c.Get(context.Background(), types.NamespacedName{Namespace: object.GetNamespace(), Name: object.GetName()}, object)
		switch {
		case err == nil:
			remaining = append(remaining, fmt.Sprintf("%T", object))
		case !apierrors.IsNotFound(err):
			t.Fatal(err)
		}
	}
	return remaining
}

func newRetireAgent(t *testing.T, leftovers []client.Object, objects ...client.Object) *RetireAgent {
	t.Helper()
	scheme := newScheme(t)
	for _, add := range []func(*runtime.Scheme) error{appsv1.AddToScheme, rbacv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(leftovers, objects...)...).Build()
	return &RetireAgent{Client: c, Reader: c, Namespace: leaseNamespace, Leases: &ForwarderLeases{Namespace: leaseNamespace}}
}

// renewed has the controller see node's forwarder Lease appear and renew.
func renewed(r *RetireAgent, node string, at time.Time) {
	r.Leases.locked(func(o domain.ForwarderObservations) {
		o.Observe(domain.ForwarderLeaseName(node), "first", at.Add(-domain.ForwarderRenewInterval))
		o.Observe(domain.ForwarderLeaseName(node), "second", at)
	})
}

func TestRetireAgent(t *testing.T) {
	now := time.Unix(10000, 0)
	nodeB := lbNode()
	nodeB.Name = "node-b"
	ungrouped := lbNode()
	ungrouped.Name = "node-c"
	ungrouped.Annotations = nil
	nodes := []client.Object{lbNode(), nodeB, ungrouped}
	cases := map[string]struct {
		leftovers  []client.Object
		renewedOn  []string
		seenOnceOn []string
		at         time.Time
		retired    bool
		waitingFor []string
	}{
		"no forwarder has reported": {
			leftovers: agentLeftovers(), at: now, waitingFor: []string{"node-a", "node-b"},
		},
		"no forwarder has reported, long after the start": {
			leftovers: agentLeftovers(), at: now.Add(time.Hour), waitingFor: []string{"node-a", "node-b"},
		},
		"one grouped node's forwarder has not reported": {
			leftovers: agentLeftovers(), renewedOn: []string{"node-a"}, at: now, waitingFor: []string{"node-b"},
		},
		"a Lease seen only once has not been seen to renew": {
			leftovers: agentLeftovers(), renewedOn: []string{"node-a"}, seenOnceOn: []string{"node-b"}, at: now, waitingFor: []string{"node-b"},
		},
		"a renewal that went stale": {
			leftovers: agentLeftovers(), renewedOn: []string{"node-a", "node-b"}, at: now.Add(domain.ForwarderStaleAfter), waitingFor: []string{"node-a", "node-b"},
		},
		"every grouped node's forwarder renews": {
			leftovers: agentLeftovers(), renewedOn: []string{"node-a", "node-b"}, at: now, retired: true,
		},
		"no agent DaemonSet: the rest goes at once": {
			leftovers: agentLeftovers()[1:], at: now, retired: true,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRetireAgent(t, c.leftovers, nodes...)
			for _, node := range c.renewedOn {
				renewed(r, node, now)
			}
			for _, node := range c.seenOnceOn {
				r.Leases.locked(func(o domain.ForwarderObservations) { o.Observe(domain.ForwarderLeaseName(node), "only", now) })
			}
			done, waitingFor, err := r.retire(context.Background(), c.at)
			if err != nil {
				t.Fatal(err)
			}
			remaining := remainingLeftovers(t, r.Client)
			if done != c.retired || (len(remaining) == 0) != c.retired || !slices.Equal(waitingFor, c.waitingFor) {
				t.Fatalf("done = %v waiting for %v with %v left; want retired %v waiting for %v", done, waitingFor, remaining, c.retired, c.waitingFor)
			}
			if done {
				if done, _, err := r.retire(context.Background(), c.at); !done || err != nil {
					t.Fatalf("a second pass with nothing left returned %v, %v", done, err)
				}
			}
		})
	}
}

func TestRetireAgentKeepsWaitingWithoutForwarders(t *testing.T) {
	clock := time.Unix(10000, 0)
	r := newRetireAgent(t, agentLeftovers(), lbNode())
	r.now = func() time.Time { return clock }
	ctx, cancel := context.WithCancel(context.Background())
	polls := 0
	r.sleep = func(ctx context.Context, d time.Duration) error {
		clock = clock.Add(d)
		if polls++; clock.Sub(time.Unix(10000, 0)) > 2*domain.ForwarderGracePeriod {
			cancel()
		}
		return ctx.Err()
	}
	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if remaining := remainingLeftovers(t, r.Client); len(remaining) != len(agentLeftovers()) {
		t.Fatalf("retired on a timeout alone after %d polls; left %v", polls, remaining)
	}
}
