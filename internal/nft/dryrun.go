package nft

import (
	"context"
	"sort"
	"sync"

	"github.com/go-logr/logr"
	"sigs.k8s.io/knftables"

	"github.com/dvjn/node-lb/internal/domain"
)

// DryRun logs rules rendered through an in-memory nftables backend.
type DryRun struct {
	log logr.Logger

	mutex  sync.Mutex
	fake   *knftables.Fake
	syncer *Syncer
}

var _ Interface = &DryRun{}

func NewDryRun(log logr.Logger) *DryRun {
	fake := knftables.NewFake("", "")
	return &DryRun{
		log:    log,
		fake:   fake,
		syncer: NewWithBackend(fake, fakeTableLister{fake}),
	}
}

func (d *DryRun) Sync(ctx context.Context, bindings []domain.Binding) error {
	d.mutex.Lock()
	defer d.mutex.Unlock()

	if err := d.syncer.Sync(ctx, bindings); err != nil {
		return err
	}
	d.log.Info("dry-run ruleset", "nftables", "\n"+d.fake.Dump())
	return nil
}

type fakeTableLister struct {
	fake *knftables.Fake
}

func (l fakeTableLister) ListInetTables(_ context.Context) ([]InetTable, error) {
	l.fake.RLock()
	defer l.fake.RUnlock()

	var tables []InetTable
	for name, table := range l.fake.Tables[knftables.InetFamily] {
		comment := ""
		if table.Comment != nil {
			comment = *table.Comment
		}
		tables = append(tables, InetTable{Name: name, Comment: comment})
	}
	sort.Slice(tables, func(i, j int) bool { return tables[i].Name < tables[j].Name })
	return tables, nil
}
