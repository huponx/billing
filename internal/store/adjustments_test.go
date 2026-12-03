package store

import (
	"context"
	"testing"
	"time"

	"github.com/huponx/billing/internal/status"
	"github.com/huponx/gocommon/financeclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	"google.golang.org/protobuf/proto"
)

func TestFixedAndPercentDiscountBothMakeNineHundredThousand(t *testing.T) {
	e := newEnv(t)
	for name, change := range map[string]func(*billingv1.AdjustBillRequest){
		"fixed 100k": fixedDiscount(100_000), "10 percent": percentDiscount(1000),
	} {
		t.Run(name, func(t *testing.T) {
			b := e.bill(e.member, 1_000_000)
			r := e.mustAdjust(e.member, b, change)
			if r.Bill.AmountMinor != 900_000 || r.Bill.ExpectedMinor != 1_000_000 || r.Bill.DiscountMinor != 100_000 || r.Bill.RemainingMinor != 900_000 {
				t.Fatalf("after the discount: %+v", r.Bill)
			}
			a := r.Adjustment
			if a.OldAmountMinor != 1_000_000 || a.NewAmountMinor != 900_000 || a.DeltaMinor != -100_000 || a.Origin != OriginUser || a.Provisional || a.Reason == "" {
				t.Errorf("adjustment: %+v", a)
			}
			// 600k paid: 300k left
			b2 := e.bill(e.member, 1_000_000)
			e.mustPay(e.member, b2.Id, 600_000)
			r2 := e.mustAdjust(e.member, e.get(e.member, b2.Id), change)
			if r2.Bill.AmountMinor != 900_000 || r2.Bill.PaidMinor != 600_000 || r2.Bill.RemainingMinor != 300_000 || r2.Bill.Status != status.PartiallyPaid {
				t.Errorf("paid 600k then discount: %+v", r2.Bill)
			}
			e.mustPay(e.member, b2.Id, 300_000)
			if got := e.get(e.member, b2.Id); got.Status != status.Settled {
				t.Errorf("settled: %+v", got)
			}
		})
	}
}

func TestPercentDiscountRoundsHalfUpAndIsNotZero(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		amount, bp, discount int64
	}{
		{1010, 500, 51},            // 50.5 -> 51
		{1009, 500, 50},            // 50.45 -> 50
		{1011, 500, 51},            // 50.55 -> 51
		{1_234_567, 1000, 123_457}, // 123456.7 -> 123457
		{25, 2000, 5},
	} {
		b := e.bill(e.member, c.amount)
		r := e.mustAdjust(e.member, b, percentDiscount(c.bp))
		if r.Bill.DiscountMinor != c.discount || r.Bill.AmountMinor != c.amount-c.discount || r.Adjustment.PercentBp != c.bp {
			t.Errorf("%d at %dbp: discount %d amount %d", c.amount, c.bp, r.Bill.DiscountMinor, r.Bill.AmountMinor)
		}
	}
	// the percent is of the current obligation, not of the remaining
	b := e.bill(e.member, 1_000_000)
	e.mustPay(e.member, b.Id, 500_000)
	r := e.mustAdjust(e.member, e.get(e.member, b.Id), percentDiscount(1000))
	if r.Adjustment.DeltaMinor != -100_000 {
		t.Errorf("10%% of the obligation: %d", r.Adjustment.DeltaMinor)
	}
}

