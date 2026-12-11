package gateway

import (
	"context"
	"fmt"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// What 0.2.0's proxy leader election left behind in the controller's
// namespace. Remove RetireProxyLeader in 0.4.0.
const (
	retiredLease = "proxy.node-lb.dvjn.dev"
	retiredRBAC  = "node-lb-proxy"

	// retireGrace outlasts a 0.2.0 candidate's 2s retry, so a lease stale
	// past it has no pod left that could take it.
	retireGrace = 30 * time.Second
	retryAfter  = 10 * time.Second
)

// RetireProxyLeader removes what 0.2.0's proxy leader election left, its
// lease and its Role and RoleBinding, once no 0.2.0 proxy can hold the lease
// any more, then returns. It runs on the leader only.
type RetireProxyLeader struct {
	Client client.Client
	// Reader reads the lease without an informer.
	Reader    client.Reader
	Namespace string

	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

func (r *RetireProxyLeader) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("retire-proxy-leader")
	now, sleep := r.now, r.sleep
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepContext
	}
	ctx = log.IntoContext(ctx, logger)
	waiting := false
	for {
		wait, err := r.retire(ctx, now())
		if err != nil {
			logger.Error(err, "retiring the 0.2.0 proxy lease")
			wait = retryAfter
		}
		if wait == 0 {
			return nil
		}
		if !waiting && err == nil {
			logger.Info("waiting for the 0.2.0 proxy lease to go stale", "lease", retiredLease, "wait", wait.String())
			waiting = true
		}
		if err := sleep(ctx, wait); err != nil {
			return nil
		}
	}
}

// retire deletes what it can at now and returns how long to wait before the
// next attempt, or zero when nothing is left.
func (r *RetireProxyLeader) retire(ctx context.Context, now time.Time) (time.Duration, error) {
	var lease coordinationv1.Lease
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: retiredLease}, &lease)
	if apierrors.IsNotFound(err) {
		return 0, r.deleteRBAC(ctx)
	}
	if err != nil {
		return 0, fmt.Errorf("reading Lease %s: %w", retiredLease, err)
	}
	if deadline, ok := retirable(&lease, now); !ok {
		return max(deadline.Sub(now), 0) + time.Second, nil
	}
	if err := r.deleteRBAC(ctx); err != nil {
		return 0, err
	}
	err = r.Client.Delete(ctx, &lease, client.Preconditions{ResourceVersion: &lease.ResourceVersion})
	if apierrors.IsConflict(err) {
		return time.Second, nil
	}
	if client.IgnoreNotFound(err) != nil {
		return 0, fmt.Errorf("deleting Lease %s: %w", retiredLease, err)
	}
	log.FromContext(ctx).Info("deleted the 0.2.0 proxy Lease", "lease", retiredLease)
	return 0, nil
}

// deleteRBAC removes the RoleBinding before the Role, so a straggler loses
// its rights at once.
func (r *RetireProxyLeader) deleteRBAC(ctx context.Context) error {
	meta := metav1.ObjectMeta{Namespace: r.Namespace, Name: retiredRBAC}
	for _, object := range []struct {
		kind string
		obj  client.Object
	}{{"RoleBinding", &rbacv1.RoleBinding{ObjectMeta: meta}}, {"Role", &rbacv1.Role{ObjectMeta: meta}}} {
		err := r.Client.Delete(ctx, object.obj)
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("deleting %s %s: %w", object.kind, retiredRBAC, err)
		}
		if err == nil {
			log.FromContext(ctx).Info("deleted the 0.2.0 proxy "+object.kind, "name", retiredRBAC)
		}
	}
	return nil
}

// retirable reports whether the lease has been stale for longer than the
// grace, and otherwise when it will be.
func retirable(lease *coordinationv1.Lease, now time.Time) (time.Time, bool) {
	if lease.Spec.RenewTime == nil {
		return time.Time{}, true
	}
	var duration time.Duration
	if lease.Spec.LeaseDurationSeconds != nil {
		duration = time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second
	}
	deadline := lease.Spec.RenewTime.Add(duration + retireGrace)
	return deadline, now.After(deadline)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
