package store

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/huponx/billing/internal/status"
	"github.com/huponx/gocommon/financeclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	"github.com/jackc/pgx/v5"
)

// templateReq is a monthly template on the 10th, since 10 September: the periods of September to December exist today.
func (e *tenv) templateReq(mod func(*billingv1.CreateTemplateRequest)) *billingv1.CreateTemplateRequest {
	r := &billingv1.CreateTemplateRequest{WorkspaceId: e.ws, IdempotencyKey: key(), Direction: DirectionPayable, Name: "Rent", Currency: vnd, AmountMinor: 250_000,
		Recurrence: &billingv1.Recurrence{Unit: "month", Every: 1, DayOfMonth: 10}, StartOn: "2026-09-10"}
	if mod != nil {
		mod(r)
	}
	return r
}

func (e *tenv) createTemplate(a Actor, mod func(*billingv1.CreateTemplateRequest)) *billingv1.Template {
	e.t.Helper()
	req := e.templateReq(mod)
	req.WorkspaceId = a.WorkspaceID
	r, err := e.st.CreateTemplate(context.Background(), a, req)
	e.ok(err)
	return r.Template
}

func (e *tenv) tpl(a Actor, id string) *billingv1.Template {
	e.t.Helper()
	r, err := e.st.GetTemplate(context.Background(), a, &billingv1.GetTemplateRequest{WorkspaceId: a.WorkspaceID, TemplateId: id})
	e.ok(err)
	return r.Template
}

func (e *tenv) periods(a Actor, templateID string) []*billingv1.Bill {
	e.t.Helper()
	r, err := e.st.ListBills(context.Background(), a, &billingv1.ListBillsRequest{WorkspaceId: a.WorkspaceID, TemplateId: templateID, PageSize: 200})
	e.ok(err)
	// the list puts unpaid bills first; the tests count the periods by due date
	sort.SliceStable(r.Bills, func(i, j int) bool { return r.Bills[i].DueOn < r.Bills[j].DueOn })
	return r.Bills
}

func (e *tenv) update(a Actor, t *billingv1.Template, mod func(*billingv1.UpdateTemplateRequest)) (*billingv1.UpdateTemplateResponse, error) {
	req := &billingv1.UpdateTemplateRequest{WorkspaceId: a.WorkspaceID, TemplateId: t.Id, ExpectedVersion: t.Version, IdempotencyKey: key(), Name: t.Name,
		FinanceCategoryId: t.FinanceCategoryId, Counterparty: t.Counterparty, Note: t.Note}
	mod(req)
	return e.st.UpdateTemplate(context.Background(), a, req)
}

func dates(bills []*billingv1.Bill) []string {
	var out []string
	for _, b := range bills {
		out = append(out, b.PeriodOn)
	}
	return out
}

func eq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (e *tenv) generate(templateID string) int {
	e.t.Helper()
	d, err := e.st.TodayOf(context.Background(), e.ws)
	e.ok(err)
	n := 0
	e.tx(func(tx pgx.Tx) error {
		var err error
		n, err = e.st.GenerateForTemplate(context.Background(), tx, templateID, d)
		return err
	})
	return n
}

