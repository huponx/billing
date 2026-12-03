package store

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/huponx/billing/internal/status"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/financeclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

func TestPartialThenFullPayment(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000, inCategory(e.cats["electricity"]))
	r1 := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct))
	if r1.Operation.Status != OpCompleted || r1.Payment == nil || r1.Payment.State != "valid" || r1.Replayed {
		t.Fatalf("first payment: %+v", r1)
	}
	if r1.Bill.PaidMinor != 600_000 || r1.Bill.RemainingMinor != 400_000 || r1.Bill.Status != status.PartiallyPaid {
		t.Errorf("after 600k: %+v", r1.Bill)
	}
	r2 := e.mustPay(e.member, b.Id, 400_000, viaAccount(e.acct))
	if r2.Bill.PaidMinor != 1_000_000 || r2.Bill.RemainingMinor != 0 || r2.Bill.Status != status.Settled {
		t.Errorf("after 400k: %+v", r2.Bill)
	}
	if e.expenses() != 2 {
		t.Errorf("%d transactions, want 2", e.expenses())
	}
	// what Finance was sent: an expense of the cash amount, the category of the bill, the source of the payment
	for _, tr := range e.fin.Transactions() {
		if tr.Type != financev1.TransactionType_TRANSACTION_TYPE_EXPENSE || tr.AccountId != e.acct || tr.Source.GetType() != SourceBillPayment {
			t.Errorf("transaction: %+v", tr)
		}
		if len(tr.Splits) != 1 || tr.Splits[0].CategoryId != e.cats["electricity"] {
			t.Errorf("splits: %+v", tr.Splits)
		}
		if tr.Source.Id != r1.Payment.Id && tr.Source.Id != r2.Payment.Id {
			t.Errorf("the source %s is no payment", tr.Source.Id)
		}
	}
	// the sum is the truth
	if e.count(`SELECT count(*) FROM billing_bills b WHERE b.id = $1::uuid AND b.paid_minor = (SELECT SUM(amount_minor) FROM billing_payments WHERE bill_id = b.id AND state = 'valid')`, b.Id) != 1 {
		t.Error("paid_minor differs from the sum of the payments")
	}
	// settled: nothing more to pay
	_, err := e.pay(e.member, b.Id, 1)
	e.wantReason(err, ReasonNothingToPay, "pay a settled bill")
	if !has(e.list(e.member, "paid"), b.Id) || has(e.list(e.member, "unpaid"), b.Id) {
		t.Error("settled bill tabs")
	}
	d := e.detail(e.member, b.Id)
	if len(d.Payments) != 2 || len(d.Operations) != 2 {
		t.Errorf("payments %d operations %d", len(d.Payments), len(d.Operations))
	}
}

func TestReceivablePaymentIsIncomeAndFilesUnderTheDefaultCategory(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 300_000, receivable())
	e.mustPay(e.member, b.Id, 300_000, viaAccount(e.acct))
	trs := e.fin.Transactions()
	if len(trs) != 1 || trs[0].Type != financev1.TransactionType_TRANSACTION_TYPE_INCOME {
		t.Fatalf("transactions: %+v", trs)
	}
	if len(trs[0].Splits) != 1 || trs[0].Splits[0].CategoryId != e.cats["other_income"] {
		t.Errorf("a bill without a category files under other_income: %+v", trs[0].Splits)
	}
	p := e.bill(e.member, 100_000)
	e.mustPay(e.member, p.Id, 100_000, viaAccount(e.acct))
	for _, tr := range e.fin.Transactions() {
		if tr.AmountMinor == 100_000 && tr.Splits[0].CategoryId != e.cats["other"] {
			t.Errorf("payable without a category: %+v", tr.Splits)
		}
	}
}

