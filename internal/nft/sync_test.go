package nft

import (
	"context"
	"net/netip"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/knftables"

	"github.com/dvjn/node-lb/internal/domain"
)

var webService = types.NamespacedName{Namespace: "default", Name: "web"}

func newFakeSyncer() (*Syncer, *knftables.Fake) {
	fake := knftables.NewFake("", "")
	return NewWithBackend(fake, fakeTableLister{fake}), fake
}

func mustAddr(t *testing.T, raw string) netip.Addr {
	t.Helper()
	addr, err := netip.ParseAddr(raw)
	if err != nil {
		t.Fatalf("parsing %q: %v", raw, err)
	}
	return addr
}

func binding(t *testing.T, addr string, port int32, backends ...domain.Backend) domain.Binding {
	t.Helper()
	return domain.Binding{
		Key:      domain.PortKey{Addr: mustAddr(t, addr), Proto: corev1.ProtocolTCP, Port: port},
		Node:     "node-a",
		Service:  webService,
		Backends: backends,
	}
}

func chainRules(t *testing.T, fake *knftables.Fake, table, chain string) []string {
	t.Helper()
	fake.RLock()
	defer fake.RUnlock()
	fakeTable := fake.Tables[knftables.InetFamily][table]
	if fakeTable == nil {
		t.Fatalf("table %q does not exist", table)
	}
	fakeChain := fakeTable.Chains[chain]
	if fakeChain == nil {
		return nil
	}
	var rules []string
	for _, rule := range fakeChain.Rules {
		rules = append(rules, rule.Rule)
	}
	return rules
}

func inetTables(fake *knftables.Fake) map[string]bool {
	fake.RLock()
	defer fake.RUnlock()
	tables := map[string]bool{}
	for name := range fake.Tables[knftables.InetFamily] {
		tables[name] = true
	}
	return tables
}

func TestSingleBackendV4(t *testing.T) {
	syncer, fake := newFakeSyncer()
	bindings := []domain.Binding{binding(t, "203.0.113.141", 443,
		domain.Backend{Addr: mustAddr(t, "10.0.0.5"), Port: 8443, Node: "node-a"},
	)}
	if err := syncer.Sync(context.Background(), bindings); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	table := TableName(webService)
	want := []string{"ip daddr 203.0.113.141 tcp dport 443 dnat ip to 10.0.0.5:8443"}
	if got := chainRules(t, fake, table, preroutingChain); !reflect.DeepEqual(got, want) {
		t.Fatalf("prerouting rules = %v, want %v", got, want)
	}
	if got := chainRules(t, fake, table, postroutingChain); got != nil {
		t.Fatalf("postrouting rules = %v, want none", got)
	}

	fake.RLock()
	comment := fake.Tables[knftables.InetFamily][table].Comment
	fake.RUnlock()
	if comment == nil || *comment != "default/web" {
		t.Fatalf("table comment = %v, want default/web", comment)
	}
}

func TestMultiBackendUsesNumgenMap(t *testing.T) {
	syncer, fake := newFakeSyncer()
	bindings := []domain.Binding{binding(t, "203.0.113.141", 443,
		domain.Backend{Addr: mustAddr(t, "10.0.0.5"), Port: 8443, Node: "node-a"},
		domain.Backend{Addr: mustAddr(t, "10.0.0.6"), Port: 8443, Node: "node-b"},
	)}
	if err := syncer.Sync(context.Background(), bindings); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	want := []string{
		"ip daddr 203.0.113.141 tcp dport 443 dnat ip addr . port to " +
			"numgen random mod 2 map { 0 : 10.0.0.5 . 8443, 1 : 10.0.0.6 . 8443 }",
	}
	if got := chainRules(t, fake, TableName(webService), preroutingChain); !reflect.DeepEqual(got, want) {
		t.Fatalf("prerouting rules = %v, want %v", got, want)
	}
}

func TestDualStackKeysShareOneTable(t *testing.T) {
	syncer, fake := newFakeSyncer()
	bindings := []domain.Binding{
		binding(t, "203.0.113.141", 443,
			domain.Backend{Addr: mustAddr(t, "10.0.0.5"), Port: 8443, Node: "node-a"},
			domain.Backend{Addr: mustAddr(t, "2001:db8::5"), Port: 8443, Node: "node-a"},
		),
		binding(t, "2001:db8::141", 443,
			domain.Backend{Addr: mustAddr(t, "10.0.0.5"), Port: 8443, Node: "node-a"},
			domain.Backend{Addr: mustAddr(t, "2001:db8::5"), Port: 8443, Node: "node-a"},
		),
	}
	if err := syncer.Sync(context.Background(), bindings); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	if tables := inetTables(fake); len(tables) != 1 {
		t.Fatalf("tables = %v, want exactly one", tables)
	}
	want := []string{
		"ip daddr 203.0.113.141 tcp dport 443 dnat ip to 10.0.0.5:8443",
		"ip6 daddr 2001:db8::141 tcp dport 443 dnat ip6 to [2001:db8::5]:8443",
	}
	if got := chainRules(t, fake, TableName(webService), preroutingChain); !reflect.DeepEqual(got, want) {
		t.Fatalf("prerouting rules = %v, want %v", got, want)
	}
}