func TestDiscountLimits(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	try := func(change func(*billingv1.AdjustBillRequest)) error {
		_, err := e.adjust(e.member, e.get(e.member, b.Id), change, "x")
		return err
	}
	e.wantReason(try(percentDiscount(0)), ReasonDiscountInvalid, "0 percent")
	e.wantReason(try(percentDiscount(10_000)), ReasonDiscountInvalid, "100 percent (use a waiver)")
	e.wantReason(try(percentDiscount(-5)), ReasonDiscountInvalid, "negative percent")
	e.wantReason(try(fixedDiscount(0)), ReasonDiscountInvalid, "fixed 0")
	e.wantReason(try(fixedDiscount(-1)), ReasonDiscountInvalid, "negative fixed")
	e.wantReason(try(fixedDiscount(1_000_000)), ReasonAmountZero, "a discount of everything")
	e.wantReason(try(fixedDiscount(1_000_001)), ReasonAmountZero, "more than the amount")
	small := e.bill(e.member, 5)
	_, err := e.adjust(e.member, small, percentDiscount(1), "x")
	e.wantReason(err, ReasonDiscountZero, "0.05% of 5 rounds to nothing")
	_, err = e.adjust(e.member, b, percentDiscount(1000), "")
	e.wantReason(err, ReasonInvalidField, "no reason")
	_, err = e.st.AdjustBill(context.Background(), e.member, &billingv1.AdjustBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: b.Version, IdempotencyKey: key(), Reason: "x"})
	e.wantReason(err, ReasonInvalidField, "no change")
	if got := e.get(e.member, b.Id); got.AmountMinor != 1_000_000 || e.count(`SELECT count(*) FROM billing_adjustments WHERE bill_id = $1::uuid`, b.Id) != 0 {
		t.Errorf("a refused adjustment left something: %+v", got)
	}
}

func TestAnAmountNeverGoesBelowWhatIsPaidOrReserved(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	e.mustPay(e.member, b.Id, 600_000)
	cur := e.get(e.member, b.Id)
	_, err := e.adjust(e.member, cur, fixedDiscount(500_000), "too much")
	e.wantReason(err, ReasonAmountBelowPaid, "700k < 600k? no: 500k discount leaves 500k < 600k paid")
	_, err = e.adjust(e.member, cur, percentDiscount(5000), "half")
	e.wantReason(err, ReasonAmountBelowPaid, "50% leaves 500k < 600k")
	e.mustAdjust(e.member, cur, fixedDiscount(400_000)) // exactly 600k: settled
	if got := e.get(e.member, b.Id); got.AmountMinor != 600_000 || got.Status != status.Settled {
		t.Errorf("%+v", got)
	}
	// a settled bill takes no discount at all
	_, err = e.adjust(e.member, e.get(e.member, b.Id), fixedDiscount(1), "x")
	e.wantReason(err, ReasonAmountBelowPaid, "settled")
	// a waiver cannot take away what was paid
	w := e.bill(e.member, 1000)
	e.mustPay(e.member, w.Id, 100)
	_, err = e.adjust(e.member, e.get(e.member, w.Id), setAmount(AdjWaiver, 0), "x")
	e.wantReason(err, ReasonAmountBelowPaid, "waiver after a payment")

	// what an operation in flight holds counts as paid
	r := e.bill(e.member, 1_000_000)
	e.fin.Fail = func(call string) error {
		if call == "CreateTransaction" {
			return financeclient.Unavailable()
		}
		return nil
	}
	_, err = e.pay(e.member, r.Id, 300_000, viaAccount(e.acct))
	e.wantReason(err, ReasonFinanceUnavailable, "pending")
	rc := e.get(e.member, r.Id)
	_, err = e.adjust(e.member, rc, fixedDiscount(800_000), "x")
	e.wantReason(err, ReasonAmountBelowPaid, "below the 300k reserved")
	if got := apperrorParam(err, "min_minor"); got != "300000" {
		t.Errorf("min_minor %q", got)
	}
	e.mustAdjust(e.member, rc, fixedDiscount(700_000))
}