func TestPaymentCannotExceedWhatIsLeft(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	e.mustPay(e.member, b.Id, 700_000)
	_, err := e.pay(e.member, b.Id, 300_001)
	e.wantReason(err, ReasonOverRemaining, "300001 of 300000")
	if got := apperror.From(err).Params["remaining_minor"]; got != "300000" {
		t.Errorf("remaining_minor %q", got)
	}
	e.mustPay(e.member, b.Id, 300_000)
	for _, amount := range []int64{0, -5} {
		_, err = e.pay(e.member, b.Id, amount)
		e.wantReason(err, ReasonInvalidField, "amount")
	}
}

func TestRetryWithTheSameKeyCreatesOneExpense(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	k := key()
	r1 := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct), withKey(k))
	r2 := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct), withKey(k))
	if !r2.Replayed || r2.Payment.Id != r1.Payment.Id || r2.Operation.Id != r1.Operation.Id {
		t.Errorf("replay: %+v", r2)
	}
	if e.expenses() != 1 || e.fin.Calls("CreateTransaction") != 1 {
		t.Errorf("%d transactions, %d creates", e.expenses(), e.fin.Calls("CreateTransaction"))
	}
	if got := e.get(e.member, b.Id); got.PaidMinor != 600_000 {
		t.Errorf("paid %d", got.PaidMinor)
	}
	// the same key with another request is refused
	_, err := e.pay(e.member, b.Id, 100_000, viaAccount(e.acct), withKey(k))
	e.wantReason(err, "key_reused", "same key, another amount")
	// two users may use the same key without meeting
	b2 := e.bill(e.other, 50_000)
	_, err = e.pay(e.other, b2.Id, 50_000, withKey(k))
	e.ok(err)
	// concurrent retries: one operation, one transaction
	b3 := e.bill(e.member, 1_000_000)
	k3 := key()
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.pay(e.member, b3.Id, 250_000, viaAccount(e.acct), withKey(k3)); err != nil {
				t.Errorf("concurrent retry: %v", err)
			}
		}()
	}
	wg.Wait()
	if got := e.get(e.member, b3.Id); got.PaidMinor != 250_000 {
		t.Errorf("concurrent retries paid %d", got.PaidMinor)
	}
	if e.expenses() != 2 {
		t.Errorf("%d transactions, want 2", e.expenses())
	}
}

func TestSlowFinanceHoldsNoLock(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	e.fin.Delay = func(call string) time.Duration {
		if call == "CreateTransaction" && e.fin.Calls("CreateTransaction") == 1 {
			return 800 * time.Millisecond
		}
		return 0
	}
	k := key()
	done := make(chan error, 1)
	go func() {
		_, err := e.pay(e.member, b.Id, 600_000, viaAccount(e.acct), withKey(k))
		done <- err
	}()
	e.waitReserved(e.member, k)

	// while Finance is slow: another payment of the same bill goes through at once (no lock is held)
	start := time.Now()
	r2, err := e.pay(e.admin, b.Id, 300_000)
	e.ok(err)
	if d := time.Since(start); d > 400*time.Millisecond {
		t.Errorf("the second payment waited %v for the slow Finance", d)
	}
	if r2.Bill.PaidMinor != 300_000 || r2.Bill.RemainingMinor != 100_000 {
		t.Errorf("second payment: paid %d remaining %d (600k stays reserved)", r2.Bill.PaidMinor, r2.Bill.RemainingMinor)
	}
	// the reservation still blocks more than what is left
	_, err = e.pay(e.admin, b.Id, 100_001)
	e.wantReason(err, ReasonOverRemaining, "over the remaining while 600k is reserved")
	if got := e.get(e.member, b.Id); got.RemainingMinor != 100_000 {
		t.Errorf("remaining %d", got.RemainingMinor)
	}
	e.ok(<-done)
	if got := e.get(e.member, b.Id); got.PaidMinor != 900_000 || got.RemainingMinor != 100_000 {
		t.Errorf("after the slow payment: %+v", got)
	}
}