func TestMasqueradeOnlyForMarkedBackends(t *testing.T) {
	syncer, fake := newFakeSyncer()
	bindings := []domain.Binding{binding(t, "203.0.113.141", 443,
		domain.Backend{Addr: mustAddr(t, "10.0.0.5"), Port: 8443, Node: "node-a"},
		domain.Backend{Addr: mustAddr(t, "10.0.0.6"), Port: 8443, Node: "node-b", Masquerade: true},
	)}
	if err := syncer.Sync(context.Background(), bindings); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	want := []string{
		"ip daddr 10.0.0.6 tcp dport 8443 " +
			"ct original ip daddr 203.0.113.141 ct original proto-dst 443 masquerade",
	}
	if got := chainRules(t, fake, TableName(webService), postroutingChain); !reflect.DeepEqual(got, want) {
		t.Fatalf("postrouting rules = %v, want %v", got, want)
	}
}

func TestGarbageCollectionRemovesOnlyStaleOwnedTables(t *testing.T) {
	syncer, fake := newFakeSyncer()

	setup := fake.NewTransaction()
	staleService := types.NamespacedName{Namespace: "old", Name: "service"}
	setup.Add(&knftables.Table{Family: knftables.InetFamily, Name: TableName(staleService),
		Comment: knftables.PtrTo(staleService.String())})
	setup.Add(&knftables.Table{Family: knftables.InetFamily, Name: "node-lb-foreign00000"})
	setup.Add(&knftables.Table{Family: knftables.InetFamily, Name: "filter"})
	if err := fake.Run(context.Background(), setup); err != nil {
		t.Fatalf("seeding tables: %v", err)
	}

	bindings := []domain.Binding{binding(t, "203.0.113.141", 443,
		domain.Backend{Addr: mustAddr(t, "10.0.0.5"), Port: 8443, Node: "node-a"},
	)}
	if err := syncer.Sync(context.Background(), bindings); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	want := map[string]bool{TableName(webService): true, "node-lb-foreign00000": true, "filter": true}
	if got := inetTables(fake); !reflect.DeepEqual(got, want) {
		t.Fatalf("tables after sync = %v, want %v", got, want)
	}
}

func TestSyncIsIdempotent(t *testing.T) {
	syncer, fake := newFakeSyncer()
	bindings := []domain.Binding{binding(t, "203.0.113.141", 443,
		domain.Backend{Addr: mustAddr(t, "10.0.0.5"), Port: 8443, Node: "node-a"},
		domain.Backend{Addr: mustAddr(t, "10.0.0.6"), Port: 8443, Node: "node-b", Masquerade: true},
	)}

	if err := syncer.Sync(context.Background(), bindings); err != nil {
		t.Fatalf("first Sync: %v", err)
	}
	first := fake.Dump()
	if err := syncer.Sync(context.Background(), bindings); err != nil {
		t.Fatalf("second Sync: %v", err)
	}
	if second := fake.Dump(); second != first {
		t.Fatalf("second sync changed state:\nfirst:\n%s\nsecond:\n%s", first, second)
	}
}

func TestTableWithMismatchedCommentSurvivesCollection(t *testing.T) {
	syncer, fake := newFakeSyncer()

	const forgedTable = "node-lb-forged000000"
	setup := fake.NewTransaction()
	setup.Add(&knftables.Table{Family: knftables.InetFamily, Name: forgedTable,
		Comment: knftables.PtrTo("old/service")})
	if err := fake.Run(context.Background(), setup); err != nil {
		t.Fatalf("seeding tables: %v", err)
	}

	if err := syncer.Sync(context.Background(), nil); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	if got := inetTables(fake); !got[forgedTable] {
		t.Fatalf("tables after sync = %v, want %s to survive", got, forgedTable)
	}
}

func TestTableNamedForItsCommentIsCollected(t *testing.T) {
	syncer, fake := newFakeSyncer()

	stale := types.NamespacedName{Namespace: "old", Name: "service"}
	setup := fake.NewTransaction()
	setup.Add(&knftables.Table{Family: knftables.InetFamily, Name: TableName(stale),
		Comment: knftables.PtrTo(stale.String())})
	if err := fake.Run(context.Background(), setup); err != nil {
		t.Fatalf("seeding tables: %v", err)
	}

	if err := syncer.Sync(context.Background(), nil); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	if got := inetTables(fake); got[TableName(stale)] {
		t.Fatalf("tables after sync = %v, want %s collected", got, TableName(stale))
	}
}

func TestTranslatedBindingMatchesLocalAddress(t *testing.T) {
	syncer, fake := newFakeSyncer()
	translated := binding(t, "203.0.113.141", 443,
		domain.Backend{Addr: mustAddr(t, "10.244.1.5"), Port: 8443, Node: "node-b", Masquerade: true},
	)
	translated.Local = mustAddr(t, "10.0.0.23")
	if err := syncer.Sync(context.Background(), []domain.Binding{translated}); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	table := TableName(webService)
	wantDNAT := []string{"ip daddr 10.0.0.23 tcp dport 443 dnat ip to 10.244.1.5:8443"}
	if got := chainRules(t, fake, table, preroutingChain); !reflect.DeepEqual(got, wantDNAT) {
		t.Fatalf("prerouting rules = %v, want %v", got, wantDNAT)
	}
	wantMasquerade := []string{"ip daddr 10.244.1.5 tcp dport 8443 ct original ip daddr 10.0.0.23 ct original proto-dst 443 masquerade"}
	if got := chainRules(t, fake, table, postroutingChain); !reflect.DeepEqual(got, wantMasquerade) {
		t.Fatalf("postrouting rules = %v, want %v", got, wantMasquerade)
	}
}
