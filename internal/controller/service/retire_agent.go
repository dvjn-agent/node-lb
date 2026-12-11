package service

import (
	"context"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/dvjn/node-lb/internal/domain"
)

// RetiredAgent names 0.2.0's agent DaemonSet, its ServiceAccount and its
// ClusterRole and ClusterRoleBinding. Remove RetireAgent in 0.4.0.
const RetiredAgent = "node-lb-agent"

const retireAgentPoll = 5 * time.Second

// RetireAgent deletes what 0.2.0's agent left once the controller has seen
// the forwarder of every node with group addresses renew its Lease, then
// returns. It never gives up waiting: while a forwarder does not report, the
// agent keeps programming. The agent's nftables tables stay; the forwarders
// adopt them. It runs on the leader only.
type RetireAgent struct {
	Client client.Client
	// Reader reads the DaemonSet without an informer.
	Reader    client.Reader
	Namespace string
	Leases    *ForwarderLeases

	now   func() time.Time
	sleep func(context.Context, time.Duration) error
}

func (r *RetireAgent) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("retire-agent")
	ctx = log.IntoContext(ctx, logger)
	now, sleep := r.now, r.sleep
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = sleepContext
	}
	var waitingFor []string
	for {
		done, missing, err := r.retire(ctx, now())
		switch {
		case err != nil:
			logger.Error(err, "retiring the 0.2.0 agent")
		case !done && !slices.Equal(missing, waitingFor):
			logger.Info("keeping the 0.2.0 agent until these nodes' forwarders report", "nodes", missing)
		}
		waitingFor = missing
		if done {
			return nil
		}
		if err := sleep(ctx, retireAgentPoll); err != nil {
			return nil
		}
	}
}

// retire deletes the agent's objects once the forwarders have taken over.
// It reports whether nothing is left to do and, if not, the nodes whose
// forwarders it waits for.
func (r *RetireAgent) retire(ctx context.Context, now time.Time) (bool, []string, error) {
	var daemonSet appsv1.DaemonSet
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: r.Namespace, Name: RetiredAgent}, &daemonSet)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return false, nil, fmt.Errorf("reading DaemonSet %s: %w", RetiredAgent, err)
	default:
		missing, err := r.notReporting(ctx, now)
		if err != nil || len(missing) > 0 {
			return false, missing, err
		}
	}

	namespaced := metav1.ObjectMeta{Namespace: r.Namespace, Name: RetiredAgent}
	cluster := metav1.ObjectMeta{Name: RetiredAgent}
	for _, object := range []struct {
		kind string
		obj  client.Object
	}{
		{"DaemonSet", &appsv1.DaemonSet{ObjectMeta: namespaced}},
		{"ClusterRoleBinding", &rbacv1.ClusterRoleBinding{ObjectMeta: cluster}},
		{"ClusterRole", &rbacv1.ClusterRole{ObjectMeta: cluster}},
		{"ServiceAccount", &corev1.ServiceAccount{ObjectMeta: namespaced}},
	} {
		err := r.Client.Delete(ctx, object.obj, client.PropagationPolicy(metav1.DeletePropagationBackground))
		if client.IgnoreNotFound(err) != nil {
			return false, nil, fmt.Errorf("deleting %s %s: %w", object.kind, RetiredAgent, err)
		}
		if err == nil {
			log.FromContext(ctx).Info("deleted the 0.2.0 agent's "+object.kind, "name", RetiredAgent)
		}
	}
	return true, nil, nil
}

// notReporting returns the nodes with group addresses whose forwarder the
// controller has not seen renew a Lease that still reports.
func (r *RetireAgent) notReporting(ctx context.Context, now time.Time) ([]string, error) {
	var nodeList corev1.NodeList
	if err := r.Client.List(ctx, &nodeList); err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}
	var grouped []string
	for _, node := range nodeList.Items {
		if parsed, _ := domain.ParseNodeGroups(node.Name, node.Annotations); len(parsed.Groups) > 0 {
			grouped = append(grouped, node.Name)
		}
	}
	return r.Leases.NotRenewed(grouped, now), nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	return nil
}