func TestFinanceTimeoutLeavesTheOperationPending(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	e.fin.Delay = func(call string) time.Duration {
		if call == "CreateTransaction" {
			return 3 * time.Second
		}
		return 0
	}
	k := key()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err := e.st.RecordPayment(ctx, e.member, e.payReq(e.member, b.Id, 600_000, viaAccount(e.acct), withKey(k)))
	e.wantReason(err, ReasonFinanceUnavailable, "timeout")
	if e.opStatus(k) != OpPending {
		t.Errorf("operation %s, want PENDING", e.opStatus(k))
	}
	// the reservation holds: 400k is left, so 400,001 is refused, and 400k is accepted
	_, err = e.pay(e.admin, b.Id, 400_001)
	e.wantReason(err, ReasonOverRemaining, "over what is left of the reservation")
	e.fin.Delay = nil
	e.mustPay(e.admin, b.Id, 400_000)
	// the retry of the same key resumes; Finance is asked again with the same key and answers once
	r := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct), withKey(k))
	if r.Operation.Status != OpCompleted || r.Bill.PaidMinor != 1_000_000 {
		t.Errorf("resumed: %+v", r)
	}
	if e.expenses() != 1 {
		t.Errorf("%d transactions, want 1", e.expenses())
	}
}

func TestLostAnswerOfFinanceCompletesWithoutASecondExpense(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	failOnce := true
	e.fin.AfterCreate = func() error {
		if failOnce {
			failOnce = false
			return financeclient.Unavailable()
		}
		return nil
	}
	k := key()
	_, err := e.pay(e.member, b.Id, 600_000, viaAccount(e.acct), withKey(k))
	e.wantReason(err, ReasonFinanceUnavailable, "the answer was lost")
	if e.expenses() != 1 || e.opStatus(k) != OpPending {
		t.Fatalf("%d transactions, operation %s", e.expenses(), e.opStatus(k))
	}
	r := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct), withKey(k))
	if r.Operation.Status != OpCompleted || r.Bill.PaidMinor != 600_000 {
		t.Errorf("retry: %+v", r)
	}
	if e.expenses() != 1 {
		t.Errorf("%d transactions after the retry, want 1", e.expenses())
	}
}

func TestFinanceCreatedButStep3FailedIsCompletedByRetry(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	k := key()
	e.mustPay(e.member, b.Id, 1, viaAccount(e.acct)) // a first payment, so the bill has history
	_, err := e.pay(e.member, b.Id, 500_000, viaAccount(e.acct), withKey(k))
	e.ok(err)
	// simulate a crash between step 2 and step 3: put the operation back to FINANCE_POSTED and remove the payment
	e.tx(func(tx pgx.Tx) error {
		if _, err := tx.Exec(context.Background(), `DELETE FROM billing_payments WHERE operation_id = (SELECT id FROM billing_payment_operations WHERE idempotency_key = $1::uuid)`, k); err != nil {
			return err
		}
		if _, err := tx.Exec(context.Background(), `UPDATE billing_payment_operations SET status = 'FINANCE_POSTED' WHERE idempotency_key = $1::uuid`, k); err != nil {
			return err
		}
		_, err := recomputePaid(context.Background(), tx, b.Id)
		return err
	})
	if got := e.get(e.member, b.Id); got.PaidMinor != 1 || got.RemainingMinor != 1_000_000-1-500_000 {
		t.Fatalf("posted but not completed: %+v", got) // the reservation still counts
	}
	calls := e.fin.Calls("CreateTransaction")
	r := e.mustPay(e.member, b.Id, 500_000, viaAccount(e.acct), withKey(k))
	if r.Operation.Status != OpCompleted || r.Bill.PaidMinor != 500_001 {
		t.Errorf("retry: %+v", r)
	}
	if e.fin.Calls("CreateTransaction") != calls {
		t.Error("a posted operation asked Finance again")
	}
}

