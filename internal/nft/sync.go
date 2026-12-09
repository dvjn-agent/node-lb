// Package nft renders and synchronizes nftables bindings.
package nft

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"os/exec"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/knftables"

	"github.com/dvjn/node-lb/internal/domain"
)

const (
	// TableNamePrefix marks candidate tables for garbage collection.
	TableNamePrefix = "node-lb-"

	preroutingChain  = "prerouting"
	postroutingChain = "postrouting"
)

type Interface interface {
	Sync(ctx context.Context, bindings []domain.Binding) error
}

type InetTable struct {
	Name    string
	Comment string
}

type TableLister interface {
	ListInetTables(ctx context.Context) ([]InetTable, error)
}

type Syncer struct {
	runner knftables.Interface
	lister TableLister
}

var _ Interface = &Syncer{}

func New() (*Syncer, error) {
	runner, err := knftables.New("", "")
	if err != nil {
		return nil, err
	}
	return &Syncer{runner: runner, lister: execTableLister{}}, nil
}

func NewWithBackend(runner knftables.Interface, lister TableLister) *Syncer {
	return &Syncer{runner: runner, lister: lister}
}

// TableName returns a bounded per-Service table name.
func TableName(service types.NamespacedName) string {
	sum := sha256.Sum256([]byte(service.String()))
	return TableNamePrefix + hex.EncodeToString(sum[:])[:12]
}

// Sync replaces desired Service tables, then removes stale owned tables.
func (s *Syncer) Sync(ctx context.Context, bindings []domain.Binding) error {
	byService := map[types.NamespacedName][]domain.Binding{}
	for _, binding := range bindings {
		byService[binding.Service] = append(byService[binding.Service], binding)
	}

	services := make([]types.NamespacedName, 0, len(byService))
	for service := range byService {
		services = append(services, service)
	}
	sort.Slice(services, func(i, j int) bool { return services[i].String() < services[j].String() })

	desiredTables := map[string]bool{}
	for _, service := range services {
		table := TableName(service)
		desiredTables[table] = true
		if err := s.syncServiceTable(ctx, table, service, byService[service]); err != nil {
			return fmt.Errorf("syncing table %s for %s: %w", table, service, err)
		}
	}

	return s.collectStaleTables(ctx, desiredTables)
}

func (s *Syncer) syncServiceTable(ctx context.Context, table string, service types.NamespacedName, bindings []domain.Binding) error {
	sort.Slice(bindings, func(i, j int) bool { return bindings[i].Key.Less(bindings[j].Key) })

	// Flush recreates table metadata, including the ownership comment.
	tableObject := knftables.Table{
		Family:  knftables.InetFamily,
		Name:    table,
		Comment: knftables.PtrTo(service.String()),
	}
	tx := s.runner.NewTransaction()
	tx.Add(&tableObject)
	tx.Flush(&tableObject)

	tx.Add(&knftables.Chain{
		Family:   knftables.InetFamily,
		Table:    table,
		Name:     preroutingChain,
		Type:     knftables.PtrTo(knftables.NATType),
		Hook:     knftables.PtrTo(knftables.PreroutingHook),
		Priority: knftables.PtrTo(knftables.DNATPriority),
	})

	var masqueradeRules []string
	for _, binding := range bindings {
		if rule := dnatRule(binding); rule != "" {
			tx.Add(&knftables.Rule{
				Family: knftables.InetFamily,
				Table:  table,
				Chain:  preroutingChain,
				Rule:   rule,
			})
		}
		masqueradeRules = append(masqueradeRules, masqueradeRulesFor(binding)...)
	}

	// Local policy never receives a source-rewriting chain.
	if len(masqueradeRules) > 0 {
		tx.Add(&knftables.Chain{
			Family:   knftables.InetFamily,
			Table:    table,
			Name:     postroutingChain,
			Type:     knftables.PtrTo(knftables.NATType),
			Hook:     knftables.PtrTo(knftables.PostroutingHook),
			Priority: knftables.PtrTo(knftables.SNATPriority),
		})
		for _, rule := range masqueradeRules {
			tx.Add(&knftables.Rule{
				Family: knftables.InetFamily,
				Table:  table,
				Chain:  postroutingChain,
				Rule:   rule,
			})
		}
	}

	return s.runner.Run(ctx, tx)
}

// collectStaleTables deletes only tables with a valid ownership identity.
func (s *Syncer) collectStaleTables(ctx context.Context, desiredTables map[string]bool) error {
	existing, err := s.lister.ListInetTables(ctx)
	if err != nil {
		return fmt.Errorf("listing inet tables: %w", err)
	}
	sort.Slice(existing, func(i, j int) bool { return existing[i].Name < existing[j].Name })

	for _, table := range existing {
		if !strings.HasPrefix(table.Name, TableNamePrefix) || desiredTables[table.Name] {
			continue
		}
		if !isOurTable(table) {
			continue
		}
		tx := s.runner.NewTransaction()
		tx.Delete(&knftables.Table{Family: knftables.InetFamily, Name: table.Name})
		if err := s.runner.Run(ctx, tx); err != nil {
			return fmt.Errorf("deleting stale table %s: %w", table.Name, err)
		}
	}
	return nil
}

