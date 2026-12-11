package deploy

import (
	"bufio"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	"github.com/dvjn/node-lb/internal/proxy"
	"github.com/dvjn/node-lb/internal/proxy/caddyconfig"
)

const (
	proxyAccount     = "node-lb-proxy"
	forwarderAccount = "node-lb-forwarder"
)

// objects decodes node-lb.yaml with the built-in types only, so a document
// whose kind needs a CRD fails here.
func objects(t *testing.T) []runtime.Object {
	t.Helper()
	file, err := os.Open("node-lb.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader := yaml.NewYAMLReader(bufio.NewReader(file))
	var objs []runtime.Object
	for {
		doc, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return objs
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(doc)) == "" {
			continue
		}
		obj, gvk, err := clientgoscheme.Codecs.UniversalDeserializer().Decode(doc, nil, nil)
		if err != nil {
			t.Fatalf("document %d: %v", len(objs), err)
		}
		if gvk.Group == "gateway.networking.k8s.io" {
			t.Errorf("document %d is a %s, which needs the Gateway API CRDs", len(objs), gvk)
		}
		objs = append(objs, obj)
	}
}

func find[T runtime.Object](objs []runtime.Object, match func(T) bool) []T {
	var found []T
	for _, obj := range objs {
		if typed, ok := obj.(T); ok && match(typed) {
			found = append(found, typed)
		}
	}
	return found
}

func boundToProxy(subjects []rbacv1.Subject) bool {
	return slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool {
		return s.Kind == rbacv1.ServiceAccountKind && s.Name == proxyAccount
	})
}

// Invariant: the proxy only reads. Its account is bound once, to a
// ClusterRole of reads, and the file has no Role or RoleBinding of 0.2.0's
// name, so applying it never touches those of a running 0.2.0 proxy.
func TestProxyIsReadOnly(t *testing.T) {
	objs := objects(t)
	if stale := find(objs, func(r *rbacv1.Role) bool { return r.Name == proxyAccount }); len(stale) > 0 {
		t.Error("the file holds a Role named node-lb-proxy")
	}
	if stale := find(objs, func(b *rbacv1.RoleBinding) bool { return b.Name == proxyAccount }); len(stale) > 0 {
		t.Error("the file holds a RoleBinding named node-lb-proxy")
	}
	if bindings := find(objs, func(b *rbacv1.RoleBinding) bool { return boundToProxy(b.Subjects) }); len(bindings) > 0 {
		t.Errorf("RoleBindings grant the proxy namespaced rights: %v", bindings[0].Name)
	}
	bindings := find(objs, func(b *rbacv1.ClusterRoleBinding) bool { return boundToProxy(b.Subjects) })
	if len(bindings) != 1 || bindings[0].RoleRef.Kind != "ClusterRole" || bindings[0].RoleRef.Name != proxyAccount {
		t.Fatalf("the proxy account is bound by %d ClusterRoleBindings, want one to ClusterRole node-lb-proxy", len(bindings))
	}
	roles := find(objs, func(r *rbacv1.ClusterRole) bool { return r.Name == proxyAccount })
	if len(roles) != 1 || len(roles[0].Rules) == 0 {
		t.Fatal("ClusterRole node-lb-proxy is missing")
	}
	for _, rule := range roles[0].Rules {
		for _, verb := range rule.Verbs {
			if verb != "get" && verb != "list" && verb != "watch" {
				t.Errorf("the proxy may %s %v", verb, rule.Resources)
			}
		}
	}
}

// Invariant: the controller deletes only the named 0.2.0 leftovers.
func TestControllerDeletesOnlyNamedLeftovers(t *testing.T) {
	leftovers := []string{"leases", "roles", "rolebindings", "daemonsets", "serviceaccounts", "clusterroles", "clusterrolebindings"}
	objs := objects(t)
	check := func(kind, name string, rules []rbacv1.PolicyRule) {
		for _, rule := range rules {
			deletes := slices.Contains(rule.Verbs, "delete")
			named := slices.ContainsFunc(rule.Resources, func(r string) bool { return slices.Contains(leftovers, r) })
			if deletes && named && len(rule.ResourceNames) == 0 {
				t.Errorf("%s %s may delete any of %v", kind, name, rule.Resources)
			}
		}
	}
	for _, role := range find(objs, func(*rbacv1.Role) bool { return true }) {
		check("Role", role.Name, role.Rules)
	}
	for _, role := range find(objs, func(*rbacv1.ClusterRole) bool { return true }) {
		check("ClusterRole", role.Name, role.Rules)
	}
}