func TestACertainRefusalFailsTheOperationAndReleasesTheReservation(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	e.fin.Fail = func(call string) error {
		if call == "CreateTransaction" {
			return apperror.PermissionDenied("not your account").WithReason("account_not_writable")
		}
		return nil
	}
	k := key()
	_, err := e.pay(e.member, b.Id, 1_000_000, viaAccount(e.acct), withKey(k))
	e.wantReason(err, ReasonFinanceRejected, "refused for good")
	if got := apperror.From(err).Params["finance_reason"]; got != "account_not_writable" {
		t.Errorf("finance_reason %q", got)
	}
	if e.opStatus(k) != OpFailed {
		t.Errorf("operation %s", e.opStatus(k))
	}
	if got := e.get(e.member, b.Id); got.RemainingMinor != 1_000_000 || got.PaidMinor != 0 {
		t.Errorf("the reservation was not released: %+v", got)
	}
	if e.count(`SELECT count(*) FROM billing_payments WHERE bill_id = $1::uuid`, b.Id) != 0 || e.count(`SELECT count(*) FROM billing_adjustments WHERE bill_id = $1::uuid`, b.Id) != 0 {
		t.Error("a payment or an adjustment was left behind")
	}
	// the full amount can be paid now (cash), and the failed key keeps answering the refusal
	e.fin.Fail = nil
	e.mustPay(e.member, b.Id, 1_000_000)
	_, err = e.pay(e.member, b.Id, 1_000_000, viaAccount(e.acct), withKey(k))
	e.wantReason(err, ReasonFinanceRejected, "the failed key")
	ops, err := e.st.ListPaymentOperations(context.Background(), e.member, &billingv1.ListPaymentOperationsRequest{WorkspaceId: e.ws})
	e.ok(err)
	if len(ops.Operations) != 1 || ops.Operations[0].Status != OpFailed {
		t.Errorf("failed operations: %+v", ops.Operations)
	}
}

func TestAPaymentWithoutAnAccountCompletesInOneTransaction(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 500_000)
	base := e.fin.Calls("ListCategories")
	r := e.mustPay(e.member, b.Id, 500_000)
	if r.Operation.Status != OpCompleted || r.Payment.AccountId != "" || r.Bill.Status != status.Settled {
		t.Errorf("%+v", r)
	}
	if e.fin.Calls("GetAccount")+e.fin.Calls("CreateTransaction")+e.fin.Calls("ListCategories")-base != 0 {
		t.Error("a payment without an account called Finance")
	}
}

func TestStalePendingOperationsNeedReconciliation(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 500_000)
	e.fin.Fail = func(call string) error {
		if call == "CreateTransaction" {
			return financeclient.Unavailable()
		}
		return nil
	}
	k := key()
	_, err := e.pay(e.member, b.Id, 200_000, viaAccount(e.acct), withKey(k))
	e.wantReason(err, ReasonFinanceUnavailable, "pending")
	stale, err := e.st.MarkStaleOperations(context.Background())
	e.ok(err)
	if n := len(stale); n != 0 || e.opStatus(k) != OpPending {
		t.Errorf("a young operation was moved: %d %s", n, e.opStatus(k))
	}
	e.tx(func(tx pgx.Tx) error {
		_, err := tx.Exec(context.Background(), `UPDATE billing_payment_operations SET updated_at = now() - interval '20 minutes' WHERE idempotency_key = $1::uuid`, k)
		return err
	})
	stale, err = e.st.MarkStaleOperations(context.Background())
	e.ok(err)
	if len(stale) < 1 || e.opStatus(k) != OpReconciliation {
		t.Fatalf("%d %s", len(stale), e.opStatus(k))
	}
	var mine *StaleOperation // the call is not scoped: other tests may have operations of their own
	for i := range stale {
		if stale[i].BillID == b.Id {
			mine = &stale[i]
		}
	}
	if mine == nil || mine.WorkspaceID != e.ws || mine.CreatedBy != e.member.UserID || mine.OperationID == "" || mine.PaymentID == "" {
		t.Errorf("the moved operation is not described: %+v", mine)
	}
	// still reserved, shown for attention, and the retry with the same key settles it
	if got := e.get(e.member, b.Id); got.RemainingMinor != 300_000 || got.NeedsAttentionCount != 1 {
		t.Errorf("%+v", got)
	}
	rev, err := e.st.ListReviews(context.Background(), e.member, &billingv1.ListReviewsRequest{WorkspaceId: e.ws})
	e.ok(err)
	if len(rev.Items) != 1 || rev.Items[0].Operation == nil {
		t.Errorf("reviews: %+v", rev.Items)
	}
	e.fin.Fail = nil
	r := e.mustPay(e.member, b.Id, 200_000, viaAccount(e.acct), withKey(k))
	if r.Operation.Status != OpCompleted || e.expenses() != 1 {
		t.Errorf("%+v, %d transactions", r.Operation, e.expenses())
	}
}

