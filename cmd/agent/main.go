// Command agent programs controller-approved nftables bindings on each node.
package main

import (
	"errors"
	"flag"
	"os"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/dvjn/node-lb/internal/agent"
	"github.com/dvjn/node-lb/internal/nft"
)

// The host-network agent has no safe fixed probe port.
const defaultHealthProbeBindAddress = "0"

func main() {
	dryRun := flag.Bool("dry-run", false, "log the rendered nftables ruleset instead of programming the host")
	healthProbeBindAddress := flag.String("health-probe-bind-address", defaultHealthProbeBindAddress,
		"address for the health probe endpoint; \"0\" disables it")
	loadBalancerClass := flag.String("loadbalancer-class", "", "manage Services whose spec.loadBalancerClass matches this value; empty manages classless LoadBalancer Services. Configure the same value on the controller and all agents")
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseDevMode(false)))
	logger := ctrl.Log.WithName("setup")

	nodeName := os.Getenv("NODE_NAME")
	if nodeName == "" {
		// Never guess the target node.
		logger.Error(errors.New("NODE_NAME environment variable is not set"), "unable to start agent")
		os.Exit(1)
	}

	var nftables nft.Interface
	if *dryRun {
		nftables = nft.NewDryRun(ctrl.Log.WithName("nft"))
	} else {
		syncer, err := nft.New()
		if err != nil {
			logger.Error(err, "unable to use nftables on this host")
			os.Exit(1)
		}
		nftables = syncer
	}

	// Avoid fixed host ports; agents do not share writes.
	manager, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		LeaderElection:         false,
		HealthProbeBindAddress: *healthProbeBindAddress,
		Metrics:                metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		logger.Error(err, "unable to create manager")
		os.Exit(1)
	}

	reconciler := &agent.Reconciler{
		Client:            manager.GetClient(),
		NodeName:          nodeName,
		NFT:               nftables,
		LoadBalancerClass: *loadBalancerClass,
	}
	if !*dryRun {
		reconciler.HostAddresses = agent.InterfaceAddresses
	}
	if err := reconciler.SetupWithManager(manager); err != nil {
		logger.Error(err, "unable to set up agent reconciler")
		os.Exit(1)
	}

	if err := manager.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		logger.Error(err, "unable to set up health check")
		os.Exit(1)
	}

	// Rules persist across agent restarts.
	logger.Info("starting agent", "node", nodeName, "dryRun", *dryRun,
		"loadBalancerClass", *loadBalancerClass)
	if err := manager.Start(ctrl.SetupSignalHandler()); err != nil {
		logger.Error(err, "agent exited with error")
		os.Exit(1)
	}
}