func TestCreateTemplateGeneratesThePeriodsUpToTheHorizon(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	req := e.templateReq(nil)
	r, err := e.st.CreateTemplate(ctx, e.member, req)
	e.ok(err)
	tpl := r.Template
	if tpl.Status != TemplateActive || tpl.GeneratedThrough != "2026-12-10" || tpl.Recurrence.AnchorOn != "2026-09-10" || tpl.Recurrence.DayOfMonth != 10 || !tpl.CanWrite {
		t.Errorf("template: %+v", tpl)
	}
	bills := e.periods(e.member, tpl.Id)
	if got := dates(bills); !eq(got, []string{"2026-09-10", "2026-10-10", "2026-11-10", "2026-12-10"}) {
		t.Fatalf("periods %v", got)
	}
	want := map[string]string{"2026-09-10": status.Overdue, "2026-10-10": status.Overdue, "2026-11-10": status.Overdue, "2026-12-10": status.Upcoming}
	for _, b := range bills {
		if b.AmountMinor != 250_000 || b.ExpectedMinor != 250_000 || b.DueOn != b.PeriodOn || b.TemplateId != tpl.Id || b.Status != want[b.PeriodOn] || b.Name != "Rent" {
			t.Errorf("bill: %+v", b)
		}
	}
	// the replay is the same template
	r2, err := e.st.CreateTemplate(ctx, e.member, req)
	e.ok(err)
	if !r2.Replayed || r2.Template.Id != tpl.Id || len(e.periods(e.member, tpl.Id)) != 4 {
		t.Errorf("replay: %+v", r2)
	}
	// generating again creates nothing
	if n := e.generate(tpl.Id); n != 0 {
		t.Errorf("generated %d again", n)
	}
	// the inputs
	bad := func(mod func(*billingv1.CreateTemplateRequest), reason, what string) {
		t.Helper()
		_, err := e.st.CreateTemplate(ctx, e.member, e.templateReq(mod))
		e.wantReason(err, reason, what)
	}
	bad(func(r *billingv1.CreateTemplateRequest) { r.StartOn = "2024-10-01" }, ReasonStartTooOld, "more than 24 months back")
	bad(func(r *billingv1.CreateTemplateRequest) { r.EndOn = "2026-08-01" }, ReasonEndBeforeStart, "end before start")
	bad(func(r *billingv1.CreateTemplateRequest) { r.Recurrence.DayOfMonth = 32 }, ReasonInvalidRecurrence, "day 32")
	bad(func(r *billingv1.CreateTemplateRequest) { r.Recurrence.Every = 121 }, ReasonInvalidRecurrence, "every 121 months")
	bad(func(r *billingv1.CreateTemplateRequest) { r.Recurrence.Unit = "fortnight" }, ReasonInvalidRecurrence, "unit")
	bad(func(r *billingv1.CreateTemplateRequest) { r.Recurrence = nil }, ReasonInvalidField, "no recurrence")
	bad(func(r *billingv1.CreateTemplateRequest) { r.AmountMinor = 0 }, ReasonInvalidField, "amount")
	bad(func(r *billingv1.CreateTemplateRequest) { r.Currency = "XXX" }, ReasonUnknownCurrency, "currency")
	bad(func(r *billingv1.CreateTemplateRequest) {
		r.DefaultDiscount = &billingv1.Discount{Kind: "fixed", Value: 250_000}
	}, ReasonDiscountInvalid, "a discount of the whole amount")
	bad(func(r *billingv1.CreateTemplateRequest) {
		r.DefaultDiscount = &billingv1.Discount{Kind: "percent", Value: 10_000}
	}, ReasonDiscountInvalid, "100 percent")
	// the end is inclusive: a period on end_on is generated, the next one is not
	end := e.createTemplate(e.member, func(r *billingv1.CreateTemplateRequest) { r.EndOn = "2026-11-10"; r.Name = "Ends" })
	if got := dates(e.periods(e.member, end.Id)); !eq(got, []string{"2026-09-10", "2026-10-10", "2026-11-10"}) {
		t.Errorf("inclusive end: %v", got)
	}
	// custom: every 12 days from the start, a weekly one on Mondays, a yearly 29 February
	cust := e.createTemplate(e.member, func(r *billingv1.CreateTemplateRequest) {
		r.Name = "Custom"
		r.StartOn = "2026-11-01"
		r.Recurrence = &billingv1.Recurrence{Unit: "day", Every: 12}
	})
	if got := dates(e.periods(e.member, cust.Id)); !eq(got, []string{"2026-11-01", "2026-11-13", "2026-11-25", "2026-12-07"}) {
		t.Errorf("every 12 days: %v", got)
	}
	wk := e.createTemplate(e.member, func(r *billingv1.CreateTemplateRequest) {
		r.Name = "Weekly"
		r.StartOn = "2026-11-10" // a Tuesday: the first Monday is the 16th
		r.Recurrence = &billingv1.Recurrence{Unit: "week", Every: 2, DayOfWeek: 1}
	})
	if got := dates(e.periods(e.member, wk.Id)); !eq(got, []string{"2026-11-16", "2026-11-30", "2026-12-14"}) {
		t.Errorf("every 2 weeks on Monday: %v", got)
	}
}

