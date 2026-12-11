package service

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/dvjn/node-lb/internal/domain"
)

const leaseNamespace = "node-lb-system"

func forwarderLease(node string, renewed time.Time) *coordinationv1.Lease {
	return &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: leaseNamespace,
			Name:      domain.ForwarderLeaseName(node),
			Labels:    map[string]string{domain.ForwarderLeaseLabel: domain.ForwarderLeaseLabelValue},
		},
		Spec: coordinationv1.LeaseSpec{RenewTime: &metav1.MicroTime{Time: renewed}},
	}
}

// heartbeatFixture runs a reconciler and its Lease observer on one clock.
type heartbeatFixture struct {
	t          *testing.T
	clock      time.Time
	reconciler *Reconciler
	recorder   *record.FakeRecorder
	queue      workqueue.TypedRateLimitingInterface[reconcile.Request]
}

func newHeartbeatFixture(t *testing.T) *heartbeatFixture {
	f := &heartbeatFixture{t: t, clock: time.Unix(10000, 0), recorder: record.NewFakeRecorder(32)}
	f.reconciler = newReconciler(t, f.recorder, lbNode(),
		lbService("web", time.Unix(1000, 0), "uid-web"), readySlice("web"))
	f.reconciler.now = func() time.Time { return f.clock }
	f.reconciler.Leases = &ForwarderLeases{Namespace: leaseNamespace, now: func() time.Time { return f.clock }}
	f.queue = workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	t.Cleanup(f.queue.ShutDown)
	return f
}

func (f *heartbeatFixture) advance(d time.Duration) { f.clock = f.clock.Add(d) }

// event delivers a Lease event and reports whether it queued the heartbeat.
func (f *heartbeatFixture) event(kind string, lease client.Object) bool {
	before := f.queue.Len()
	h := f.reconciler.Leases.Handler()
	switch kind {
	case "create":
		h.Create(context.Background(), event.CreateEvent{Object: lease}, f.queue)
	case "update":
		h.Update(context.Background(), event.UpdateEvent{ObjectOld: lease, ObjectNew: lease}, f.queue)
	case "delete":
		h.Delete(context.Background(), event.DeleteEvent{Object: lease}, f.queue)
	}
	queued := f.queue.Len() > before
	for f.queue.Len() > 0 {
		item, _ := f.queue.Get()
		f.queue.Done(item)
		f.queue.Forget(item)
	}
	return queued
}

func (f *heartbeatFixture) reconcile() ctrl.Result {
	f.t.Helper()
	result, err := f.reconciler.Reconcile(context.Background(), heartbeatRequest)
	if err != nil {
		f.t.Fatalf("Reconcile: %v", err)
	}
	return result
}

func (f *heartbeatFixture) advertised() bool {
	f.t.Helper()
	return len(serviceIngress(f.t, f.reconciler, "web")) == 1
}

func (f *heartbeatFixture) withdrawals() []string {
	var withdrawn []string
	for _, e := range drainEvents(f.recorder) {
		if strings.Contains(e, "AddressesWithdrawn") {
			withdrawn = append(withdrawn, e)
		}
	}
	return withdrawn
}

func TestUnchangedLeaseWithdrawsAndRenewalRestores(t *testing.T) {
	f := newHeartbeatFixture(t)
	f.event("create", forwarderLease("node-a", f.clock))
	if result := f.reconcile(); !f.advertised() || result.RequeueAfter != domain.ForwarderStaleAfter {
		t.Fatalf("fresh Lease: advertised %v, requeue after %s", f.advertised(), result.RequeueAfter)
	}
	f.withdrawals()

	f.advance(domain.ForwarderStaleAfter - time.Second)
	f.reconcile()
	if !f.advertised() {
		t.Fatal("withdrawn before the threshold passed")
	}
	f.advance(time.Second)
	f.reconcile()
	if f.advertised() {
		t.Fatal("still advertised once the Lease stopped changing for the threshold")
	}
	if withdrawn := f.withdrawals(); len(withdrawn) != 1 || !strings.Contains(withdrawn[0], domain.NotReporting) {
		t.Fatalf("events = %v, want one AddressesWithdrawn naming %q", withdrawn, domain.NotReporting)
	}

	if !f.event("update", forwarderLease("node-a", f.clock)) {
		t.Fatal("a renewal after going stale did not queue a reconcile")
	}
	f.reconcile()
	if !f.advertised() {
		t.Fatal("not advertised again after the renewal")
	}
}

