package service

import (
	"context"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/dvjn/node-lb/internal/domain"
)

// heartbeatRequest is the one request Lease events and their expiry queue;
// Reconcile recomputes everything whatever the request.
var heartbeatRequest = reconcile.Request{NamespacedName: types.NamespacedName{Name: "forwarder-heartbeats"}}

// ForwarderLeases observes the forwarder Leases from their watch events, on
// the controller's clock. The reconciler and the agent's retirement share
// it.
type ForwarderLeases struct {
	Namespace string

	now          func() time.Time
	mu           sync.Mutex
	observations domain.ForwarderObservations
}

func (f *ForwarderLeases) clock() time.Time {
	if f.now == nil {
		return time.Now()
	}
	return f.now()
}

func (f *ForwarderLeases) locked(do func(domain.ForwarderObservations)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.observations == nil {
		f.observations = domain.ForwarderObservations{}
	}
	do(f.observations)
}

// Restart starts every present Lease's observation over at now.
func (f *ForwarderLeases) Restart(now time.Time) {
	f.locked(func(o domain.ForwarderObservations) { o.Restart(now) })
}

// Reporting reports whether node's forwarder reports at now and until when.
func (f *ForwarderLeases) Reporting(node string, started, now time.Time) (reporting bool, changesAt time.Time) {
	f.locked(func(o domain.ForwarderObservations) {
		reporting, changesAt = o.Reporting(domain.ForwarderLeaseName(node), started, now)
	})
	return reporting, changesAt
}

// NotRenewed returns the nodes whose forwarder the controller has not seen
// renew a Lease that still reports at now.
func (f *ForwarderLeases) NotRenewed(nodes []string, now time.Time) []string {
	var missing []string
	f.locked(func(o domain.ForwarderObservations) {
		for _, node := range nodes {
			if !o.RenewedAndReporting(domain.ForwarderLeaseName(node), now) {
				missing = append(missing, node)
			}
		}
	})
	return missing
}

func (f *ForwarderLeases) isForwarderLease(object client.Object) bool {
	return object.GetNamespace() == f.Namespace && strings.HasPrefix(object.GetName(), domain.ForwarderLeasePrefix)
}

// observe records a Lease and reports whether its forwarder had stopped
// reporting before, so the change needs a reconcile.
func (f *ForwarderLeases) observe(object client.Object) bool {
	lease, isLease := object.(*coordinationv1.Lease)
	if !isLease || !f.isForwarderLease(lease) {
		return false
	}
	now := f.clock()
	wasReporting := false
	f.locked(func(o domain.ForwarderObservations) {
		previous, seen := o[lease.Name]
		wasReporting = seen && previous.Present && now.Before(previous.At.Add(domain.ForwarderStaleAfter))
		o.Observe(lease.Name, leaseVersion(lease), now)
	})
	return !wasReporting
}

func (f *ForwarderLeases) deleted(object client.Object) bool {
	if !f.isForwarderLease(object) {
		return false
	}
	now := f.clock()
	f.locked(func(o domain.ForwarderObservations) { o.Deleted(object.GetName(), now) })
	return true
}

// leaseVersion changes with every renewal whatever the forwarder's clock.
func leaseVersion(lease *coordinationv1.Lease) string {
	if lease.Spec.RenewTime != nil {
		return lease.Spec.RenewTime.Format(time.RFC3339Nano)
	}
	return lease.ResourceVersion
}

// Handler records every forwarder Lease event and queues the heartbeat
// request when a Lease appears, goes, or renews after going stale; the
// requeue at expiry covers the rest.
func (f *ForwarderLeases) Handler() handler.EventHandler {
	type queue = workqueue.TypedRateLimitingInterface[reconcile.Request]
	return handler.Funcs{
		CreateFunc: func(_ context.Context, e event.CreateEvent, q queue) {
			if f.observe(e.Object) {
				q.Add(heartbeatRequest)
			}
		},
		UpdateFunc: func(_ context.Context, e event.UpdateEvent, q queue) {
			if f.observe(e.ObjectNew) {
				q.Add(heartbeatRequest)
			}
		},
		DeleteFunc: func(_ context.Context, e event.DeleteEvent, q queue) {
			if f.deleted(e.Object) {
				q.Add(heartbeatRequest)
			}
		},
	}
}
