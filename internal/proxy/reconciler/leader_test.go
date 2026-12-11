package reconciler

import (
	"testing"

	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

type capturingManager struct {
	manager.Manager
	runnables []manager.Runnable
}

func (m *capturingManager) Add(r manager.Runnable) error {
	m.runnables = append(m.runnables, r)
	return nil
}

func needsLeader(t *testing.T, setup func(ctrl.Manager) error) bool {
	t.Helper()
	base, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:1"}, ctrl.Options{
		Scheme:  newScheme(t),
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	m := &capturingManager{Manager: base}
	if err := setup(m); err != nil {
		t.Fatal(err)
	}
	if len(m.runnables) != 1 {
		t.Fatalf("setup added %d runnables, want 1", len(m.runnables))
	}
	runnable, ok := m.runnables[0].(manager.LeaderElectionRunnable)
	return !ok || runnable.NeedLeaderElection()
}

// Invariant: every pod serves, and only the elected leader writes.
func TestOnlyTheStatusReconcilerNeedsLeadership(t *testing.T) {
	if needsLeader(t, (&ServeReconciler{Options: options}).SetupWithManager) {
		t.Error("the serve reconciler waits for leadership; non-leader pods would not serve")
	}
	if !needsLeader(t, (&StatusReconciler{Options: options}).SetupWithManager) {
		t.Error("the status reconciler runs without leadership; every pod would write")
	}
}
