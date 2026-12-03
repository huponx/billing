package store

import (
	"context"
	"math"
	"testing"

	billingv1 "github.com/huponx/protogen/go/billing/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
)

func TestAllocateAddsUpAndFollowsTheWeights(t *testing.T) {
	sum := func(xs []int64) (n int64) {
		for _, x := range xs {
			n += x
		}
		return
	}
	for _, c := range []struct {
		total int64
		w     []int64
		want  []int64
	}{
		{100, []int64{1, 1, 1}, []int64{34, 33, 33}},
		{100, []int64{50, 30, 20}, []int64{50, 30, 20}},
		{10, []int64{3, 0, 7}, []int64{3, 0, 7}},
		{1, []int64{1, 1}, []int64{1, 0}},
		{0, []int64{1, 2}, []int64{0, 0}},
		{5, nil, []int64{}},
		{5, []int64{0, 0}, []int64{0, 0}},
		{7, []int64{120_000, 120_000, 60_000}, []int64{3, 3, 1}},
	} {
		got := allocate(c.total, c.w)
		if len(got) != len(c.want) {
			t.Fatalf("allocate(%d, %v) = %v", c.total, c.w, got)
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("allocate(%d, %v) = %v, want %v", c.total, c.w, got, c.want)
				break
			}
		}
		if c.total > 0 && len(c.w) > 0 && sum(c.w) > 0 && sum(got) != c.total {
			t.Errorf("allocate(%d, %v) adds up to %d", c.total, c.w, sum(got))
		}
	}
	// large numbers do not overflow
	got := allocate(math.MaxInt64/2, []int64{math.MaxInt64 / 4, math.MaxInt64 / 4})
	if got[0]+got[1] != math.MaxInt64/2 {
		t.Errorf("large: %v", got)
	}
}

func item(name string, unit int64, qty int32, cat string) *billingv1.LineItem {
	return &billingv1.LineItem{Name: name, UnitAmountMinor: unit, Quantity: qty, FinanceCategoryId: cat}
}

func withItems(items ...*billingv1.LineItem) billOpt {
	return func(r *billingv1.CreateBillRequest) { r.Items, r.AmountMinor = items, 0 }
}

func (e *tenv) condo() []*billingv1.LineItem {
	return []*billingv1.LineItem{
		item("Water", 300_000, 0, e.cats["other"]),
		item("Parking", 60_000, 2, e.cats["electricity"]),
		item("Management", 580_000, 1, ""),
	}
}

func TestBillItemsTotalTheAmount(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 0, withItems(e.condo()...))
	if b.AmountMinor != 1_000_000 || b.ExpectedMinor != 1_000_000 || b.ItemCount != 3 || len(b.Items) != 3 {
		t.Fatalf("bill: %+v", b)
	}
	if p := b.Items[1]; p.UnitAmountMinor != 60_000 || p.Quantity != 2 || p.AmountMinor != 120_000 || b.Items[0].Quantity != 1 {
		t.Errorf("items: %+v", b.Items)
	}
	// a list carries the count, not the items
	for _, l := range e.list(e.member, "") {
		if l.Id == b.Id && (l.ItemCount != 3 || len(l.Items) != 0) {
			t.Errorf("listed: %+v", l)
		}
	}
	// the amount sent with items must agree
	req := &billingv1.CreateBillRequest{WorkspaceId: e.ws, IdempotencyKey: key(), Direction: DirectionPayable, Name: "x", Currency: vnd, DueOn: "2026-11-25",
		AmountMinor: 5, Items: e.condo()}
	_, err := e.st.CreateBill(ctx, e.member, req)
	e.wantReason(err, ReasonItemsTotalMismatch, "wrong total")
	req.AmountMinor, req.IdempotencyKey = 1_000_000, key()
	_, err = e.st.CreateBill(ctx, e.member, req)
	e.ok(err)

	bad := func(what, reason string, items ...*billingv1.LineItem) {
		t.Helper()
		req := &billingv1.CreateBillRequest{WorkspaceId: e.ws, IdempotencyKey: key(), Direction: DirectionPayable, Name: "x", Currency: vnd, DueOn: "2026-11-25", Items: items}
		_, err := e.st.CreateBill(ctx, e.member, req)
		e.wantReason(err, reason, what)
	}
	bad("no name", ReasonItemInvalid, item("", 1, 1, ""))
	bad("zero unit", ReasonItemInvalid, item("a", 0, 1, ""))
	bad("quantity over 1000", ReasonItemInvalid, item("a", 1, 1001, ""))
	bad("negative quantity", ReasonItemInvalid, item("a", 1, -1, ""))
	bad("overflow", ReasonItemInvalid, item("a", math.MaxInt64/2, 3, ""))
	bad("income category on a payable", ReasonCategoryKind, item("a", 1, 1, e.cats["salary"]))
	bad("archived category", ReasonCategoryArchived, item("a", 1, 1, e.cats["old"]))
	many := make([]*billingv1.LineItem, MaxItems+1)
	for i := range many {
		many[i] = item("a", 1, 1, "")
	}
	bad("too many", ReasonTooManyItems, many...)
}

