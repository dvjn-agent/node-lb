package cluster

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakediscovery "k8s.io/client-go/discovery/fake"
	clienttesting "k8s.io/client-go/testing"
)

func discoveryWith(kinds ...string) *fakediscovery.FakeDiscovery {
	d := &fakediscovery.FakeDiscovery{Fake: &clienttesting.Fake{}}
	if len(kinds) > 0 {
		list := &metav1.APIResourceList{GroupVersion: "gateway.networking.k8s.io/v1"}
		for _, kind := range kinds {
			list.APIResources = append(list.APIResources, metav1.APIResource{Kind: kind})
		}
		d.Resources = []*metav1.APIResourceList{list}
	}
	return d
}

func TestInstalled(t *testing.T) {
	tests := []struct {
		name  string
		kinds []string
		want  bool
	}{
		{"no group", nil, false},
		{"some kinds", []string{"GatewayClass", "Gateway"}, false},
		{"every kind", []string{"GatewayClass", "Gateway", "HTTPRoute", "GRPCRoute"}, true},
	}
	for _, test := range tests {
		got, err := Installed(discoveryWith(test.kinds...))
		if err != nil || got != test.want {
			t.Errorf("%s: Installed = %v, %v, want %v", test.name, got, err, test.want)
		}
	}

	failing := discoveryWith()
	failing.PrependReactor("*", "*", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	if _, err := Installed(failing); err == nil {
		t.Error("a discovery failure was taken as an answer")
	}
}

func TestWatcherReportsTheInstall(t *testing.T) {
	var present atomic.Bool
	installed := make(chan struct{})
	w := &Watcher{Installed: func() (bool, error) { return present.Load(), nil }, Interval: time.Millisecond,
		OnInstalled: func() { close(installed) }}
	done := make(chan error)
	go func() { done <- w.Start(context.Background()) }()

	time.Sleep(10 * time.Millisecond)
	select {
	case <-installed:
		t.Fatal("reported an install before the CRDs existed")
	default:
	}
	present.Store(true)
	select {
	case <-installed:
	case <-time.After(5 * time.Second):
		t.Fatal("the install was never reported")
	}
	if err := <-done; err != nil {
		t.Errorf("watcher returned %v", err)
	}
	if w.NeedLeaderElection() {
		t.Error("the watcher waits for leadership; a standby replica would never notice the CRDs")
	}
}