func TestRestartWithOldLeasesWithdrawsNothingUntilTheThreshold(t *testing.T) {
	f := newHeartbeatFixture(t)
	f.event("create", forwarderLease("node-a", f.clock.Add(-time.Hour)))
	f.advance(5 * time.Second)
	if f.reconcile(); !f.advertised() {
		t.Fatal("a Lease renewed an hour ago, on a forwarder clock, withdrew the node at start")
	}
	f.advance(domain.ForwarderStaleAfter - time.Second)
	if f.reconcile(); !f.advertised() {
		t.Fatal("withdrawn within the threshold after the start")
	}
	f.advance(time.Second)
	if f.reconcile(); f.advertised() {
		t.Fatal("a Lease that never renewed after the start stays advertised")
	}
}

func TestSkewedForwarderClockDoesNotMatter(t *testing.T) {
	f := newHeartbeatFixture(t)
	skew := -10 * time.Minute
	f.event("create", forwarderLease("node-a", f.clock.Add(skew)))
	f.reconcile()
	for range 6 {
		f.advance(domain.ForwarderRenewInterval)
		f.event("update", forwarderLease("node-a", f.clock.Add(skew)))
		if f.reconcile(); !f.advertised() {
			t.Fatal("a renewing forwarder with a slow clock is withdrawn")
		}
	}
}

func TestDeletedLeaseWithdrawsAfterTheThreshold(t *testing.T) {
	f := newHeartbeatFixture(t)
	f.event("create", forwarderLease("node-a", f.clock))
	f.reconcile()
	f.advance(domain.ForwarderGracePeriod * 2)
	f.event("update", forwarderLease("node-a", f.clock))
	if !f.event("delete", forwarderLease("node-a", f.clock)) {
		t.Fatal("a deletion did not queue a reconcile")
	}
	result := f.reconcile()
	if !f.advertised() {
		t.Fatal("a deleted Lease withdrew the node at once, as if never seen")
	}
	if result.RequeueAfter != domain.ForwarderStaleAfter {
		t.Errorf("requeue after %s, want the threshold", result.RequeueAfter)
	}
	f.advance(domain.ForwarderStaleAfter)
	if f.reconcile(); f.advertised() {
		t.Fatal("still advertised the threshold after the deletion")
	}
}

func TestMissingLeaseWithdrawsOnlyAfterTheGrace(t *testing.T) {
	f := newHeartbeatFixture(t)
	result := f.reconcile()
	if !f.advertised() || result.RequeueAfter != domain.ForwarderGracePeriod {
		t.Fatalf("at start: advertised %v, requeue after %s", f.advertised(), result.RequeueAfter)
	}
	f.advance(domain.ForwarderGracePeriod - time.Second)
	if f.reconcile(); !f.advertised() {
		t.Fatal("withdrawn within the grace")
	}
	f.advance(time.Second)
	if result := f.reconcile(); f.advertised() || result.RequeueAfter != 0 {
		t.Fatalf("after the grace: advertised %v, requeue after %s", f.advertised(), result.RequeueAfter)
	}
}

func TestLeaseHandlerQueuesOnlyWhatChangesReporting(t *testing.T) {
	f := newHeartbeatFixture(t)
	if !f.event("create", forwarderLease("node-a", f.clock)) {
		t.Error("a new Lease did not queue a reconcile")
	}
	f.advance(domain.ForwarderRenewInterval)
	if f.event("update", forwarderLease("node-a", f.clock)) {
		t.Error("renewing a fresh Lease queued a reconcile")
	}

	other := forwarderLease("node-a", f.clock)
	other.Namespace = "elsewhere"
	leader := forwarderLease("node-a", f.clock)
	leader.Name = "node-lb.dvjn.dev"
	for _, lease := range []*coordinationv1.Lease{other, leader} {
		if f.event("create", lease) || f.event("delete", lease) {
			t.Errorf("Lease %s/%s queued a reconcile", lease.Namespace, lease.Name)
		}
	}
}

func TestOnlyTheHeartbeatRequestRequeues(t *testing.T) {
	reconciler := newReconciler(t, record.NewFakeRecorder(32), lbNode(),
		lbService("web", time.Unix(1000, 0), "uid-web"), readySlice("web"))
	result, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "default", Name: "web"}})
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("a Service request returned %+v, %v; want no requeue", result, err)
	}
}

func TestNodeEventsQueueTheHeartbeat(t *testing.T) {
	reconciler := newReconciler(t, record.NewFakeRecorder(32), lbNode())
	if requests := reconciler.mapNodeToServices(context.Background(), lbNode()); !slices.Contains(requests, heartbeatRequest) {
		t.Fatalf("requests = %v, want the heartbeat request", requests)
	}
}
