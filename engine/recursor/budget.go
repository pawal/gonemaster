package recursor

import (
	"context"
	"sync/atomic"

	"codeberg.org/pawal/gonemaster/engine/nameserver"
	"codeberg.org/pawal/gonemaster/engine/packet"
)

// lookupBudget counts the queries of one top-level lookup and its nested lookups.
type lookupBudget struct {
	name string
	left atomic.Int64
}

type budgetKey struct{}

// withBudget gives ctx a query budget for name, unless ctx belongs to a lookup that has one.
func withBudget(ctx context.Context, name string) context.Context {
	if ctx == nil {
		return ctx
	}
	if _, ok := ctx.Value(budgetKey{}).(*lookupBudget); ok {
		return ctx
	}
	b := &lookupBudget{name: name}
	b.left.Store(nameserver.MaxLookupQueries)
	return context.WithValue(ctx, budgetKey{}, b)
}

// spendQuery takes one query from the budget of ctx and reports false when none is left.
func spendQuery(ctx context.Context) bool {
	if ctx == nil {
		return true
	}
	b, ok := ctx.Value(budgetKey{}).(*lookupBudget)
	if !ok {
		return true
	}
	if b.left.Add(-1) >= 0 {
		return true
	}
	nameserver.LimitReached(ctx, nameserver.BoundLookupQueries, b.name, nameserver.MaxLookupQueries, nameserver.MaxLookupQueries+1)
	return false
}

// budgetSpent reports whether a query of the lookup of ctx was refused for lack of budget.
func budgetSpent(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	b, ok := ctx.Value(budgetKey{}).(*lookupBudget)
	return ok && b.left.Load() < 0
}

// ask sends a walk query to q of set; a lazy nameserver spends the budget and marks set per address it queries.
func ask(ctx context.Context, set *nsSet, q queryer, name string, qtype string, qclass string) (packet.Packet, error) {
	if _, lazy := q.(lazyNameserver); !lazy {
		if !spendQuery(ctx) {
			return packet.Packet{}, nil
		}
		set.markAsked()
	}
	return q.QueryWithClass(ctx, name, qtype, qclass)
}
