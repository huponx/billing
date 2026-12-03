package store

import (
	"context"
	"testing"

	"github.com/huponx/billing/internal/status"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/financeclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
)

func TestPaymentLevelFixedDiscountSettlesTheBillAndFinanceSeesOnlyTheCash(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	r := e.mustPay(e.member, b.Id, 800_000, discountFixed(200_000), viaAccount(e.acct))
	if r.Bill.AmountMinor != 800_000 || r.Bill.PaidMinor != 800_000 || r.Bill.RemainingMinor != 0 || r.Bill.Status != status.Settled || r.Bill.DiscountMinor != 200_000 {
		t.Fatalf("bill: %+v", r.Bill)
	}
	if r.Payment.AmountMinor != 800_000 || r.Payment.DiscountMinor != 200_000 || r.Operation.DiscountMinor != 200_000 || r.Operation.Discount.Kind != DiscountKindFixed {
		t.Errorf("payment %+v operation %+v", r.Payment, r.Operation)
	}
	trs := e.fin.Transactions()
	if len(trs) != 1 || trs[0].AmountMinor != 800_000 {
		t.Fatalf("Finance received %+v, want one transaction of 800000", trs)
	}
	// the adjustment is the payment's
	var n int
	var delta int64
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*), COALESCE(sum(delta_minor), 0) FROM billing_adjustments WHERE bill_id = $1::uuid AND payment_id = $2::uuid AND origin = 'payment' AND adjustment_type = 'discount_fixed'`,
		b.Id, r.Payment.Id).Scan(&n, &delta); err != nil {
		t.Fatal(err)
	}
	if n != 1 || delta != -200_000 {
		t.Errorf("payment adjustments: %d, delta %d", n, delta)
	}
	if !has(e.list(e.member, "paid"), b.Id) || has(e.list(e.member, "unpaid"), b.Id) {
		t.Error("the filters Paid/Unpaid")
	}
	// the report shows the discount apart
	rep, err := e.st.GetReport(context.Background(), e.member, &billingv1.GetReportRequest{WorkspaceId: e.ws, Month: "2026-11"})
	e.ok(err)
	if len(rep.Discounts) != 1 || rep.Discounts[0].DiscountMinor != 200_000 || rep.Discounts[0].Currency != vnd || rep.Discounts[0].Direction != DirectionPayable {
		t.Errorf("discounts: %+v", rep.Discounts)
	}
	if len(rep.Payable) != 1 || rep.Payable[0].TotalMinor != 800_000 || rep.Payable[0].PaidMinor != 800_000 {
		t.Errorf("the spending is the net amount: %+v", rep.Payable)
	}
}

func TestPaymentLevelPercentIsOfWhatIsLeftBeforeThePayment(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	e.mustPay(e.member, b.Id, 400_000)
	// 10% of the 600k left is 60k: pay 540k with it and settle
	r := e.mustPay(e.member, b.Id, 540_000, discountPercent(1000))
	if r.Operation.DiscountMinor != 60_000 || r.Bill.AmountMinor != 940_000 || r.Bill.PaidMinor != 940_000 || r.Bill.Status != status.Settled {
		t.Errorf("%+v / %+v", r.Operation, r.Bill)
	}
	var bp int64
	if err := e.pool.QueryRow(context.Background(), `SELECT percent_bp FROM billing_adjustments WHERE payment_id = $1::uuid`, r.Payment.Id).Scan(&bp); err != nil || bp != 1000 {
		t.Errorf("percent_bp %d %v", bp, err)
	}
	// each payment has its own discount
	c := e.bill(e.member, 1_000_000)
	p1 := e.mustPay(e.member, c.Id, 380_000, discountPercent(500)) // 5% of 1,000,000 = 50k: 430k settled of it? 380+50 = 430
	p2 := e.mustPay(e.member, c.Id, 513_000, discountPercent(1000))
	// after p1 amount 950k, paid 380k, left 570k; 10% of 570k = 57k; 513k + 57k = 570k
	if p1.Operation.DiscountMinor != 50_000 || p2.Operation.DiscountMinor != 57_000 || p2.Bill.Status != status.Settled || p2.Bill.AmountMinor != 893_000 {
		t.Errorf("p1 %+v p2 %+v bill %+v", p1.Operation, p2.Operation, p2.Bill)
	}
	// too much: the discount counts against what is left
	d := e.bill(e.member, 1_000_000)
	_, err := e.pay(e.member, d.Id, 900_001, discountFixed(100_000))
	e.wantReason(err, ReasonOverRemaining, "900001 + 100000")
	_, err = e.pay(e.member, d.Id, 100, discountPercent(0))
	e.wantReason(err, ReasonDiscountInvalid, "0 percent")
	_, err = e.pay(e.member, d.Id, 100, discountPercent(10_000))
	e.wantReason(err, ReasonDiscountInvalid, "100 percent")
	_, err = e.pay(e.member, d.Id, 100, discountFixed(-1))
	e.wantReason(err, ReasonDiscountInvalid, "negative")
	small := e.bill(e.member, 5)
	_, err = e.pay(e.member, small.Id, 1, discountPercent(1))
	e.wantReason(err, ReasonDiscountZero, "a discount that rounds to nothing")
}

func TestFinanceRefusingLeavesNoAdjustment(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	e.fin.Fail = func(call string) error {
		if call == "CreateTransaction" {
			return apperror.FailedPrecondition("no").WithReason("refused")
		}
		return nil
	}
	k := key()
	_, err := e.pay(e.member, b.Id, 800_000, discountFixed(200_000), viaAccount(e.acct), withKey(k))
	e.wantReason(err, ReasonFinanceRejected, "refused")
	got := e.get(e.member, b.Id)
	if got.AmountMinor != 1_000_000 || got.PaidMinor != 0 || got.RemainingMinor != 1_000_000 || got.DiscountMinor != 0 {
		t.Errorf("%+v", got)
	}
	if e.count(`SELECT count(*) FROM billing_adjustments WHERE bill_id = $1::uuid`, b.Id) != 0 {
		t.Error("an adjustment was written for a payment that never happened")
	}
}

func TestReservationHoldsAmountAndDiscount(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	e.fin.Fail = func(call string) error {
		if call == "CreateTransaction" {
			return financeclient.Unavailable()
		}
		return nil
	}
	_, err := e.pay(e.member, b.Id, 700_000, discountFixed(200_000), viaAccount(e.acct))
	e.wantReason(err, ReasonFinanceUnavailable, "pending")
	got := e.get(e.member, b.Id)
	if got.RemainingMinor != 100_000 || got.AmountMinor != 1_000_000 {
		t.Errorf("700k + 200k held: %+v", got)
	}
	_, err = e.pay(e.admin, b.Id, 100_001)
	e.wantReason(err, ReasonOverRemaining, "over the 100k left")
	e.mustPay(e.admin, b.Id, 100_000)
	// the discount still comes: amount 800k after the pending payment completes? it completes later; here the bill is 100k paid
	if g := e.get(e.member, b.Id); g.PaidMinor != 100_000 {
		t.Errorf("%+v", g)
	}
}

func TestVoidingAPaymentGivesTheDiscountBack(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000)
	r := e.mustPay(e.member, b.Id, 800_000, discountFixed(200_000), viaAccount(e.acct))
	v, err := e.st.VoidPayment(ctx, e.member, &billingv1.VoidPaymentRequest{WorkspaceId: e.ws, PaymentId: r.Payment.Id})
	e.ok(err)
	if v.Bill.AmountMinor != 1_000_000 || v.Bill.PaidMinor != 0 || v.Bill.DiscountMinor != 0 || v.Bill.Status == status.Settled || v.Bill.RemainingMinor != 1_000_000 {
		t.Fatalf("after the void: %+v", v.Bill)
	}
	if !has(e.list(e.member, "unpaid"), b.Id) || has(e.list(e.member, "paid"), b.Id) {
		t.Error("filters after the void")
	}
	adjs, _ := e.st.ListAdjustments(ctx, e.member, &billingv1.ListAdjustmentsRequest{WorkspaceId: e.ws, BillId: b.Id})
	if len(adjs.Adjustments) != 2 || adjs.Adjustments[1].AdjustmentType != AdjReversal || adjs.Adjustments[1].DeltaMinor != 200_000 || adjs.Adjustments[1].Reason != "payment_voided" || !adjs.Adjustments[0].Reversed {
		t.Errorf("history: %+v", adjs.Adjustments)
	}
	// the same void by Finance (events) does nothing more
	e.feed(0)
	if g := e.get(e.member, b.Id); g.AmountMinor != 1_000_000 || e.count(`SELECT count(*) FROM billing_adjustments WHERE bill_id = $1::uuid`, b.Id) != 2 {
		t.Errorf("%+v", g)
	}
	// a void by Finance reverses the discount too
	c := e.bill(e.member, 1_000_000)
	rc := e.mustPay(e.member, c.Id, 800_000, discountFixed(200_000), viaAccount(e.acct))
	e.fin.Void(rc.Payment.FinanceTransactionId)
	e.feed(0)
	if g := e.get(e.member, c.Id); g.AmountMinor != 1_000_000 || g.PaidMinor != 0 || g.DiscountMinor != 0 {
		t.Errorf("after the void in Finance: %+v", g)
	}
	// and paying again with a new discount works
	again := e.mustPay(e.member, c.Id, 900_000, discountFixed(100_000))
	if again.Bill.Status != status.Settled || again.Bill.AmountMinor != 900_000 {
		t.Errorf("%+v", again.Bill)
	}
}

func TestRestoredPaymentGetsItsDiscountBackOrGoesToReview(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// restore: the discount is applied again
	b := e.bill(e.member, 1_000_000)
	r := e.mustPay(e.member, b.Id, 800_000, discountFixed(200_000), viaAccount(e.acct))
	cur := e.feed(0)
	e.fin.Void(r.Payment.FinanceTransactionId)
	cur = e.feed(cur)
	if g := e.get(e.member, b.Id); g.PaidMinor != 0 || g.AmountMinor != 1_000_000 {
		t.Fatalf("voided: %+v", g)
	}
	e.fin.Restore(r.Payment.FinanceTransactionId)
	cur = e.feed(cur)
	g := e.get(e.member, b.Id)
	if g.PaidMinor != 800_000 || g.AmountMinor != 800_000 || g.Status != status.Settled || g.NeedsAttentionCount != 0 {
		t.Errorf("restored: %+v", g)
	}
	// conflict: the bill took another payment meanwhile; the restored payment fits without its discount but not with it
	c := e.bill(e.member, 1_000_000)
	rc := e.mustPay(e.member, c.Id, 800_000, discountFixed(200_000), viaAccount(e.acct))
	cur = e.feed(cur)
	e.fin.Void(rc.Payment.FinanceTransactionId)
	cur = e.feed(cur)
	e.mustPay(e.member, c.Id, 150_000) // 150k paid of 1,000,000
	e.fin.Restore(rc.Payment.FinanceTransactionId)
	e.feed(cur)
	pays, _ := e.st.ListPayments(ctx, e.member, &billingv1.ListPaymentsRequest{WorkspaceId: e.ws, BillId: c.Id})
	var back *billingv1.Payment
	for _, p := range pays.Payments {
		if p.Id == rc.Payment.Id {
			back = p
		}
	}
	if back.State != "voided" || back.ReviewReason != "discount_conflict" {
		t.Errorf("conflict: %+v", back)
	}
	if g := e.get(e.member, c.Id); g.AmountMinor != 1_000_000 || g.PaidMinor != 150_000 || g.NeedsAttentionCount != 1 {
		t.Errorf("%+v", g)
	}
	_ = financev1.TransactionType_TRANSACTION_TYPE_EXPENSE
}
