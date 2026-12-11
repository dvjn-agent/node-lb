package gateway

import (
	"context"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

var leaseNow = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func lease(renewedAgo time.Duration, durationSeconds int32) *coordinationv1.Lease {
	return &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: "node-lb-system", Name: retiredLease},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       ptr.To("node-lb-proxy-abcde"),
			LeaseDurationSeconds: ptr.To(durationSeconds),
			RenewTime:            &metav1.MicroTime{Time: leaseNow.Add(-renewedAgo)},
		},
	}
}

func TestRetirable(t *testing.T) {
	never := lease(0, 15)
	never.Spec.RenewTime = nil
	tests := []struct {
		name  string
		lease *coordinationv1.Lease
		want  bool
	}{
		{"held and renewed", lease(2*time.Second, 15), false},
		{"expired but inside the grace", lease(30*time.Second, 15), false},
		{"just released", lease(10*time.Second, 1), false},
		{"released past the grace", lease(32*time.Second, 1), true},
		{"stale by expiry", lease(time.Minute, 15), true},
		{"never renewed", never, true},
	}
	for _, test := range tests {
		if _, got := retirable(test.lease, leaseNow); got != test.want {
			t.Errorf("%s: retirable = %v, want %v", test.name, got, test.want)
		}
	}
}

type deletion struct {
	kind, namespace, name string
	resourceVersion       *string
}

func retireClient(t *testing.T, deleted *[]deletion, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			options := (&client.DeleteOptions{}).ApplyOptions(opts)
			var rv *string
			if options.Preconditions != nil {
				rv = options.Preconditions.ResourceVersion
			}
			kind := "unknown"
			switch obj.(type) {
			case *coordinationv1.Lease:
				kind = "Lease"
			case *rbacv1.Role:
				kind = "Role"
			case *rbacv1.RoleBinding:
				kind = "RoleBinding"
			}
			if err := c.Delete(ctx, obj, opts...); err != nil {
				return err
			}
			*deleted = append(*deleted, deletion{kind, obj.GetNamespace(), obj.GetName(), rv})
			return nil
		},
	}).Build()
}

func retiredObjects(l *coordinationv1.Lease) []client.Object {
	objs := []client.Object{
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: "node-lb-system", Name: retiredRBAC}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "node-lb-system", Name: retiredRBAC}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: "node-lb-system", Name: "node-lb-controller-gateway-api"}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: retiredRBAC}},
	}
	if l != nil {
		objs = append(objs, l)
	}
	return objs
}

func newRetirer(c client.Client) *RetireProxyLeader {
	return &RetireProxyLeader{Client: c, Reader: c, Namespace: "node-lb-system"}
}

func exists(t *testing.T, c client.Client, obj client.Object, namespace, name string) bool {
	t.Helper()
	return c.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, obj) == nil
}

// Invariant: a 0.2.0 proxy that still holds or renews the lease keeps it
// and its rights.
func TestRetireLeavesALiveLease(t *testing.T) {
	var deleted []deletion
	c := retireClient(t, &deleted, retiredObjects(lease(2*time.Second, 15))...)
	wait, err := newRetirer(c).retire(context.Background(), leaseNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 0 {
		t.Errorf("deleted %v while the lease was live", deleted)
	}
	if want := 13*time.Second + retireGrace + time.Second; wait != want {
		t.Errorf("wait = %s, want %s", wait, want)
	}
}

func TestRetireDeletesAStaleLeaseAfterItsRights(t *testing.T) {
	var deleted []deletion
	stale := lease(time.Minute, 15)
	stale.ResourceVersion = "42"
	c := retireClient(t, &deleted, retiredObjects(stale)...)
	wait, err := newRetirer(c).retire(context.Background(), leaseNow)
	if err != nil || wait != 0 {
		t.Fatalf("retire = %s, %v", wait, err)
	}
	var kinds []string
	for _, d := range deleted {
		kinds = append(kinds, d.kind)
		if d.namespace != "node-lb-system" || (d.name != retiredRBAC && d.name != retiredLease) {
			t.Errorf("deleted %s %s/%s", d.kind, d.namespace, d.name)
		}
	}
	if len(kinds) != 3 || kinds[0] != "RoleBinding" || kinds[1] != "Role" || kinds[2] != "Lease" {
		t.Fatalf("deleted %v, want RoleBinding, Role, then Lease", kinds)
	}
	if rv := deleted[2].resourceVersion; rv == nil || *rv == "" {
		t.Error("the Lease delete has no resourceVersion precondition; a re-acquired lease could be deleted")
	}
	if !exists(t, c, &rbacv1.Role{}, "node-lb-system", "node-lb-controller-gateway-api") || !exists(t, c, &rbacv1.Role{}, "other", retiredRBAC) {
		t.Error("another Role was deleted")
	}
}

func TestRetireCleansUpRBACWithoutALease(t *testing.T) {
	var deleted []deletion
	c := retireClient(t, &deleted, retiredObjects(nil)...)
	wait, err := newRetirer(c).retire(context.Background(), leaseNow)
	if err != nil || wait != 0 {
		t.Fatalf("retire = %s, %v", wait, err)
	}
	if len(deleted) != 2 || exists(t, c, &rbacv1.Role{}, "node-lb-system", retiredRBAC) {
		t.Errorf("deleted %v, want the stale RoleBinding and Role", deleted)
	}
	if _, err := newRetirer(c).retire(context.Background(), leaseNow); err != nil {
		t.Errorf("a second pass with nothing left failed: %v", err)
	}
}

func TestRetireProxyLeaderWaitsUntilStale(t *testing.T) {
	var deleted []deletion
	c := retireClient(t, &deleted, retiredObjects(lease(2*time.Second, 15))...)
	clock := leaseNow
	var slept []time.Duration
	r := newRetirer(c)
	r.now = func() time.Time { return clock }
	r.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		clock = clock.Add(d)
		return nil
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(slept) != 1 || len(deleted) != 3 {
		t.Errorf("slept %v and deleted %v, want one wait and then the retirement", slept, deleted)
	}
	if exists(t, c, &coordinationv1.Lease{}, "node-lb-system", retiredLease) {
		t.Error("the lease survived")
	}
}
