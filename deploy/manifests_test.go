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
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	"github.com/dvjn/node-lb/internal/proxy"
	"github.com/dvjn/node-lb/internal/proxy/caddyconfig"
)

const proxyAccount = "node-lb-proxy"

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
	for _, role := range find(objects(t), func(*rbacv1.Role) bool { return true }) {
		for _, rule := range role.Rules {
			deletes := slices.Contains(rule.Verbs, "delete")
			leftovers := slices.ContainsFunc(rule.Resources, func(r string) bool { return r == "leases" || r == "roles" || r == "rolebindings" })
			if deletes && leftovers && len(rule.ResourceNames) == 0 {
				t.Errorf("Role %s may delete any of %v", role.Name, rule.Resources)
			}
		}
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