// isOurTable validates both the Service comment and its derived table name.
func isOurTable(table InetTable) bool {
	namespace, name, found := strings.Cut(table.Comment, "/")
	if !found || namespace == "" || name == "" || strings.Contains(name, "/") {
		return false
	}
	return table.Name == TableName(types.NamespacedName{Namespace: namespace, Name: name})
}

func dnatRule(binding domain.Binding) string {
	family := addressFamily(binding.Key.Addr)
	backends := familyBackends(binding, binding.Key.Addr.Is6())
	if len(backends) == 0 {
		return ""
	}

	match := fmt.Sprintf("%s daddr %s %s dport %d",
		family, localAddress(binding), protocolName(binding.Key), binding.Key.Port)

	if len(backends) == 1 {
		return fmt.Sprintf("%s dnat %s to %s", match, family, hostPort(backends[0].Addr, backends[0].Port))
	}

	elements := make([]string, len(backends))
	for i, backend := range backends {
		elements[i] = fmt.Sprintf("%d : %s . %d", i, backend.Addr, backend.Port)
	}
	return fmt.Sprintf("%s dnat %s addr . port to numgen random mod %d map { %s }",
		match, family, len(backends), strings.Join(elements, ", "))
}

// masqueradeRulesFor limits rewriting to connections DNATed by this binding.
func masqueradeRulesFor(binding domain.Binding) []string {
	keyFamily := addressFamily(binding.Key.Addr)
	var rules []string
	for _, backend := range familyBackends(binding, binding.Key.Addr.Is6()) {
		if !backend.Masquerade {
			continue
		}
		rules = append(rules, fmt.Sprintf(
			"%s daddr %s %s dport %d ct original %s daddr %s ct original proto-dst %d masquerade",
			keyFamily, backend.Addr, protocolName(binding.Key), backend.Port,
			keyFamily, localAddress(binding), binding.Key.Port))
	}
	return rules
}

// localAddress falls back to the advertised address for untranslated bindings.
func localAddress(binding domain.Binding) netip.Addr {
	if binding.Local.IsValid() {
		return binding.Local
	}
	return binding.Key.Addr
}

func familyBackends(binding domain.Binding, wantV6 bool) []domain.Backend {
	var matched []domain.Backend
	for _, backend := range binding.Backends {
		if backend.Addr.Is6() == wantV6 {
			matched = append(matched, backend)
		}
	}
	return matched
}

func addressFamily(addr netip.Addr) string {
	if addr.Is6() {
		return "ip6"
	}
	return "ip"
}

func protocolName(key domain.PortKey) string {
	return strings.ToLower(string(key.Proto))
}

func hostPort(addr netip.Addr, port int32) string {
	return netip.AddrPortFrom(addr, uint16(port)).String()
}

// execTableLister shells out because knftables cannot enumerate tables.
type execTableLister struct{}

func (execTableLister) ListInetTables(ctx context.Context) ([]InetTable, error) {
	names, err := listInetTableNames(ctx)
	if err != nil {
		return nil, err
	}

	var tables []InetTable
	for _, name := range names {
		table := InetTable{Name: name}
		// Fetch comments only for garbage-collection candidates.
		if strings.HasPrefix(name, TableNamePrefix) {
			comment, err := inetTableComment(ctx, name)
			if err != nil {
				return nil, err
			}
			table.Comment = comment
		}
		tables = append(tables, table)
	}
	return tables, nil
}

func listInetTableNames(ctx context.Context) ([]string, error) {
	output, err := exec.CommandContext(ctx, "nft", "--json", "list", "tables", "inet").Output()
	if err != nil {
		return nil, fmt.Errorf("nft list tables inet: %w", err)
	}

	var parsed struct {
		Nftables []struct {
			Table *struct {
				Name string `json:"name"`
			} `json:"table"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(output, &parsed); err != nil {
		return nil, fmt.Errorf("parsing nft table list: %w", err)
	}

	var names []string
	for _, entry := range parsed.Nftables {
		if entry.Table != nil {
			names = append(names, entry.Table.Name)
		}
	}
	return names, nil
}

// inetTableComment uses the detail command omitted by table listings.
func inetTableComment(ctx context.Context, name string) (string, error) {
	output, err := exec.CommandContext(ctx, "nft", "--json", "list", "table", "inet", name).Output()
	if err != nil {
		return "", fmt.Errorf("nft list table inet %s: %w", name, err)
	}

	var parsed struct {
		Nftables []struct {
			Table *struct {
				Name    string `json:"name"`
				Comment string `json:"comment"`
			} `json:"table"`
		} `json:"nftables"`
	}
	if err := json.Unmarshal(output, &parsed); err != nil {
		return "", fmt.Errorf("parsing nft table %s: %w", name, err)
	}

	for _, entry := range parsed.Nftables {
		if entry.Table != nil && entry.Table.Name == name {
			return entry.Table.Comment, nil
		}
	}
	return "", nil
}