func TestSameKeyRetryCreatesOneAdjustmentAndAWrongVersionIsRefused(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	req := &billingv1.AdjustBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: b.Version, IdempotencyKey: key(), Reason: "supplier discount",
		Change: &billingv1.AdjustBillRequest_DiscountFixed{DiscountFixed: &billingv1.DiscountFixed{AmountMinor: 100_000}}}
	r1, err := e.st.AdjustBill(context.Background(), e.member, req)
	e.ok(err)
	r2, err := e.st.AdjustBill(context.Background(), e.member, req) // the version is stale by now: the replay does not care
	e.ok(err)
	if !r2.Replayed || r2.Adjustment.Id != r1.Adjustment.Id || r2.Bill.AmountMinor != 900_000 {
		t.Errorf("replay: %+v", r2)
	}
	if e.count(`SELECT count(*) FROM billing_adjustments WHERE bill_id = $1::uuid`, b.Id) != 1 {
		t.Error("two adjustments")
	}
	// the same key for another request
	other := proto.Clone(req).(*billingv1.AdjustBillRequest)
	other.Change = &billingv1.AdjustBillRequest_DiscountFixed{DiscountFixed: &billingv1.DiscountFixed{AmountMinor: 5}}
	_, err = e.st.AdjustBill(context.Background(), e.member, other)
	e.wantReason(err, "key_reused", "same key, another discount")
	// a stale version: someone changed the bill after the caller looked
	stale := proto.Clone(req).(*billingv1.AdjustBillRequest)
	stale.IdempotencyKey = key()
	_, err = e.st.AdjustBill(context.Background(), e.member, stale)
	e.wantReason(err, ReasonStale, "stale version")
	if got := apperrorParam(err, "current_version"); got == "" {
		t.Error("no current_version")
	}
	zero := proto.Clone(stale).(*billingv1.AdjustBillRequest)
	zero.IdempotencyKey, zero.ExpectedVersion = key(), 0
	_, err = e.st.AdjustBill(context.Background(), e.member, zero)
	e.wantReason(err, ReasonInvalidField, "no version")
	if got := e.get(e.member, b.Id); got.AmountMinor != 900_000 {
		t.Errorf("amount %d", got.AmountMinor)
	}
	// no key: refused
	nokey := proto.Clone(req).(*billingv1.AdjustBillRequest)
	nokey.IdempotencyKey = ""
	_, err = e.st.AdjustBill(context.Background(), e.member, nokey)
	e.wantReason(err, ReasonInvalidField, "no key")
}

func TestAnAdjustmentMakesNoLedgerEntryAndCallsNoFinance(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	base := e.fin.Calls("ListCategories")
	e.mustAdjust(e.member, b, fixedDiscount(100_000))
	e.mustAdjust(e.member, e.get(e.member, b.Id), setAmount(AdjSurcharge, 950_000))
	if n := e.fin.Calls("CreateTransaction") + e.fin.Calls("DeleteTransaction") + e.fin.Calls("GetAccount") + e.fin.Calls("ListCategories") - base; n != 0 {
		t.Errorf("%d calls to Finance", n)
	}
	if e.expenses() != 0 || e.count(`SELECT count(*) FROM billing_payments WHERE bill_id = $1::uuid`, b.Id) != 0 {
		t.Error("an adjustment made a payment or a transaction")
	}
}