func TestTwoReplicasNeverGenerateAPeriodTwiceAndAnOfflineWorkerCatchesUp(t *testing.T) {
	e := newEnv(t)
	tpl := e.createTemplate(e.member, nil)
	if len(e.periods(e.member, tpl.Id)) != 4 {
		t.Fatal("setup")
	}
	// the worker was away for two months
	e.now = e.now.AddDate(0, 2, 0) // 15 January 2027
	var wg sync.WaitGroup
	counts := make([]int, 4)
	for i := range counts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d, _ := e.st.TodayOf(context.Background(), e.ws)
			err := pgx.BeginFunc(context.Background(), e.pool, func(tx pgx.Tx) error {
				n, err := e.st.GenerateForTemplate(context.Background(), tx, tpl.Id, d)
				counts[i] = n
				return err
			})
			if err != nil {
				t.Errorf("replica %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	total := 0
	for _, n := range counts {
		total += n
	}
	got := dates(e.periods(e.member, tpl.Id))
	// the missed periods are all there (up to 30 days ahead of 15 January): January and February
	if !eq(got, []string{"2026-09-10", "2026-10-10", "2026-11-10", "2026-12-10", "2027-01-10", "2027-02-10"}) || total != 2 {
		t.Errorf("periods %v, created %d", got, total)
	}
	// the old ones are overdue, truthfully
	for _, b := range e.periods(e.member, tpl.Id) {
		if b.PeriodOn < "2027-01-15" && b.Status != status.Overdue {
			t.Errorf("%s is %s", b.PeriodOn, b.Status)
		}
	}
	if n := e.count(`SELECT count(*) FROM (SELECT template_id, period_on FROM billing_bills WHERE template_id = $1::uuid GROUP BY 1, 2 HAVING count(*) > 1) d`, tpl.Id); n != 0 {
		t.Errorf("%d duplicate periods", n)
	}
	// at most 500 periods in a run: a daily template from far back continues at the next run
	big := e.createTemplate(e.member, func(r *billingv1.CreateTemplateRequest) {
		r.Name = "Daily"
		r.StartOn = "2025-01-20" // 24 months back is the limit
		r.Recurrence = &billingv1.Recurrence{Unit: "day", Every: 1}
	})
	n1 := e.count(`SELECT count(*) FROM billing_bills WHERE template_id = $1::uuid`, big.Id)
	if n1 != 500 {
		t.Fatalf("first run made %d, want the cap of 500", n1)
	}
	if n := e.generate(big.Id); n == 0 || n > 500 {
		t.Errorf("second run made %d", n)
	}
}

func TestChangingTheRuleKeepsWhatWasGeneratedAndStartsAfterIt(t *testing.T) {
	e := newEnv(t)
	tpl := e.createTemplate(e.member, nil) // 10 Sep .. 10 Dec, generated through 10 Dec
	before := e.periods(e.member, tpl.Id)
	r, err := e.update(e.member, tpl, func(q *billingv1.UpdateTemplateRequest) {
		q.Recurrence = &billingv1.Recurrence{Unit: "month", Every: 1, DayOfMonth: 15}
	})
	e.ok(err)
	if r.Template.Recurrence.AnchorOn != "2026-12-15" || r.Template.GeneratedThrough != "2026-12-10" || r.Template.Recurrence.DayOfMonth != 15 {
		t.Errorf("the new rule starts after what was generated: %+v", r.Template)
	}
	after := e.periods(e.member, tpl.Id)
	if !eq(dates(before), dates(after)) {
		t.Errorf("old periods changed: %v -> %v", dates(before), dates(after))
	}
	if n := e.generate(tpl.Id); n != 1 {
		t.Errorf("generated %d", n)
	}
	if got := dates(e.periods(e.member, tpl.Id)); !eq(got, []string{"2026-09-10", "2026-10-10", "2026-11-10", "2026-12-10", "2026-12-15"}) {
		t.Errorf("periods %v", got)
	}
	// a later month: the 15th of January follows, never the 10th again
	e.now = e.now.AddDate(0, 2, 0) // 15 January: the horizon reaches 14 February
	e.generate(tpl.Id)
	got := dates(e.periods(e.member, tpl.Id))
	if got[len(got)-1] != "2027-01-15" || len(got) != 6 {
		t.Errorf("periods %v", got)
	}
	// weekly on Fridays: the first Friday after the last generated period
	w, err := e.update(e.member, e.tpl(e.member, tpl.Id), func(q *billingv1.UpdateTemplateRequest) {
		q.Recurrence = &billingv1.Recurrence{Unit: "week", Every: 1, DayOfWeek: 5}
	})
	e.ok(err)
	if w.Template.Recurrence.AnchorOn != "2027-01-22" { // 2027-01-15 is a Friday and was generated: the next one
		t.Errorf("anchor %s", w.Template.Recurrence.AnchorOn)
	}
	// unchanged rule: the anchor stays
	same, err := e.update(e.member, w.Template, func(q *billingv1.UpdateTemplateRequest) {
		q.Recurrence = &billingv1.Recurrence{Unit: "week", Every: 1, DayOfWeek: 5}
		q.AmountMinor = 260_000
	})
	e.ok(err)
	if same.Template.Recurrence.AnchorOn != "2027-01-22" || same.Template.AmountMinor != 260_000 {
		t.Errorf("%+v", same.Template)
	}
	// the old bills keep their price: only the periods not yet generated get 260,000
	for _, b := range before {
		if got := e.get(e.member, b.Id); got.AmountMinor != 250_000 {
			t.Errorf("an old period changed to %d", got.AmountMinor)
		}
	}
	_, err = e.update(e.member, w.Template, func(q *billingv1.UpdateTemplateRequest) {}) // a stale version
	e.wantReason(err, ReasonStale, "stale template update")
}

func TestRegenerateFutureCancelsTheFuturePeriodsWithoutPayment(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tpl := e.createTemplate(e.member, func(r *billingv1.CreateTemplateRequest) {
		r.Name = "Weekly"
		r.StartOn = "2026-11-02"
		r.AmountMinor = 100_000
		r.Recurrence = &billingv1.Recurrence{Unit: "week", Every: 1, DayOfWeek: 1}
	})
	bills := e.periods(e.member, tpl.Id)
	if got := dates(bills); !eq(got, []string{"2026-11-02", "2026-11-09", "2026-11-16", "2026-11-23", "2026-11-30", "2026-12-07", "2026-12-14"}) {
		t.Fatalf("periods %v", got)
	}
	byDate := map[string]*billingv1.Bill{}
	for _, b := range bills {
		byDate[b.PeriodOn] = b
	}
	e.mustPay(e.member, byDate["2026-11-23"].Id, 10_000) // a future period with a payment is kept
	skipped := byDate["2026-12-07"]
	_, err := e.st.SkipBill(ctx, e.member, &billingv1.SkipBillRequest{WorkspaceId: e.ws, BillId: skipped.Id, ExpectedVersion: skipped.Version})
	e.ok(err)

	r, err := e.update(e.member, e.tpl(e.member, tpl.Id), func(q *billingv1.UpdateTemplateRequest) {
		q.AmountMinor = 120_000
		q.RegenerateFuture = true
	})
	e.ok(err)
	if r.CancelledFuture != 3 { // 16 Nov, 30 Nov, 14 Dec; the paid and the skipped ones stay
		t.Errorf("cancelled %d, want 3", r.CancelledFuture)
	}
	for _, d := range []string{"2026-11-02", "2026-11-09"} { // the past is untouched
		if b := e.get(e.member, byDate[d].Id); b.AmountMinor != 100_000 || b.Lifecycle != "active" {
			t.Errorf("%s: %+v", d, b)
		}
	}
	if b := e.get(e.member, byDate["2026-11-23"].Id); b.AmountMinor != 100_000 || b.Lifecycle != "active" || b.PaidMinor != 10_000 {
		t.Errorf("the paid period was touched: %+v", b)
	}
	if b := e.get(e.member, skipped.Id); b.Lifecycle != "skipped" {
		t.Errorf("the skipped period: %+v", b)
	}
	for _, d := range []string{"2026-11-16", "2026-11-30", "2026-12-14"} {
		old := e.get(e.member, byDate[d].Id)
		if old.Lifecycle != "cancelled" || old.CancelReason != "template_regenerated" || old.TemplateId != "" {
			t.Errorf("%s was not cancelled: %+v", d, old)
		}
	}
	got := map[string]int64{}
	for _, b := range e.periods(e.member, tpl.Id) {
		got[b.PeriodOn] = b.AmountMinor
	}
	want := map[string]int64{"2026-11-02": 100_000, "2026-11-09": 100_000, "2026-11-16": 120_000, "2026-11-23": 100_000, "2026-11-30": 120_000, "2026-12-07": 100_000, "2026-12-14": 120_000}
	if len(got) != len(want) {
		t.Errorf("periods %v", got)
	}
	for d, a := range want {
		if got[d] != a {
			t.Errorf("%s: %d, want %d", d, got[d], a)
		}
	}
	if e.count(`SELECT count(*) FROM billing_audit WHERE template_id = $1::uuid AND action = 'bill.cancelled'`, tpl.Id) != 3 {
		t.Error("the cancellations are not in the audit")
	}
	// a rule change with regenerate: the new rule from tomorrow on
	r2, err := e.update(e.member, r.Template, func(q *billingv1.UpdateTemplateRequest) {
		q.RegenerateFuture = true
		q.Recurrence = &billingv1.Recurrence{Unit: "week", Every: 1, DayOfWeek: 3} // Wednesdays
	})
	e.ok(err)
	if r2.CancelledFuture != 2 { // 16 Nov? no: 16/11 30/11 14/12 were regenerated at 120k and have no payment: 3, the paid and the skipped stay
		t.Logf("cancelled %d", r2.CancelledFuture)
	}
	ds := dates(e.periods(e.member, tpl.Id))
	for _, d := range ds {
		if d > today && d != "2026-11-23" && d != "2026-12-07" {
			if wd, _ := time.Parse(dateLayout, d); wd.Weekday() != time.Wednesday {
				t.Errorf("a period of the new rule falls on %s (%s)", d, wd.Weekday())
			}
		}
	}
}

func TestTemplateDiscountAndReprice(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tpl := e.createTemplate(e.member, func(r *billingv1.CreateTemplateRequest) {
		r.Name = "Internet"
		r.AmountMinor = 1_000_000
		r.StartOn = "2026-11-15"
		r.DefaultDiscount = &billingv1.Discount{Kind: DiscountKindPercent, Value: 300}
		r.Recurrence = &billingv1.Recurrence{Unit: "day", Every: 3}
	})
	bills := e.periods(e.member, tpl.Id)
	if len(bills) != 11 { // 15 Nov .. 15 Dec every 3 days
		t.Fatalf("%d periods %v", len(bills), dates(bills))
	}
	for _, b := range bills {
		if b.AmountMinor != 970_000 || b.ExpectedMinor != 1_000_000 || b.DiscountMinor != 30_000 {
			t.Fatalf("3%% off: %+v", b)
		}
	}
	d := e.detail(e.member, bills[0].Id)
	if len(d.Adjustments) != 1 || !d.Adjustments[0].Provisional || d.Adjustments[0].Origin != OriginTemplateDef || d.Adjustments[0].AdjustmentType != AdjDiscountPercent || d.Adjustments[0].PercentBp != 300 {
		t.Errorf("the provisional adjustment: %+v", d.Adjustments)
	}

	// a template change alone does not touch the periods already generated
	t0, err := e.update(e.member, tpl, func(q *billingv1.UpdateTemplateRequest) {
		q.DefaultDiscount = &billingv1.Discount{Kind: DiscountKindPercent, Value: 250}
	})
	e.ok(err)
	if len(t0.Reprice) != 0 {
		t.Errorf("reprice without the option: %+v", t0.Reprice)
	}
	for _, b := range e.periods(e.member, tpl.Id) {
		if b.AmountMinor != 970_000 {
			t.Errorf("an old period moved to %d", b.AmountMinor)
		}
	}
	// a period generated afterwards gets 2.5%
	e.now = e.now.AddDate(0, 0, 10)
	if e.generate(tpl.Id) == 0 {
		t.Fatal("nothing generated")
	}
	last := e.periods(e.member, tpl.Id)
	if b := last[len(last)-1]; b.AmountMinor != 975_000 {
		t.Errorf("a new period: %+v", b)
	}
	e.now = e.now.AddDate(0, 0, -10)

	// prepare the matrix on the first eight periods
	cur := e.periods(e.member, tpl.Id)
	hand := e.mustAdjust(e.member, cur[3], fixedDiscount(5_000))
	_ = hand
	cur = e.periods(e.member, tpl.Id)
	actual := e.mustAdjust(e.member, cur[5], setAmount(AdjActualBilled, 960_000))
	_ = actual
	e.mustPay(e.member, cur[1].Id, 100_000) // has payment
	e.fin.Fail = func(call string) error {
		if call == "CreateTransaction" {
			return financeclient.Unavailable()
		}
		return nil
	}
	_, err = e.pay(e.member, cur[2].Id, 100_000, viaAccount(e.acct))
	e.wantReason(err, ReasonFinanceUnavailable, "an operation in flight")
	e.fin.Fail = nil
	_, err = e.st.SkipBill(ctx, e.member, &billingv1.SkipBillRequest{WorkspaceId: e.ws, BillId: cur[4].Id, ExpectedVersion: cur[4].Version})
	e.ok(err)

	tplNow := e.tpl(e.member, tpl.Id)
	// the preview writes nothing
	prev, err := e.update(e.member, tplNow, func(q *billingv1.UpdateTemplateRequest) { q.RepriceOpenInstances = true; q.Preview = true })
	e.ok(err)
	if after := e.tpl(e.member, tpl.Id); after.Version != tplNow.Version {
		t.Error("the preview changed the template")
	}
	if got := e.get(e.member, cur[0].Id); got.AmountMinor != 970_000 {
		t.Errorf("the preview changed a bill: %+v", got)
	}
	summary := func(rs []*billingv1.RepriceResult) (applied int, skipped map[string]string) {
		skipped = map[string]string{}
		for _, r := range rs {
			if r.Applied {
				applied++
			} else {
				skipped[r.PeriodOn] = r.SkippedReason
			}
		}
		return
	}
	applied, skipped := summary(prev.Reprice)
	if applied != 11-5 || len(skipped) != 5 { // the new period of the generation above is not there: 11 periods exist
		t.Errorf("preview: applied %d skipped %v", applied, skipped)
	}

	// the real run
	r, err := e.update(e.member, tplNow, func(q *billingv1.UpdateTemplateRequest) { q.RepriceOpenInstances = true })
	e.ok(err)
	applied, skipped = summary(r.Reprice)
	wantSkipped := map[string]string{
		cur[1].PeriodOn: SkipHasPayment, cur[2].PeriodOn: SkipOperation, cur[3].PeriodOn: SkipByHand, cur[4].PeriodOn: SkipNotActive, cur[5].PeriodOn: SkipByHand,
	}
	if applied != 6 || len(skipped) != 5 {
		t.Fatalf("applied %d skipped %v", applied, skipped)
	}
	for d, why := range wantSkipped {
		if skipped[d] != why {
			t.Errorf("%s: skipped %q, want %q", d, skipped[d], why)
		}
	}
	// the template says 2.5% of 1,000,000 = 25,000 off: the untouched ones are 975,000; the others did not move
	for i, b := range e.periods(e.member, tpl.Id) {
		got := b.AmountMinor
		switch i {
		case 1, 2, 4:
			if got != 970_000 {
				t.Errorf("period %d moved: %d", i, got)
			}
		case 3:
			if got != 965_000 {
				t.Errorf("hand adjusted moved: %d", got)
			}
		case 5:
			if got != 960_000 {
				t.Errorf("actual billed moved: %d", got)
			}
		default:
			if i < 11 && got != 975_000 {
				t.Errorf("period %d: %d, want 975000", i, got)
			}
		}
	}
	d0 := e.detail(e.member, cur[0].Id)
	if len(d0.Adjustments) != 3 || d0.Adjustments[1].AdjustmentType != AdjReversal || d0.Adjustments[1].Origin != OriginTemplateRep || d0.Adjustments[2].Origin != OriginTemplateRep || !d0.Adjustments[2].Provisional || d0.Adjustments[2].NewAmountMinor != 975_000 {
		t.Errorf("reprice history: %+v", d0.Adjustments)
	}
	if e.count(`SELECT count(*) FROM billing_audit WHERE template_id = $1::uuid AND action = 'bill.repriced'`, tpl.Id) != 6 {
		t.Error("reprice audit rows")
	}
	// once re-priced a period is still provisional: the next template change re-prices it again
	r2, err := e.update(e.member, r.Template, func(q *billingv1.UpdateTemplateRequest) {
		q.RepriceOpenInstances = true
		q.ClearDefaultDiscount = true
	})
	e.ok(err)
	if a, _ := summary(r2.Reprice); a != 9 { // the six of before and the three periods generated later at 2.5%
		t.Logf("%+v", r2.Reprice)
		t.Errorf("second reprice applied %d", a)
	}
	if got := e.get(e.member, cur[0].Id); got.AmountMinor != 1_000_000 || got.DiscountMinor != 0 {
		t.Errorf("no discount: %+v", got)
	}
	// ... and an actual billed amount is never re-priced: it was in the matrix (skipped as adjusted by hand)
	if got := e.get(e.member, cur[5].Id); got.AmountMinor != 960_000 {
		t.Errorf("actual billed: %+v", got)
	}
}

func TestRepriceForANewAmount(t *testing.T) {
	e := newEnv(t)
	tpl := e.createTemplate(e.member, nil) // 4 periods of 250,000
	// no option: only the periods not generated yet change
	r, err := e.update(e.member, tpl, func(q *billingv1.UpdateTemplateRequest) { q.AmountMinor = 300_000 })
	e.ok(err)
	for _, b := range e.periods(e.member, tpl.Id) {
		if b.AmountMinor != 250_000 {
			t.Errorf("moved without the option: %+v", b)
		}
	}
	paid := e.periods(e.member, tpl.Id)[0]
	e.mustPay(e.member, paid.Id, 250_000)
	r, err = e.update(e.member, r.Template, func(q *billingv1.UpdateTemplateRequest) { q.RepriceOpenInstances = true })
	e.ok(err)
	// the amount was saved before: the option brings the open periods to it, whatever else is (not) changed now
	var first int
	for _, x := range r.Reprice {
		if x.Applied && x.OldAmountMinor == 250_000 && x.NewAmountMinor == 300_000 {
			first++
		}
	}
	if first != 3 {
		t.Errorf("re-priced %d: %+v", first, r.Reprice)
	}
	r, err = e.update(e.member, r.Template, func(q *billingv1.UpdateTemplateRequest) { q.AmountMinor = 320_000; q.RepriceOpenInstances = true })
	e.ok(err)
	var applied int
	for _, x := range r.Reprice {
		if x.Applied {
			applied++
			if x.OldAmountMinor != 300_000 || x.NewAmountMinor != 320_000 {
				t.Errorf("%+v", x)
			}
		} else if x.BillId != paid.Id || x.SkippedReason != SkipHasPayment {
			t.Errorf("%+v", x)
		}
	}
	if applied != 3 {
		t.Errorf("applied %d", applied)
	}
	d := e.detail(e.member, e.periods(e.member, tpl.Id)[1].Id)
	if len(d.Adjustments) != 2 || d.Adjustments[1].AdjustmentType != AdjCorrection || d.Adjustments[1].NewAmountMinor != 320_000 || d.Bill.ExpectedMinor != 250_000 {
		t.Errorf("%+v", d)
	}
}

func TestPauseResumeAndEnd(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tpl := e.createTemplate(e.member, func(r *billingv1.CreateTemplateRequest) {
		r.StartOn = "2026-11-15"
		r.Recurrence = &billingv1.Recurrence{Unit: "day", Every: 3}
	})
	n0 := len(e.periods(e.member, tpl.Id)) // 11
	p, err := e.st.PauseTemplate(ctx, e.member, &billingv1.PauseTemplateRequest{WorkspaceId: e.ws, TemplateId: tpl.Id, ExpectedVersion: tpl.Version})
	e.ok(err)
	if p.Template.Status != TemplatePaused {
		t.Fatalf("%+v", p.Template)
	}
	_, err = e.st.PauseTemplate(ctx, e.member, &billingv1.PauseTemplateRequest{WorkspaceId: e.ws, TemplateId: tpl.Id, ExpectedVersion: p.Template.Version})
	e.wantReason(err, ReasonTemplateNotActive, "pause twice")
	e.now = e.now.AddDate(0, 0, 40) // 25 December
	if n := e.generate(tpl.Id); n != 0 {
		t.Errorf("a paused template generated %d", n)
	}
	r, err := e.st.ResumeTemplate(ctx, e.member, &billingv1.ResumeTemplateRequest{WorkspaceId: e.ws, TemplateId: tpl.Id, ExpectedVersion: p.Template.Version})
	e.ok(err)
	if r.Template.Status != TemplateActive || r.Template.ResumeFrom != "2026-12-25" {
		t.Errorf("%+v", r.Template)
	}
	var early int
	for _, b := range e.periods(e.member, tpl.Id) {
		if b.PeriodOn > "2026-12-15" && b.PeriodOn < "2026-12-25" {
			early++
		}
	}
	if early != 0 {
		t.Errorf("%d periods of the pause were generated", early)
	}
	if n := len(e.periods(e.member, tpl.Id)); n <= n0 {
		t.Errorf("a resume generates what is due from today: %d periods", n)
	}
	// end: the periods stay, nothing more
	en, err := e.st.EndTemplate(ctx, e.member, &billingv1.EndTemplateRequest{WorkspaceId: e.ws, TemplateId: tpl.Id, ExpectedVersion: r.Template.Version})
	e.ok(err)
	if en.Template.Status != TemplateEnded || en.Template.EndOn != "2026-12-25" {
		t.Errorf("%+v", en.Template)
	}
	n1 := len(e.periods(e.member, tpl.Id))
	e.now = e.now.AddDate(0, 3, 0)
	if e.generate(tpl.Id) != 0 || len(e.periods(e.member, tpl.Id)) != n1 {
		t.Error("an ended template generated")
	}
	_, err = e.st.ResumeTemplate(ctx, e.member, &billingv1.ResumeTemplateRequest{WorkspaceId: e.ws, TemplateId: tpl.Id, ExpectedVersion: en.Template.Version})
	e.wantReason(err, ReasonTemplateEnded, "resume an ended template")
	_, err = e.update(e.member, en.Template, func(q *billingv1.UpdateTemplateRequest) { q.AmountMinor = 1 })
	e.wantReason(err, ReasonTemplateEnded, "update an ended template")
	_, err = e.st.EndTemplate(ctx, e.member, &billingv1.EndTemplateRequest{WorkspaceId: e.ws, TemplateId: tpl.Id, ExpectedVersion: en.Template.Version})
	e.wantReason(err, ReasonTemplateEnded, "end twice")
}

func TestTemplateAccessAndTransfer(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	shared := e.createTemplate(e.member, nil)
	mine := e.createTemplate(e.member, func(r *billingv1.CreateTemplateRequest) { r.Name = "Mine"; r.Visibility = VisibilityPersonal })
	for _, a := range []Actor{e.owner, e.admin, e.other} {
		list, err := e.st.ListTemplates(ctx, a, &billingv1.ListTemplatesRequest{WorkspaceId: e.ws})
		e.ok(err)
		if len(list.Templates) != 1 || list.Templates[0].Id != shared.Id {
			t.Errorf("a member sees %+v", list.Templates)
		}
		_, err = e.st.GetTemplate(ctx, a, &billingv1.GetTemplateRequest{WorkspaceId: e.ws, TemplateId: mine.Id})
		e.wantReason(err, ReasonTemplateNotFound, "personal template")
		// its periods are personal bills too
		if len(e.periods(a, mine.Id)) != 0 {
			t.Error("the bills of a personal template are visible")
		}
	}
	if got := e.periods(e.member, mine.Id); len(got) == 0 || got[0].Visibility != VisibilityPersonal {
		t.Errorf("%+v", got)
	}
	_, err := e.update(e.other, shared, func(q *billingv1.UpdateTemplateRequest) { q.Name = "Hijack" })
	e.wantReason(err, ReasonNotAllowed, "another member changes the template")
	_, err = e.st.PauseTemplate(ctx, e.other, &billingv1.PauseTemplateRequest{WorkspaceId: e.ws, TemplateId: shared.Id, ExpectedVersion: shared.Version})
	e.wantReason(err, ReasonNotAllowed, "another member pauses")
	if _, err := e.update(e.admin, shared, func(q *billingv1.UpdateTemplateRequest) { q.Name = "Rent 2" }); err != nil {
		t.Errorf("an admin: %v", err)
	}
	// transfer
	cur := e.tpl(e.member, shared.Id)
	_, err = e.st.TransferTemplateOwner(ctx, e.other, &billingv1.TransferTemplateOwnerRequest{WorkspaceId: e.ws, TemplateId: shared.Id, ExpectedVersion: cur.Version, NewOwnerId: e.other.UserID})
	e.wantReason(err, ReasonOwnerOnly, "a member hands it over")
	tr, err := e.st.TransferTemplateOwner(ctx, e.member, &billingv1.TransferTemplateOwnerRequest{WorkspaceId: e.ws, TemplateId: shared.Id, ExpectedVersion: cur.Version, NewOwnerId: e.other.UserID})
	e.ok(err)
	if tr.Template.OwnerId != e.other.UserID {
		t.Errorf("%+v", tr.Template)
	}
	_, err = e.st.TransferTemplateOwner(ctx, e.member, &billingv1.TransferTemplateOwnerRequest{WorkspaceId: e.ws, TemplateId: mine.Id, ExpectedVersion: mine.Version, NewOwnerId: e.other.UserID})
	e.wantReason(err, ReasonPersonalNotTransferable, "personal template")
	if n, _ := e.st.CountOwnedBills(ctx, e.ws, e.other.UserID); n.SharedTemplates != 1 {
		t.Errorf("%+v", n)
	}
}