func TestUpdateBillItemsFollowsTheTotalUntilMoneyMoves(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 0, withItems(e.condo()...))
	items := e.condo()
	items[0].UnitAmountMinor = 350_000 // the water bill came in higher
	r, err := e.st.UpdateBillItems(ctx, e.member, &billingv1.UpdateBillItemsRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: b.Version, IdempotencyKey: key(), Items: items})
	e.ok(err)
	if r.Bill.AmountMinor != 1_050_000 || r.Bill.Items[0].AmountMinor != 350_000 {
		t.Fatalf("after: %+v", r.Bill)
	}
	d := e.detail(e.member, b.Id)
	if len(d.Adjustments) != 1 || d.Adjustments[0].AdjustmentType != AdjCorrection || d.Adjustments[0].Origin != OriginUser ||
		d.Adjustments[0].Reason != "items_changed" || d.Adjustments[0].DeltaMinor != 50_000 {
		t.Errorf("adjustments: %+v", d.Adjustments)
	}
	// stale version, nobody else, no items
	_, err = e.st.UpdateBillItems(ctx, e.member, &billingv1.UpdateBillItemsRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: b.Version, IdempotencyKey: key(), Items: items})
	e.wantReason(err, ReasonStale, "stale")
	_, err = e.st.UpdateBillItems(ctx, e.other, &billingv1.UpdateBillItemsRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: r.Bill.Version, IdempotencyKey: key(), Items: items})
	e.wantReason(err, ReasonNotAllowed, "not writable")
	_, err = e.st.UpdateBillItems(ctx, e.member, &billingv1.UpdateBillItemsRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: r.Bill.Version, IdempotencyKey: key()})
	e.wantReason(err, ReasonInvalidField, "no items")

	// a payment locks the items
	e.mustPay(e.member, b.Id, 100_000)
	cur := e.get(e.member, b.Id)
	_, err = e.st.UpdateBillItems(ctx, e.member, &billingv1.UpdateBillItemsRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: cur.Version, IdempotencyKey: key(), Items: items})
	e.wantReason(err, ReasonBillHasPayments, "after a payment")
}

func TestItemsCanBeAddedToAnOldBillOnlyWhenTheyAgreeWithAdjustments(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	plain := e.bill(e.member, 500_000)
	r, err := e.st.UpdateBillItems(ctx, e.member, &billingv1.UpdateBillItemsRequest{WorkspaceId: e.ws, BillId: plain.Id, ExpectedVersion: plain.Version, IdempotencyKey: key(),
		Items: []*billingv1.LineItem{item("a", 200_000, 1, ""), item("b", 400_000, 1, "")}})
	e.ok(err)
	if r.Bill.AmountMinor != 600_000 {
		t.Errorf("an unadjusted bill takes the total: %+v", r.Bill)
	}
	adj := e.bill(e.member, 500_000)
	e.mustAdjust(e.member, e.get(e.member, adj.Id), fixedDiscount(50_000))
	cur := e.get(e.member, adj.Id)
	_, err = e.st.UpdateBillItems(ctx, e.member, &billingv1.UpdateBillItemsRequest{WorkspaceId: e.ws, BillId: adj.Id, ExpectedVersion: cur.Version, IdempotencyKey: key(),
		Items: []*billingv1.LineItem{item("a", 100, 1, "")}})
	e.wantReason(err, ReasonItemsTotalMismatch, "adjusted bill, other total")
	r, err = e.st.UpdateBillItems(ctx, e.member, &billingv1.UpdateBillItemsRequest{WorkspaceId: e.ws, BillId: adj.Id, ExpectedVersion: cur.Version, IdempotencyKey: key(),
		Items: []*billingv1.LineItem{item("a", 450_000, 1, "")}})
	e.ok(err)
	if r.Bill.AmountMinor != 450_000 || len(e.detail(e.member, adj.Id).Adjustments) != 1 {
		t.Errorf("adjusted bill keeps its discount: %+v", r.Bill)
	}
}

