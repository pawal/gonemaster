package recursor

import (
	"slices"
	"testing"
	"testing/synctest"

	"codeberg.org/pawal/gonemaster/engine/internal/dnstest"
	"codeberg.org/pawal/gonemaster/engine/internal/testhelpers"
	"codeberg.org/pawal/gonemaster/engine/nameserver"
)

func TestSpendQueryRefusesPastTheBound(t *testing.T) {
	ctx, _, log := testhelpers.Context(t)
	ctx = withBudget(ctx, "example")

	for i := range nameserver.MaxLookupQueries {
		if !spendQuery(ctx) {
			t.Fatalf("query %d refused, bound is %d", i+1, nameserver.MaxLookupQueries)
		}
	}
	if budgetSpent(ctx) {
		t.Fatalf("budget spent before a query was refused")
	}
	for range 2 {
		if spendQuery(ctx) {
			t.Fatalf("query past the bound allowed")
		}
	}
	if !budgetSpent(ctx) {
		t.Fatalf("budget not spent after a refused query")
	}
	if n := dnstest.CountTag(log.Entries(), "LIMIT_REACHED"); n != 1 {
		t.Fatalf("got %d LIMIT_REACHED entries, want 1", n)
	}
	entry := dnstest.RequireEntryByTag(t, log.Entries(), "LIMIT_REACHED")
	if got := dnstest.RequireStringArg(t, entry, "bound"); got != "queries_per_lookup" {
		t.Fatalf("bound = %q, want queries_per_lookup", got)
	}
	if got := dnstest.RequireStringArg(t, entry, "domain"); got != "example" {
		t.Fatalf("domain = %q, want example", got)
	}
}

func TestWithBudgetKeepsTheBudgetOfTheOuterLookup(t *testing.T) {
	ctx, _, _ := testhelpers.Context(t)
	outer := withBudget(ctx, "outer.example")
	inner := withBudget(outer, "inner.example")

	for range nameserver.MaxLookupQueries {
		spendQuery(inner)
	}
	if spendQuery(outer) {
		t.Fatalf("outer lookup has budget left after the nested lookup spent it")
	}
	if budgetSpent(ctx) || !spendQuery(ctx) {
		t.Fatalf("a context without a lookup has a budget")
	}
}

func TestLookupBudgetEndsExponentialNesting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := runWorld(t, nestingWorld)
		var bounds []string
		for _, e := range log.Entries() {
			if e.Tag == "LIMIT_REACHED" {
				bounds = append(bounds, dnstest.RequireStringArg(t, e, "bound"))
			}
		}
		if !slices.Contains(bounds, "queries_per_lookup") {
			t.Fatalf("LIMIT_REACHED bounds = %v, want queries_per_lookup", bounds)
		}
	})
}