func TestTheTypesOfSetAmount(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	// a surcharge raises, never lowers
	_, err := e.adjust(e.member, b, setAmount(AdjSurcharge, 900_000), "x")
	e.wantReason(err, ReasonAdjustmentDirection, "surcharge that lowers")
	r := e.mustAdjust(e.member, b, setAmount(AdjSurcharge, 1_100_000))
	if r.Bill.AmountMinor != 1_100_000 || r.Adjustment.DeltaMinor != 100_000 || r.Bill.ExpectedMinor != 1_000_000 {
		t.Errorf("surcharge: %+v", r.Bill)
	}
	cur := r.Bill
	_, err = e.adjust(e.member, cur, setAmount(AdjCorrection, 1_100_000), "x")
	e.wantReason(err, ReasonAmountUnchanged, "same amount")
	_, err = e.adjust(e.member, cur, setAmount(AdjCorrection, 0), "x")
	e.wantReason(err, ReasonAmountZero, "correction to zero")
	_, err = e.adjust(e.member, cur, setAmount(AdjWaiver, 5), "x")
	e.wantReason(err, ReasonInvalidField, "waiver to 5")
	_, err = e.adjust(e.member, cur, setAmount("bogus", 5), "x")
	e.wantReason(err, ReasonInvalidField, "unknown type")
	c := e.mustAdjust(e.member, cur, setAmount(AdjCorrection, 1_050_000))
	if c.Bill.AmountMinor != 1_050_000 {
		t.Errorf("correction: %+v", c.Bill)
	}
	// a waiver takes it to zero: settled, "waived"
	w := e.mustAdjust(e.member, c.Bill, setAmount(AdjWaiver, 0))
	if w.Bill.AmountMinor != 0 || !w.Bill.Waived || w.Bill.Status != status.Settled || w.Bill.RemainingMinor != 0 {
		t.Errorf("waiver: %+v", w.Bill)
	}
	if !has(e.list(e.member, "paid"), b.Id) {
		t.Error("a waived bill is in Paid")
	}
	// receivable: the same
	rc := e.bill(e.member, 1_000_000, receivable())
	rd := e.mustAdjust(e.member, rc, fixedDiscount(100_000))
	if rd.Bill.AmountMinor != 900_000 {
		t.Errorf("receivable discount: %+v", rd.Bill)
	}
}