func TestTemplateItemsAreCopiedToEveryPeriod(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tp := e.createTemplate(e.member, func(r *billingv1.CreateTemplateRequest) { r.AmountMinor, r.Items = 0, e.condo() })
	if tp.AmountMinor != 1_000_000 || len(tp.Items) != 3 || tp.Items[1].AmountMinor != 120_000 {
		t.Fatalf("template: %+v", tp)
	}
	ps := e.periods(e.member, tp.Id)
	if len(ps) == 0 {
		t.Fatal("no period")
	}
	for _, p := range ps {
		g := e.get(e.member, p.Id)
		if g.AmountMinor != 1_000_000 || len(g.Items) != 3 || g.Items[1].AmountMinor != 120_000 || g.Items[1].Quantity != 2 {
			t.Errorf("period %s: %+v", p.PeriodOn, g)
		}
	}
	// the water of one period changes: that period only
	g := e.get(e.member, ps[0].Id)
	items := e.condo()
	items[0].UnitAmountMinor = 310_000
	_, err := e.st.UpdateBillItems(ctx, e.member, &billingv1.UpdateBillItemsRequest{WorkspaceId: e.ws, BillId: g.Id, ExpectedVersion: g.Version, IdempotencyKey: key(), Items: items})
	e.ok(err)
	if e.tpl(e.member, tp.Id).Items[0].AmountMinor != 300_000 {
		t.Error("the template changed")
	}
	// a template with no item still takes an amount, and one that has items refuses another amount
	_, err = e.update(e.member, tp, func(r *billingv1.UpdateTemplateRequest) { r.AmountMinor = 7 })
	e.wantReason(err, ReasonItemsTotalMismatch, "amount over items")
}

func TestRepriceReplacesTheItemsOfAnUntouchedPeriodEvenWhenTheTotalHolds(t *testing.T) {
	e := newEnv(t)
	tp := e.createTemplate(e.member, func(r *billingv1.CreateTemplateRequest) {
		r.AmountMinor, r.Items = 0, []*billingv1.LineItem{item("A", 100_000, 1, ""), item("B", 100_000, 1, "")}
	})
	swap := func(r *billingv1.UpdateTemplateRequest) {
		r.ReplaceItems, r.RepriceOpenInstances = true, true
		r.Items = []*billingv1.LineItem{item("A", 150_000, 1, ""), item("B", 50_000, 1, "")}
	}
	// a preview writes nothing
	pre, err := e.update(e.member, tp, func(r *billingv1.UpdateTemplateRequest) { swap(r); r.Preview = true })
	e.ok(err)
	if len(pre.Template.Items) != 2 || pre.Template.Items[0].UnitAmountMinor != 150_000 {
		t.Errorf("preview shows: %+v", pre.Template.Items)
	}
	if e.tpl(e.member, tp.Id).Items[0].UnitAmountMinor != 100_000 {
		t.Error("the preview wrote")
	}
	ps := e.periods(e.member, tp.Id)
	res, err := e.update(e.member, tp, swap)
	e.ok(err)
	applied := 0
	for _, r := range res.Reprice {
		if r.Applied {
			applied++
		}
	}
	if applied != len(ps) {
		t.Errorf("applied %d of %d: %+v", applied, len(ps), res.Reprice)
	}
	g := e.get(e.member, ps[0].Id)
	if g.AmountMinor != 200_000 || g.Items[0].UnitAmountMinor != 150_000 || g.Items[1].UnitAmountMinor != 50_000 {
		t.Errorf("period: %+v", g)
	}
}

// transactionOf is the Finance transaction a payment filed.
func (e *tenv) transactionOf(paymentID string) *financev1.Transaction {
	for _, tr := range e.fin.Transactions() {
		if tr.Source.GetId() == paymentID {
			return tr
		}
	}
	e.t.Fatalf("no transaction for payment %s", paymentID)
	return nil
}

