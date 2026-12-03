package store

import (
	"context"
	"testing"

	billingv1 "github.com/huponx/protogen/go/billing/v1"
)

func TestOverviewAndReportKeepCurrenciesAndDirectionsApart(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	elec := e.bill(e.member, 1_000_000, inCategory(e.cats["electricity"]), withDue("2026-11-10")) // overdue
	e.mustPay(e.member, elec.Id, 400_000)
	e.bill(e.member, 500_000, withDue("2026-11-28"))                  // no category
	e.bill(e.member, 20_00, inCurrency("USD"), withDue("2026-11-20")) // USD
	rec := e.bill(e.owner, 700_000, receivable(), inCategory(e.cats["salary"]), withDue("2026-11-30"))
	e.mustPay(e.owner, rec.Id, 200_000)
	e.bill(e.member, 999, personal(), withDue("2026-11-12")) // only its owner
	gone := e.bill(e.member, 111_111, withDue("2026-11-14"))
	_, err := e.st.CancelBill(ctx, e.member, &billingv1.CancelBillRequest{WorkspaceId: e.ws, BillId: gone.Id, ExpectedVersion: gone.Version, Reason: "x"})
	e.ok(err)
	e.bill(e.member, 5_000_000, withDue("2026-12-05")) // another month

	ov, err := e.st.GetOverview(ctx, e.owner, &billingv1.GetOverviewRequest{WorkspaceId: e.ws, Month: "2026-11"})
	e.ok(err)
	if ov.Month != "2026-11" || ov.Today != today {
		t.Errorf("%s %s", ov.Month, ov.Today)
	}
	find := func(l []*billingv1.SideTotals, cur string) *billingv1.SideTotals {
		for _, s := range l {
			if s.Currency == cur {
				return s
			}
		}
		t.Fatalf("no %s in %+v", cur, l)
		return nil
	}
	v := find(ov.Payable, "VND")
	if v.TotalMinor != 1_500_000 || v.PaidMinor != 400_000 || v.RemainingMinor != 1_100_000 || v.OverdueMinor != 600_000 || v.BillCount != 2 {
		t.Errorf("payable VND: %+v", v)
	}
	if u := find(ov.Payable, "USD"); u.TotalMinor != 2000 || u.BillCount != 1 {
		t.Errorf("payable USD: %+v", u)
	}
	if r := find(ov.Receivable, "VND"); r.TotalMinor != 700_000 || r.PaidMinor != 200_000 || r.RemainingMinor != 500_000 || r.OverdueMinor != 0 {
		t.Errorf("receivable: %+v", r)
	}
	if len(ov.Payable) != 2 || len(ov.Receivable) != 1 {
		t.Errorf("sides: %+v / %+v", ov.Payable, ov.Receivable)
	}
	if len(ov.Upcoming) == 0 || ov.Upcoming[0].DueOn != "2026-11-10" {
		t.Errorf("upcoming: %+v", ov.Upcoming)
	}
	// the default month is the current one in the workspace zone
	cur, err := e.st.GetOverview(ctx, e.owner, &billingv1.GetOverviewRequest{WorkspaceId: e.ws})
	e.ok(err)
	if cur.Month != "2026-11" {
		t.Errorf("month %s", cur.Month)
	}
	_, err = e.st.GetOverview(ctx, e.owner, &billingv1.GetOverviewRequest{WorkspaceId: e.ws, Month: "2026-13"})
	e.wantReason(err, ReasonInvalidFilter, "bad month")

	// the report
	e.mustAdjust(e.member, e.get(e.member, elec.Id), fixedDiscount(100_000))
	rp, err := e.st.GetReport(ctx, e.owner, &billingv1.GetReportRequest{WorkspaceId: e.ws, Month: "2026-11", TrendMonths: 3})
	e.ok(err)
	if v := find(rp.Payable, "VND"); v.TotalMinor != 1_400_000 {
		t.Errorf("net of the discount: %+v", v)
	}
	if len(rp.Discounts) != 1 || rp.Discounts[0].DiscountMinor != 100_000 || rp.Discounts[0].Direction != DirectionPayable {
		t.Errorf("discounts: %+v", rp.Discounts)
	}
	cats := map[string]int64{}
	for _, c := range rp.ByCategory {
		cats[c.Direction+"/"+c.Currency+"/"+c.FinanceCategoryId] = c.TotalMinor
	}
	if cats["payable/VND/"+e.cats["electricity"]] != 900_000 || cats["payable/VND/"] != 500_000 || cats["receivable/VND/"+e.cats["salary"]] != 700_000 || cats["payable/USD/"] != 2000 {
		t.Errorf("by category: %v", cats)
	}
	kinds := map[string]int64{}
	for _, k := range rp.ByKind {
		kinds[k.Kind+"/"+k.Direction+"/"+k.Currency] = k.TotalMinor
	}
	if kinds["one_time/payable/VND"] != 1_400_000 || len(kinds) != 3 {
		t.Errorf("by kind: %v", kinds)
	}
	var months []string
	for _, p := range rp.Trend {
		if p.Direction == DirectionPayable && p.Currency == "VND" {
			months = append(months, p.Month)
		}
	}
	if len(months) != 1 || months[0] != "2026-11" { // the trend covers up to the month asked: December is after it
		t.Errorf("trend months %v", months)
	}
	for _, p := range rp.Trend {
		if p.Month > "2026-11" {
			t.Errorf("the trend goes past the month: %+v", p)
		}
	}
	if len(rp.ByMember) == 0 {
		t.Error("no members")
	}
	// the personal bill is in the report of its owner only
	mine, _ := e.st.GetReport(ctx, e.member, &billingv1.GetReportRequest{WorkspaceId: e.ws, Month: "2026-11"})
	if v := find(mine.Payable, "VND"); v.TotalMinor != 1_400_000+999 {
		t.Errorf("the owner's report: %+v", v)
	}
	// the activity lists the latest first
	act, err := e.st.ListActivity(ctx, e.owner, &billingv1.ListActivityRequest{WorkspaceId: e.ws, Limit: 5})
	e.ok(err)
	if len(act.Items) != 5 || act.Items[0].Action == "" || act.Items[0].BillName == "" {
		t.Errorf("activity: %+v", act.Items)
	}
}