func TestReverseAdjustmentOnceAndReplace(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000)
	d := e.mustAdjust(e.member, b, percentDiscount(500)) // 5%: 950,000
	if d.Bill.AmountMinor != 950_000 {
		t.Fatalf("%+v", d.Bill)
	}
	// replace by 10 percent of the amount after the reversal
	r := e.mustAdjust(e.member, d.Bill, func(req *billingv1.AdjustBillRequest) {
		req.ReplacesAdjustmentId = d.Adjustment.Id
		percentDiscount(1000)(req)
	})
	if r.Bill.AmountMinor != 900_000 || r.Bill.DiscountMinor != 100_000 {
		t.Errorf("replaced: %+v", r.Bill)
	}
	list, err := e.st.ListAdjustments(ctx, e.member, &billingv1.ListAdjustmentsRequest{WorkspaceId: e.ws, BillId: b.Id})
	e.ok(err)
	if len(list.Adjustments) != 3 {
		t.Fatalf("%d adjustments", len(list.Adjustments))
	}
	if !list.Adjustments[0].Reversed || list.Adjustments[1].AdjustmentType != AdjReversal || list.Adjustments[1].ReversesAdjustmentId != d.Adjustment.Id || list.Adjustments[1].DeltaMinor != 50_000 {
		t.Errorf("history: %+v", list.Adjustments)
	}
	// the old one cannot be reversed or replaced again
	_, err = e.st.ReverseAdjustment(ctx, e.member, &billingv1.ReverseAdjustmentRequest{WorkspaceId: e.ws, AdjustmentId: d.Adjustment.Id, ExpectedVersion: r.Bill.Version, IdempotencyKey: key(), Reason: "again"})
	e.wantReason(err, ReasonAlreadyReversed, "second reversal")
	_, err = e.adjust(e.member, r.Bill, func(req *billingv1.AdjustBillRequest) {
		req.ReplacesAdjustmentId = d.Adjustment.Id
		fixedDiscount(1)(req)
	}, "x")
	e.wantReason(err, ReasonAlreadyReversed, "replace the reversed")
	// a reversal cannot be reversed
	_, err = e.st.ReverseAdjustment(ctx, e.member, &billingv1.ReverseAdjustmentRequest{WorkspaceId: e.ws, AdjustmentId: list.Adjustments[1].Id, ExpectedVersion: r.Bill.Version, IdempotencyKey: key(), Reason: "x"})
	e.wantReason(err, ReasonAdjustmentNotReversible, "reverse a reversal")
	// reverse the current discount: back to 1,000,000, once
	rv, err := e.st.ReverseAdjustment(ctx, e.member, &billingv1.ReverseAdjustmentRequest{WorkspaceId: e.ws, AdjustmentId: r.Adjustment.Id, ExpectedVersion: r.Bill.Version, IdempotencyKey: key(), Reason: "supplier withdrew it"})
	e.ok(err)
	if rv.Bill.AmountMinor != 1_000_000 || rv.Bill.DiscountMinor != 0 || rv.Adjustment.DeltaMinor != 100_000 {
		t.Errorf("reversal: %+v", rv.Bill)
	}
	_, err = e.st.ReverseAdjustment(ctx, e.member, &billingv1.ReverseAdjustmentRequest{WorkspaceId: e.ws, AdjustmentId: r.Adjustment.Id, ExpectedVersion: rv.Bill.Version, IdempotencyKey: key(), Reason: "x"})
	e.wantReason(err, ReasonAlreadyReversed, "reverse twice")
	// the version is checked and the key replays
	_, err = e.st.ReverseAdjustment(ctx, e.member, &billingv1.ReverseAdjustmentRequest{WorkspaceId: e.ws, AdjustmentId: r.Adjustment.Id, ExpectedVersion: 1, IdempotencyKey: key(), Reason: "x"})
	e.wantReason(err, ReasonStale, "stale reversal")

	// reversing a surcharge may not go below what is paid
	s := e.bill(e.member, 1_000_000)
	sc := e.mustAdjust(e.member, s, setAmount(AdjSurcharge, 1_200_000))
	e.mustPay(e.member, s.Id, 1_100_000)
	_, err = e.st.ReverseAdjustment(ctx, e.member, &billingv1.ReverseAdjustmentRequest{WorkspaceId: e.ws, AdjustmentId: sc.Adjustment.Id, ExpectedVersion: e.get(e.member, s.Id).Version, IdempotencyKey: key(), Reason: "x"})
	e.wantReason(err, ReasonAmountBelowPaid, "reverse a surcharge that was paid")
	// a set amount (correction) is not reversible; neither is a payment discount
	c := e.mustAdjust(e.member, e.get(e.member, b.Id), setAmount(AdjCorrection, 800_000))
	_, err = e.st.ReverseAdjustment(ctx, e.member, &billingv1.ReverseAdjustmentRequest{WorkspaceId: e.ws, AdjustmentId: c.Adjustment.Id, ExpectedVersion: c.Bill.Version, IdempotencyKey: key(), Reason: "x"})
	e.wantReason(err, ReasonAdjustmentNotReversible, "reverse a correction")
	pb := e.bill(e.member, 1_000_000)
	e.mustPay(e.member, pb.Id, 800_000, discountFixed(200_000))
	var padj string
	if err := e.pool.QueryRow(ctx, `SELECT id::text FROM billing_adjustments WHERE bill_id = $1::uuid AND payment_id IS NOT NULL`, pb.Id).Scan(&padj); err != nil {
		t.Fatal(err)
	}
	_, err = e.st.ReverseAdjustment(ctx, e.member, &billingv1.ReverseAdjustmentRequest{WorkspaceId: e.ws, AdjustmentId: padj, ExpectedVersion: e.get(e.member, pb.Id).Version, IdempotencyKey: key(), Reason: "x"})
	e.wantReason(err, ReasonAdjustmentNotReversible, "reverse a payment discount")
	// an adjustment of a bill the caller cannot see is not found
	_, err = e.st.ReverseAdjustment(ctx, e.other, &billingv1.ReverseAdjustmentRequest{WorkspaceId: e.ws, AdjustmentId: key(), ExpectedVersion: 1, IdempotencyKey: key(), Reason: "x"})
	e.wantReason(err, ReasonAdjustmentNotFound, "unknown adjustment")
	pp := e.bill(e.member, 1000, personal())
	pa := e.mustAdjust(e.member, pp, fixedDiscount(10))
	_, err = e.st.ReverseAdjustment(ctx, e.admin, &billingv1.ReverseAdjustmentRequest{WorkspaceId: e.ws, AdjustmentId: pa.Adjustment.Id, ExpectedVersion: pa.Bill.Version, IdempotencyKey: key(), Reason: "x"})
	e.wantReason(err, ReasonAdjustmentNotFound, "an adjustment of a personal bill")
}