func TestPaymentOfABillWithItemsIsOneTransactionWithSplits(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 0, withItems(
		item("Water", 300_000, 1, e.cats["other"]),
		item("Parking", 60_000, 2, e.cats["electricity"]),
		item("Management", 280_000, 1, e.cats["other"]),
		item("Misc", 300_000, 1, ""),
	))
	// 1,000,000 in all; pay 500,000 in cash: shares 150k, 60k, 140k, 150k; "other" twice and a bill with no category
	tr := e.transactionOf(e.mustPay(e.member, b.Id, 500_000, viaAccount(e.acct)).Payment.Id)
	if len(tr.Splits) < 2 {
		t.Fatalf("splits: %+v", tr.Splits)
	}
	var sum int64
	seen := map[string]bool{}
	for _, s := range tr.Splits {
		if s.AmountMinor <= 0 || seen[s.CategoryId] {
			t.Errorf("split: %+v", s)
		}
		seen[s.CategoryId] = true
		sum += s.AmountMinor
	}
	if sum != 500_000 {
		t.Errorf("the splits add up to %d", sum)
	}
	// "other": water 150k + management 140k + the item with no category (the default is "other") 150k = 440k; parking 60k
	for _, s := range tr.Splits {
		switch s.CategoryId {
		case e.cats["other"]:
			if s.AmountMinor != 440_000 {
				t.Errorf("other: %d", s.AmountMinor)
			}
		case e.cats["electricity"]:
			if s.AmountMinor != 60_000 {
				t.Errorf("parking: %d", s.AmountMinor)
			}
		}
	}
	// a payment with a discount: the splits follow the cash
	b2 := e.bill(e.member, 0, withItems(item("A", 600_000, 1, e.cats["other"]), item("B", 400_000, 1, e.cats["electricity"])))
	tr = e.transactionOf(e.mustPay(e.member, b2.Id, 900_000, viaAccount(e.acct), discountFixed(100_000)).Payment.Id)
	var cash int64
	for _, s := range tr.Splits {
		cash += s.AmountMinor
	}
	if tr.AmountMinor != 900_000 || cash != 900_000 {
		t.Errorf("cash %d, splits %d", tr.AmountMinor, cash)
	}
}

func TestPaymentRetryGivesTheSameSplits(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 0, withItems(item("A", 333_333, 1, e.cats["other"]), item("B", 666_667, 1, e.cats["electricity"])))
	same := key()
	r1 := e.mustPay(e.member, b.Id, 100_001, viaAccount(e.acct), withKey(same))
	first := e.transactionOf(r1.Payment.Id)
	r2 := e.mustPay(e.member, b.Id, 100_001, viaAccount(e.acct), withKey(same))
	if !r2.Replayed || r2.Payment.Id != r1.Payment.Id || len(e.fin.Transactions()) != 1 {
		t.Errorf("replay: %+v", r2)
	}
	if len(first.Splits) != 2 || first.Splits[0].AmountMinor+first.Splits[1].AmountMinor != 100_001 {
		t.Errorf("splits: %+v", first.Splits)
	}
}

func TestReportByCategorySplitsABillByItsItemsAndStaysEqualToTheTotals(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	plain := e.bill(e.member, 400_000, inCategory(e.cats["electricity"]), withDue("2026-11-20"))
	b := e.bill(e.member, 0, withDue("2026-11-21"), withItems(item("Water", 300_000, 1, e.cats["other"]), item("Parking", 100_000, 1, e.cats["electricity"])))
	e.mustAdjust(e.member, e.get(e.member, plain.Id), fixedDiscount(0+10_000))
	e.mustPay(e.member, b.Id, 200_000)
	rp, err := e.st.GetReport(ctx, e.owner, &billingv1.GetReportRequest{WorkspaceId: e.ws, Month: "2026-11"})
	e.ok(err)
	var total, paid int64
	got := map[string][2]int64{}
	for _, c := range rp.ByCategory {
		total += c.TotalMinor
		paid += c.PaidMinor
		got[c.FinanceCategoryId] = [2]int64{c.TotalMinor, c.PaidMinor}
	}
	if total != rp.Payable[0].TotalMinor || paid != rp.Payable[0].PaidMinor {
		t.Errorf("categories add up to %d/%d, the side to %+v", total, paid, rp.Payable[0])
	}
	// electricity: the plain bill (390k net) + parking 100k; other: water 300k with 150k paid
	if got[e.cats["electricity"]] != [2]int64{490_000, 50_000} || got[e.cats["other"]] != [2]int64{300_000, 150_000} {
		t.Errorf("by category: %+v", got)
	}
}
