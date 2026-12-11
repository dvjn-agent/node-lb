package forwarder

import (
	"context"
	"errors"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dvjn/node-lb/internal/domain"
)

func newHeartbeat(t *testing.T, clock *time.Time) (*Heartbeat, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "uid-node-a"}}
	fakeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()
	h := &Heartbeat{Client: fakeClient, Namespace: "node-lb-system", NodeName: "node-a", now: func() time.Time { return *clock }}
	h.init()
	return h, fakeClient
}

func renewTime(t *testing.T, c client.Client) time.Time {
	t.Helper()
	var lease coordinationv1.Lease
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "node-lb-system", Name: "forwarder-node-a"}, &lease); err != nil {
		t.Fatal(err)
	}
	if lease.Labels[domain.ForwarderLeaseLabel] != domain.ForwarderLeaseLabelValue {
		t.Errorf("labels = %v", lease.Labels)
	}
	if owners := lease.OwnerReferences; len(owners) != 1 || owners[0].Kind != "Node" || owners[0].Name != "node-a" || owners[0].UID != "uid-node-a" {
		t.Errorf("owner references = %+v, want the Node", owners)
	}
	if lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != "node-a" {
		t.Errorf("holder = %v", lease.Spec.HolderIdentity)
	}
	return lease.Spec.RenewTime.Time
}

// tick renews as the Start loop does for a tick or a kick.
func tick(t *testing.T, h *Heartbeat, kicked bool) {
	t.Helper()
	if !h.due(kicked) {
		return
	}
	if err := h.renew(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestHeartbeatRenewsOnlyAfterASuccessfulSync(t *testing.T) {
	clock := time.Unix(1000, 0)
	h, c := newHeartbeat(t, &clock)

	tick(t, h, false)
	var leases coordinationv1.LeaseList
	if err := c.List(context.Background(), &leases); err != nil || len(leases.Items) != 0 {
		t.Fatalf("a Lease exists before any sync: %v %v", leases.Items, err)
	}

	h.Synced(nil)
	tick(t, h, true)
	if got := renewTime(t, c); !got.Equal(clock) {
		t.Fatalf("created with renewTime %v, want %v", got, clock)
	}

	clock = clock.Add(10 * time.Second)
	tick(t, h, false)
	if got := renewTime(t, c); !got.Equal(clock) {
		t.Fatalf("tick renewed to %v, want %v", got, clock)
	}

	renewed := clock
	clock = clock.Add(10 * time.Second)
	h.Synced(errors.New("nft failed"))
	tick(t, h, false)
	if got := renewTime(t, c); !got.Equal(renewed) {
		t.Fatalf("renewed to %v after a failed sync", got)
	}

	h.Synced(nil)
	tick(t, h, true)
	if got := renewTime(t, c); !got.Equal(clock) {
		t.Fatalf("a successful sync renewed to %v, want %v", got, clock)
	}
}

func TestHeartbeatBoundsRenewalsOfSyncBursts(t *testing.T) {
	clock := time.Unix(1000, 0)
	h, c := newHeartbeat(t, &clock)
	h.Synced(nil)
	tick(t, h, true)

	first := clock
	clock = clock.Add(100 * time.Millisecond)
	tick(t, h, true)
	if got := renewTime(t, c); !got.Equal(first) {
		t.Fatalf("a kick right after a renewal renewed again, to %v", got)
	}
	tick(t, h, false)
	if got := renewTime(t, c); !got.Equal(clock) {
		t.Fatalf("a tick right after a renewal skipped it: %v", got)
	}
}

func TestHeartbeatKeepsRenewingFromStart(t *testing.T) {
	clock := time.Now().Truncate(time.Second)
	h, c := newHeartbeat(t, &clock)
	h.Interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- h.Start(ctx) }()

	h.Synced(nil)
	deadline := time.Now().Add(5 * time.Second)
	for {
		var lease coordinationv1.Lease
		err := c.Get(ctx, types.NamespacedName{Namespace: "node-lb-system", Name: "forwarder-node-a"}, &lease)
		if err == nil && lease.Spec.RenewTime != nil && lease.Spec.RenewTime.Equal(&metav1.MicroTime{Time: clock}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no renewal from the loop: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