func TestReplacingKeepsTheConstraints(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	d := e.mustAdjust(e.member, b, fixedDiscount(100_000))
	e.mustPay(e.member, b.Id, 850_000)
	cur := e.get(e.member, b.Id)
	// replace 100k by 200k: the new amount 800k is below the 850k paid, and nothing changes (one transaction)
	_, err := e.adjust(e.member, cur, func(req *billingv1.AdjustBillRequest) {
		req.ReplacesAdjustmentId = d.Adjustment.Id
		fixedDiscount(200_000)(req)
	}, "x")
	e.wantReason(err, ReasonAmountBelowPaid, "replace with a bigger discount")
	got := e.get(e.member, b.Id)
	if got.AmountMinor != 900_000 || got.DiscountMinor != 100_000 {
		t.Errorf("a refused replacement changed the bill: %+v", got)
	}
	if e.count(`SELECT count(*) FROM billing_adjustments WHERE bill_id = $1::uuid`, b.Id) != 1 {
		t.Error("a refused replacement left a reversal")
	}
}

func TestActualBilledSupersedesTheTemplateDiscount(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	tpl, err := e.st.CreateTemplate(ctx, e.member, e.templateReq(func(r *billingv1.CreateTemplateRequest) {
		r.AmountMinor = 1_000_000
		r.DefaultDiscount = &billingv1.Discount{Kind: DiscountKindPercent, Value: 300}
		r.Recurrence = &billingv1.Recurrence{Unit: "month", Every: 1, DayOfMonth: 20}
		r.StartOn = "2026-11-15"
	}))
	e.ok(err)
	bills, _ := e.st.ListBills(ctx, e.member, &billingv1.ListBillsRequest{WorkspaceId: e.ws, TemplateId: tpl.Template.Id})
	if len(bills.Bills) == 0 {
		t.Fatal("no period")
	}
	b := bills.Bills[0]
	if b.AmountMinor != 970_000 || b.ExpectedMinor != 1_000_000 {
		t.Fatalf("3%% of 1,000,000: %+v", b)
	}
	r := e.mustAdjust(e.member, b, setAmount(AdjActualBilled, 940_000))
	if r.Bill.AmountMinor != 940_000 || r.Bill.DiscountMinor != 0 {
		t.Errorf("actual billed: %+v", r.Bill)
	}
	list, _ := e.st.ListAdjustments(ctx, e.member, &billingv1.ListAdjustmentsRequest{WorkspaceId: e.ws, BillId: b.Id})
	if len(list.Adjustments) != 2 || list.Adjustments[0].SupersededAt == nil || !list.Adjustments[0].Provisional {
		t.Errorf("the template discount stays in the history, superseded: %+v", list.Adjustments)
	}
	// a superseded discount cannot be reversed
	_, err = e.st.ReverseAdjustment(ctx, e.member, &billingv1.ReverseAdjustmentRequest{WorkspaceId: e.ws, AdjustmentId: list.Adjustments[0].Id, ExpectedVersion: r.Bill.Version, IdempotencyKey: key(), Reason: "x"})
	e.wantReason(err, ReasonAdjustmentSuperseded, "reverse a superseded discount")
	_ = time.Now
}

func apperrorParam(err error, name string) string {
	var p map[string]string
	if ae := asApp(err); ae != nil {
		p = ae.Params
	}
	return p[name]
}
