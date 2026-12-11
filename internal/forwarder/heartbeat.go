package forwarder

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/dvjn/node-lb/internal/domain"
)

const (
	// minRenewGap bounds the renewals that a burst of syncs causes.
	minRenewGap = time.Second
)

// Heartbeat renews the node's forwarder Lease after a successful nftables
// sync and on every tick while the last sync succeeded.
type Heartbeat struct {
	Client    client.Client
	Namespace string
	NodeName  string
	Interval  time.Duration

	now func() time.Time

	mu        sync.Mutex
	synced    bool
	lastRenew time.Time
	kick      chan struct{}
}

func (h *Heartbeat) init() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.kick == nil {
		h.kick = make(chan struct{}, 1)
	}
	if h.now == nil {
		h.now = time.Now
	}
	if h.Interval == 0 {
		h.Interval = domain.ForwarderRenewInterval
	}
}

// Synced records the outcome of a sync; a success renews the Lease soon.
func (h *Heartbeat) Synced(err error) {
	h.init()
	h.mu.Lock()
	h.synced = err == nil
	h.mu.Unlock()
	if err == nil {
		select {
		case h.kick <- struct{}{}:
		default:
		}
	}
}

func (h *Heartbeat) Start(ctx context.Context) error {
	h.init()
	logger := log.FromContext(ctx).WithName("heartbeat")
	ticker := time.NewTicker(h.Interval)
	defer ticker.Stop()
	for {
		kicked := false
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-h.kick:
			kicked = true
		}
		if !h.due(kicked) {
			continue
		}
		if err := h.renew(ctx); err != nil {
			logger.Error(err, "renewing the forwarder Lease", "lease", domain.ForwarderLeaseName(h.NodeName))
		}
	}
}

// due reports whether to renew now: only after a successful sync, and a
// kick within minRenewGap of the last renewal waits for the next tick.
func (h *Heartbeat) due(kicked bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.synced {
		return false
	}
	return !kicked || h.now().Sub(h.lastRenew) >= minRenewGap
}

// renew patches the Lease's renewal time, creating the Lease if it is
// missing, without reading it. The Node owns the Lease, so deleting the Node
// collects it.
func (h *Heartbeat) renew(ctx context.Context) error {
	var node corev1.Node
	if err := h.Client.Get(ctx, types.NamespacedName{Name: h.NodeName}, &node); err != nil {
		return fmt.Errorf("reading Node %s: %w", h.NodeName, err)
	}
	now := metav1.NewMicroTime(h.now())
	spec := coordinationv1.LeaseSpec{
		HolderIdentity:       ptr.To(h.NodeName),
		LeaseDurationSeconds: ptr.To(int32(domain.ForwarderStaleAfter / time.Second)),
		RenewTime:            &now,
	}
	meta := metav1.ObjectMeta{
		Namespace: h.Namespace,
		Name:      domain.ForwarderLeaseName(h.NodeName),
		Labels:    map[string]string{domain.ForwarderLeaseLabel: domain.ForwarderLeaseLabelValue},
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "v1", Kind: "Node", Name: node.Name, UID: node.UID,
		}},
	}
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"labels": meta.Labels, "ownerReferences": meta.OwnerReferences},
		"spec":     spec,
	})
	if err != nil {
		return err
	}
	lease := &coordinationv1.Lease{ObjectMeta: *meta.DeepCopy()}
	err = h.Client.Patch(ctx, lease, client.RawPatch(types.MergePatchType, patch))
	if apierrors.IsNotFound(err) {
		spec.AcquireTime = &now
		err = h.Client.Create(ctx, &coordinationv1.Lease{ObjectMeta: meta, Spec: spec})
	}
	if err != nil {
		return fmt.Errorf("renewing Lease %s/%s: %w", meta.Namespace, meta.Name, err)
	}
	h.mu.Lock()
	h.lastRenew = now.Time
	h.mu.Unlock()
	return nil
}
