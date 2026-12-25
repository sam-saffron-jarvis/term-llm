package sessioncost

import (
	"context"
	"log"

	"github.com/term-llm/term-llm/internal/session"
)

// ForStats supplies both the headline and the model rows from one snapshot.
// If the tree is unavailable, retain the session's own data as a lower bound.
func ForStats(ctx context.Context, store session.Store, meta *session.Session) (Report, []session.ModelUsage, error) {
	tree, _, err := session.UsageTree(ctx, store, meta.ID, false)
	if err != nil {
		log.Printf("[serve] session cost unavailable for %s: %v", meta.ID, err)
	}
	for i := range tree {
		root := &tree[i]
		if root.ID != meta.ID {
			continue
		}
		for j, entry := range root.Usage {
			root.Usage[j].Billing = RowBilling(root.Provider, root.Model, entry)
		}
		return rollupTree(meta.ID, tree, false), root.Usage, nil
	}
	entries, err := store.ListModelUsage(ctx, meta.ID)
	if err != nil {
		return Report{}, nil, err
	}
	for i, entry := range entries {
		entries[i].Billing = RowBilling(meta.Provider, meta.Model, entry)
	}
	r := rollupTree(meta.ID, []session.UsageTreeSession{{ID: meta.ID, Usage: entries}}, false)
	r.Total.APIValue.Partial, r.Total.Spend.Partial, r.Total.Effective.Partial = true, true, true
	return r, entries, nil
}
