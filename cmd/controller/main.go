// Command controller binds LoadBalancer Services to grouped node addresses.
package main

import (
	"flag"
	"os"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/dvjn/node-lb/internal/controller"
)

func main() {
	loadBalancerClass := flag.String("loadbalancer-class", "", "manage Services whose spec.loadBalancerClass matches this value; empty manages classless LoadBalancer Services. Configure the same value on the controller and all agents")
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseDevMode(false)))
	logger := ctrl.Log.WithName("setup")

	// Keep in-cluster leader-election RBAC namespaced.
	leaseNamespace := os.Getenv("POD_NAMESPACE")
	if leaseNamespace == "" {
		leaseNamespace = "kube-system"
	}

	manager, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		LeaderElection:          true,
		LeaderElectionID:        "node-lb.dvjn.dev",
		LeaderElectionNamespace: leaseNamespace,
		HealthProbeBindAddress:  ":8081",
		Metrics:                 metricsserver.Options{BindAddress: ":8080"},
	})
	if err != nil {
		logger.Error(err, "unable to create manager")
		os.Exit(1)
	}

	reconciler := &controller.ServiceReconciler{
		Client:            manager.GetClient(),
		Recorder:          manager.GetEventRecorderFor("node-lb-controller"),
		LoadBalancerClass: *loadBalancerClass,
	}
	if err := reconciler.SetupWithManager(manager); err != nil {
		logger.Error(err, "unable to set up service reconciler")
		os.Exit(1)
	}

	if err := manager.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		logger.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := manager.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		logger.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	// Status and rules persist across controller restarts.
	logger.Info("starting controller", "loadBalancerClass", *loadBalancerClass)
	if err := manager.Start(ctrl.SetupSignalHandler()); err != nil {
		logger.Error(err, "controller exited with error")
		os.Exit(1)
	}
}
