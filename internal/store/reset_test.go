package store

import (
	"context"
	"testing"
)

var billingTables = []string{"billing_bills", "billing_bill_items", "billing_payments", "billing_adjustments", "billing_templates",
	"billing_audit", "billing_idempotency_keys"}

func (e *tenv) billingRows(table, ws string) int {
	e.t.Helper()
	if table == "billing_bill_items" {
		return e.count(`SELECT count(*) FROM billing_bill_items i JOIN billing_bills b ON b.id = i.bill_id WHERE b.workspace_id = $1`, ws)
	}
	return e.count(`SELECT count(*) FROM `+table+` WHERE workspace_id = $1`, ws)
}

// fill gives the workspace of the actor a paid and adjusted bill and a recurring template.
func (e *tenv) fill(a Actor) {
	e.t.Helper()
	paid := e.bill(a, 100_000)
	e.mustPay(a, paid.Id, 40_000)
	adj := e.bill(a, 200_000)
	e.mustAdjust(a, adj, setAmount("correction", 150_000))
	e.createTemplate(a, nil)
}

func TestResetWorkspace(t *testing.T) {
	e := newEnv(t)
	e2 := newEnv(t)
	e.fill(e.owner)
	e2.fill(e2.owner)
	for _, tb := range billingTables {
		if tb != "billing_bill_items" && e.billingRows(tb, e.ws) == 0 {
			t.Fatalf("seed left %s empty", tb)
		}
	}
	cursor := e.count(`SELECT count(*) FROM billing_finance_cursor`)
	kept := map[string]int{}
	for _, tb := range billingTables {
		kept[tb] = e2.billingRows(tb, e2.ws)
	}

	for i := 0; i < 2; i++ { // the second run is a no-op that still succeeds
		e.ok(e.st.ResetWorkspace(context.Background(), e.ws))
	}
	for _, tb := range billingTables {
		if n := e.billingRows(tb, e.ws); n != 0 {
			t.Errorf("%s: %d rows left", tb, n)
		}
		if n := e2.billingRows(tb, e2.ws); n != kept[tb] {
			t.Errorf("%s of another workspace: %d rows, want %d", tb, n, kept[tb])
		}
	}
	if n := e.count(`SELECT count(*) FROM billing_finance_cursor`); n != cursor {
		t.Errorf("the finance cursor is global: %d rows, want %d", n, cursor)
	}
	// the workspace works again
	e.bill(e.owner, 10_000)
}