// Invariant: the forwarder writes only Leases in its own namespace and
// reads everything else, and a rollout surges so the node keeps reporting.
func TestForwarderWritesOnlyLeases(t *testing.T) {
	objs := objects(t)
	bound := func(subjects []rbacv1.Subject) bool {
		return slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool {
			return s.Kind == rbacv1.ServiceAccountKind && s.Name == forwarderAccount
		})
	}
	var rules []rbacv1.PolicyRule
	for _, binding := range find(objs, func(b *rbacv1.ClusterRoleBinding) bool { return bound(b.Subjects) }) {
		for _, role := range find(objs, func(r *rbacv1.ClusterRole) bool { return r.Name == binding.RoleRef.Name }) {
			for _, rule := range role.Rules {
				for _, verb := range rule.Verbs {
					if verb != "get" && verb != "list" && verb != "watch" {
						t.Errorf("the forwarder may %s %v cluster-wide", verb, rule.Resources)
					}
				}
			}
		}
	}
	for _, binding := range find(objs, func(b *rbacv1.RoleBinding) bool { return bound(b.Subjects) }) {
		for _, role := range find(objs, func(r *rbacv1.Role) bool { return r.Name == binding.RoleRef.Name && r.Namespace == binding.Namespace }) {
			rules = append(rules, role.Rules...)
		}
	}
	if len(rules) != 1 || !slices.Equal(rules[0].Resources, []string{"leases"}) ||
		!slices.Equal(rules[0].APIGroups, []string{"coordination.k8s.io"}) {
		t.Errorf("the forwarder's namespaced rules = %+v, want Lease writes only", rules)
	}

	daemonSets := find(objs, func(d *appsv1.DaemonSet) bool { return d.Name == forwarderAccount })
	if len(daemonSets) != 1 {
		t.Fatal("DaemonSet node-lb-forwarder is missing")
	}
	if rolling := daemonSets[0].Spec.UpdateStrategy.RollingUpdate; rolling == nil || rolling.MaxSurge == nil ||
		rolling.MaxSurge.IntValue() != 1 || rolling.MaxUnavailable == nil || rolling.MaxUnavailable.IntValue() != 0 {
		t.Errorf("forwarder rollout = %+v, want maxSurge 1 and maxUnavailable 0", daemonSets[0].Spec.UpdateStrategy)
	}
	container := daemonSets[0].Spec.Template.Spec.Containers[0]
	if !slices.ContainsFunc(container.Env, func(e corev1.EnvVar) bool {
		return e.Name == "POD_NAMESPACE" && e.ValueFrom != nil && e.ValueFrom.FieldRef != nil && e.ValueFrom.FieldRef.FieldPath == "metadata.namespace"
	}) {
		t.Error("the forwarder is not told its namespace")
	}
}

// The group Services select the proxy pods by a label the Go code names,
// and the pod's termination grace must outlast the drain and Caddy's own
// grace period.
func TestProxyDaemonSetMatchesTheCode(t *testing.T) {
	daemonSets := find(objects(t), func(d *appsv1.DaemonSet) bool { return d.Name == "node-lb-proxy" })
	if len(daemonSets) != 1 {
		t.Fatal("DaemonSet node-lb-proxy is missing")
	}
	pod := daemonSets[0].Spec.Template
	if got := pod.Labels[proxy.PodLabel]; got != proxy.PodLabelValue {
		t.Errorf("pod label %s = %q, want %q", proxy.PodLabel, got, proxy.PodLabelValue)
	}
	if pod.Spec.ServiceAccountName != proxyAccount {
		t.Errorf("service account = %q", pod.Spec.ServiceAccountName)
	}
	grace := 30 * time.Second
	if pod.Spec.TerminationGracePeriodSeconds != nil {
		grace = time.Duration(*pod.Spec.TerminationGracePeriodSeconds) * time.Second
	}
	if proxy.DrainDelay+caddyconfig.GracePeriod >= grace {
		t.Errorf("drain %s plus Caddy grace %s does not fit the termination grace %s", proxy.DrainDelay, caddyconfig.GracePeriod, grace)
	}
}
