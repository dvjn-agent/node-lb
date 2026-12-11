package serve

import (
	"testing"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/dvjn/node-lb/internal/managertest"
)

func needsLeader(t *testing.T, setup func(ctrl.Manager) error) bool {
	t.Helper()
	m := managertest.New(t, ctrl.Options{Scheme: newScheme(t)})
	if err := setup(m); err != nil {
		t.Fatal(err)
	}
	if len(m.Runnables) != 1 {
		t.Fatalf("setup added %d runnables, want 1", len(m.Runnables))
	}
	return managertest.NeedsLeader(m.Runnables[0])
}

// Invariant: every pod serves, leader or not.
func TestServeDoesNotNeedLeadership(t *testing.T) {
	if needsLeader(t, (&Reconciler{Options: options}).SetupWithManager) {
		t.Error("the serve reconciler waits for leadership; non-leader pods would not serve")
	}
}