func TestVoidPaymentDeletesTheTransactionFirst(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000)
	p := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct))
	// Finance refuses (unknown outcome): the payment stays valid
	e.fin.Fail = func(call string) error {
		if call == "DeleteTransaction" {
			return financeclient.Unavailable()
		}
		return nil
	}
	_, err := e.st.VoidPayment(ctx, e.member, &billingv1.VoidPaymentRequest{WorkspaceId: e.ws, PaymentId: p.Payment.Id})
	e.wantReason(err, ReasonFinanceUnavailable, "void while Finance is down")
	if got := e.get(e.member, b.Id); got.PaidMinor != 600_000 {
		t.Errorf("paid %d", got.PaidMinor)
	}
	e.fin.Fail = nil
	v, err := e.st.VoidPayment(ctx, e.member, &billingv1.VoidPaymentRequest{WorkspaceId: e.ws, PaymentId: p.Payment.Id, Reason: "wrong account"})
	e.ok(err)
	if v.Payment.State != "voided" || v.Payment.VoidReason != "user" || v.Bill.PaidMinor != 0 || v.Bill.Status != status.Upcoming {
		t.Errorf("void: %+v / %+v", v.Payment, v.Bill)
	}
	if tr := e.fin.Transaction(p.Payment.FinanceTransactionId); tr == nil || !tr.Voided {
		t.Error("the transaction was not voided at Finance")
	}
	// again: nothing changes
	v2, err := e.st.VoidPayment(ctx, e.member, &billingv1.VoidPaymentRequest{WorkspaceId: e.ws, PaymentId: p.Payment.Id})
	e.ok(err)
	if v2.Bill.Version != v.Bill.Version {
		t.Error("a second void changed the bill")
	}
	// the Finance event that follows our own void changes nothing
	e.feed(0)
	if got := e.get(e.member, b.Id); got.PaidMinor != 0 {
		t.Errorf("after the events: %+v", got)
	}
	// a Finance that no longer knows the transaction does not block the void
	p2 := e.mustPay(e.member, b.Id, 100_000, viaAccount(e.acct))
	e.fin.Remove(p2.Payment.FinanceTransactionId)
	_, err = e.st.VoidPayment(ctx, e.member, &billingv1.VoidPaymentRequest{WorkspaceId: e.ws, PaymentId: p2.Payment.Id})
	e.ok(err)
	// somebody who may not write the bill cannot void
	p3 := e.mustPay(e.member, b.Id, 100_000)
	stranger := e.join("stranger", "member")
	_, err = e.st.VoidPayment(ctx, stranger, &billingv1.VoidPaymentRequest{WorkspaceId: e.ws, PaymentId: p3.Payment.Id})
	e.wantReason(err, ReasonNotAllowed, "a stranger voids")
}

func TestPaidMinorIsAlwaysTheSum(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000)
	p1 := e.mustPay(e.member, b.Id, 300_000)
	p2 := e.mustPay(e.member, b.Id, 200_000)
	// corrupt the cache: the next change recomputes it by SUM instead of adding up
	e.tx(func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE billing_bills SET paid_minor = 999 WHERE id = $1::uuid`, b.Id)
		return err
	})
	_, err := e.st.VoidPayment(ctx, e.member, &billingv1.VoidPaymentRequest{WorkspaceId: e.ws, PaymentId: p1.Payment.Id})
	e.ok(err)
	if got := e.get(e.member, b.Id); got.PaidMinor != 200_000 {
		t.Errorf("paid %d, want 200000", got.PaidMinor)
	}
	_ = p2
}
