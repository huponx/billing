package store

import (
	"context"
	"testing"

	"github.com/huponx/billing/internal/status"
	"github.com/huponx/gocommon/financeclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
)

func src(paymentID string) *financev1.TransactionSource {
	return &financev1.TransactionSource{Type: SourceBillPayment, Id: paymentID}
}

func (e *tenv) payment(a Actor, billID, paymentID string) *billingv1.Payment {
	e.t.Helper()
	r, err := e.st.ListPayments(context.Background(), a, &billingv1.ListPaymentsRequest{WorkspaceId: a.WorkspaceID, BillId: billID})
	e.ok(err)
	for _, p := range r.Payments {
		if p.Id == paymentID {
			return p
		}
	}
	e.t.Fatalf("payment %s not found", paymentID)
	return nil
}

func TestFinanceVoidAndValidRestore(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	p1 := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct))
	cur := e.feed(0) // the created event: the payment is already complete, nothing changes
	if g := e.get(e.member, b.Id); g.PaidMinor != 600_000 {
		t.Fatalf("created event: %+v", g)
	}
	e.fin.Actor = e.member.UserID // the user who voids and restores in Finance
	e.fin.Void(p1.Payment.FinanceTransactionId)
	cur = e.feed(cur)
	g := e.get(e.member, b.Id)
	p := e.payment(e.member, b.Id, p1.Payment.Id)
	e.auditActor(t, b.Id, ActionPaymentFinanceVoid)
	if p.State != "voided" || p.VoidReason != "finance_voided" || g.PaidMinor != 0 || g.Status != status.Upcoming {
		t.Errorf("voided in Finance: %+v / %+v", p, g)
	}
	// applying it twice changes nothing
	v := g.Version
	e.feed(0)
	e.feed(0)
	if e.get(e.member, b.Id).Version != v {
		t.Error("the same events changed the bill again")
	}
	// the restore is valid: nothing else was paid, same account, amount, currency
	e.fin.Restore(p1.Payment.FinanceTransactionId)
	e.feed(cur)
	g = e.get(e.member, b.Id)
	p = e.payment(e.member, b.Id, p1.Payment.Id)
	if p.State != "valid" || p.VoidReason != "" || p.ReviewReason != "" || g.PaidMinor != 600_000 || g.Status != status.PartiallyPaid || g.NeedsAttentionCount != 0 {
		t.Errorf("restored: %+v / %+v", p, g)
	}
	e.auditActor(t, b.Id, ActionPaymentRestored)
}

// auditActor checks that the audit row of an action on the bill names the user Finance says did it.
func (e *tenv) auditActor(t *testing.T, billID, action string) {
	t.Helper()
	var actor string
	if err := e.pool.QueryRow(context.Background(), `SELECT COALESCE(actor_id::text, '') FROM billing_audit WHERE bill_id = $1::uuid AND action = $2 ORDER BY id DESC LIMIT 1`,
		billID, action).Scan(&actor); err != nil {
		t.Fatalf("audit %s: %v", action, err)
	}
	if actor != e.member.UserID {
		t.Errorf("audit %s actor = %q, want %q", action, actor, e.member.UserID)
	}
}

func TestRestoreThatOverpaysGoesToReview(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000)
	p1 := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct))
	cur := e.feed(0)
	e.fin.Void(p1.Payment.FinanceTransactionId)
	cur = e.feed(cur)
	p3 := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct))
	cur = e.feed(cur)
	e.fin.Restore(p1.Payment.FinanceTransactionId)
	cur = e.feed(cur) // 600k + 600k = 1.2M of 1M
	p := e.payment(e.member, b.Id, p1.Payment.Id)
	g := e.get(e.member, b.Id)
	if p.State != "voided" || p.ReviewReason != "over_amount" || g.PaidMinor != 600_000 || g.NeedsAttentionCount != 1 {
		t.Fatalf("%+v / %+v", p, g)
	}
	// the review shows in the list, the overview and the bill
	rv, err := e.st.ListReviews(ctx, e.member, &billingv1.ListReviewsRequest{WorkspaceId: e.ws})
	e.ok(err)
	if len(rv.Items) != 1 || rv.Items[0].Payment.Id != p1.Payment.Id || rv.Items[0].Bill.Id != b.Id {
		t.Errorf("reviews: %+v", rv.Items)
	}
	ov, _ := e.st.GetOverview(ctx, e.member, &billingv1.GetOverviewRequest{WorkspaceId: e.ws})
	if ov.NeedsAttentionCount != 1 {
		t.Errorf("overview attention %d", ov.NeedsAttentionCount)
	}
	// the same event again keeps one review (and one audit row)
	before := e.count(`SELECT count(*) FROM billing_audit WHERE action = 'payment.review' AND bill_id = $1::uuid`, b.Id)
	e.fin.Restore(p1.Payment.FinanceTransactionId) // already active: no new event
	if after := e.count(`SELECT count(*) FROM billing_audit WHERE action = 'payment.review' AND bill_id = $1::uuid`, b.Id); after != before || before != 1 {
		t.Errorf("review audit rows %d -> %d", before, after)
	}

	// accept: still over: refused with the reason; after the other payment is voided it takes the payment back
	_, err = e.st.ResolvePayment(ctx, e.member, &billingv1.ResolvePaymentRequest{WorkspaceId: e.ws, PaymentId: p1.Payment.Id, Decision: "accept"})
	e.wantReason(err, ReasonCannotRestore, "accept while it still overpays")
	if got := apperrorParam(err, "review_reason"); got != "over_amount" {
		t.Errorf("review_reason %q", got)
	}
	_, err = e.st.VoidPayment(ctx, e.member, &billingv1.VoidPaymentRequest{WorkspaceId: e.ws, PaymentId: p3.Payment.Id})
	e.ok(err)
	res, err := e.st.ResolvePayment(ctx, e.member, &billingv1.ResolvePaymentRequest{WorkspaceId: e.ws, PaymentId: p1.Payment.Id, Decision: "accept"})
	e.ok(err)
	if res.Payment.State != "valid" || res.Payment.ReviewReason != "" || res.Bill.PaidMinor != 600_000 || res.Bill.NeedsAttentionCount != 0 {
		t.Errorf("accepted: %+v / %+v", res.Payment, res.Bill)
	}
	_, err = e.st.ResolvePayment(ctx, e.member, &billingv1.ResolvePaymentRequest{WorkspaceId: e.ws, PaymentId: p1.Payment.Id, Decision: "accept"})
	e.wantReason(err, ReasonPaymentNotInReview, "nothing to decide any more")
	e.feed(cur)
}

func TestResolveRejectDeletesTheTransaction(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000)
	p1 := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct))
	cur := e.feed(0)
	e.fin.Void(p1.Payment.FinanceTransactionId)
	cur = e.feed(cur)
	e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct))
	cur = e.feed(cur)
	e.fin.Restore(p1.Payment.FinanceTransactionId)
	cur = e.feed(cur)
	if p := e.payment(e.member, b.Id, p1.Payment.Id); p.ReviewReason != "over_amount" {
		t.Fatalf("%+v", p)
	}
	if tr := e.fin.Transaction(p1.Payment.FinanceTransactionId); tr.Voided {
		t.Fatal("restored in Finance")
	}
	_, err := e.st.ResolvePayment(ctx, e.member, &billingv1.ResolvePaymentRequest{WorkspaceId: e.ws, PaymentId: p1.Payment.Id, Decision: "maybe"})
	e.wantReason(err, ReasonInvalidDecision, "decision")
	res, err := e.st.ResolvePayment(ctx, e.member, &billingv1.ResolvePaymentRequest{WorkspaceId: e.ws, PaymentId: p1.Payment.Id, Decision: "reject"})
	e.ok(err)
	if res.Payment.State != "voided" || res.Payment.ReviewReason != "" || res.Bill.NeedsAttentionCount != 0 || res.Bill.PaidMinor != 600_000 {
		t.Errorf("rejected: %+v / %+v", res.Payment, res.Bill)
	}
	if tr := e.fin.Transaction(p1.Payment.FinanceTransactionId); !tr.Voided {
		t.Error("the transaction was not voided at Finance")
	}
	e.feed(cur) // the void event finds the payment voided and the review closed
	if p := e.payment(e.member, b.Id, p1.Payment.Id); p.State != "voided" || p.ReviewReason != "" {
		t.Errorf("%+v", p)
	}
	// somebody who may not write cannot resolve
	stranger := e.join("stranger", "member")
	_, err = e.st.ResolvePayment(ctx, stranger, &billingv1.ResolvePaymentRequest{WorkspaceId: e.ws, PaymentId: p1.Payment.Id, Decision: "reject"})
	e.wantReason(err, ReasonNotAllowed, "a stranger resolves")
}

func TestEachMismatchOfARestoreGoesToReview(t *testing.T) {
	e := newEnv(t)
	otherAccount := e.account(vnd, true)
	cases := []struct {
		name   string
		reason string
		mutate func(tr *financev1.Transaction)
	}{
		{"currency", "currency_mismatch", func(tr *financev1.Transaction) { tr.Currency = "USD" }},
		{"account", "account_mismatch", func(tr *financev1.Transaction) { tr.AccountId = otherAccount }},
		{"amount", "amount_mismatch", func(tr *financev1.Transaction) { tr.AmountMinor = 650_000 }},
		{"type", "source_mismatch", func(tr *financev1.Transaction) { tr.Type = financev1.TransactionType_TRANSACTION_TYPE_INCOME }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b := e.bill(e.member, 1_000_000)
			p := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct))
			cur := e.feed(0)
			e.fin.Void(p.Payment.FinanceTransactionId)
			cur = e.feed(cur)
			e.fin.Mutate(p.Payment.FinanceTransactionId, c.mutate)
			e.fin.Restore(p.Payment.FinanceTransactionId)
			e.feed(cur)
			got := e.payment(e.member, b.Id, p.Payment.Id)
			if got.State != "voided" || got.ReviewReason != c.reason {
				t.Errorf("%+v, want review %s", got, c.reason)
			}
			if g := e.get(e.member, b.Id); g.PaidMinor != 0 || g.NeedsAttentionCount != 1 {
				t.Errorf("%+v", g)
			}
		})
	}
	// other workspace, other source, no transaction: straight through ApplyFinanceState
	b := e.bill(e.member, 1_000_000)
	p := e.mustPay(e.member, b.Id, 600_000, viaAccount(e.acct))
	e.fin.Void(p.Payment.FinanceTransactionId)
	e.feed(0)
	snap := func(mod func(*financev1.TransactionSnapshot)) *financev1.TransactionSnapshot {
		s := &financev1.TransactionSnapshot{WorkspaceId: e.ws, TransactionId: p.Payment.FinanceTransactionId, AccountId: e.acct, Type: financev1.TransactionType_TRANSACTION_TYPE_EXPENSE,
			AmountMinor: 600_000, Currency: vnd, Active: true}
		mod(s)
		return s
	}
	ctx := context.Background()
	out, err := e.st.ApplyFinanceState(ctx, FinanceRestored, src(p.Payment.Id), snap(func(s *financev1.TransactionSnapshot) { s.WorkspaceId = key() }))
	e.ok(err)
	if got := e.payment(e.member, b.Id, p.Payment.Id); out != OutcomeReview || got.ReviewReason != "source_mismatch" {
		t.Errorf("other workspace: %s %+v", out, got)
	}
	out, err = e.st.ApplyFinanceState(ctx, FinanceRestored, src(p.Payment.Id), snap(func(s *financev1.TransactionSnapshot) { s.TransactionId = key() }))
	e.ok(err)
	if got := e.payment(e.member, b.Id, p.Payment.Id); out != OutcomeReview || got.ReviewReason != "source_mismatch" {
		t.Errorf("other transaction: %s %+v", out, got)
	}
	// a snapshot read by the reconciliation says there is no transaction: nothing is restored; a voided payment loses its review
	out, err = e.st.ApplyFinanceState(ctx, FinanceState, src(p.Payment.Id), nil)
	e.ok(err)
	if got := e.payment(e.member, b.Id, p.Payment.Id); got.State != "voided" || got.ReviewReason != "" {
		t.Errorf("missing, voided payment: %s %+v", out, got)
	}
	// a valid payment whose transaction vanished (a restored Finance database) is flagged, once
	v := e.bill(e.member, 1_000_000)
	pv := e.mustPay(e.member, v.Id, 100_000, viaAccount(e.acct))
	out, err = e.st.ApplyFinanceState(ctx, FinanceState, src(pv.Payment.Id), nil)
	e.ok(err)
	if got := e.payment(e.member, v.Id, pv.Payment.Id); out != OutcomeReview || got.State != "valid" || got.ReviewReason != "transaction_missing" {
		t.Errorf("missing, valid payment: %s %+v", out, got)
	}
	out, _ = e.st.ApplyFinanceState(ctx, FinanceState, src(pv.Payment.Id), nil)
	if out != OutcomeNoop {
		t.Errorf("the second time: %s", out)
	}
	// then the transaction is there again: the review closes
	out, err = e.st.ApplyFinanceState(ctx, FinanceState, src(pv.Payment.Id), snap(func(s *financev1.TransactionSnapshot) {
		s.TransactionId = pv.Payment.FinanceTransactionId
		s.AmountMinor = 100_000
	}))
	e.ok(err)
	if got := e.payment(e.member, v.Id, pv.Payment.Id); got.ReviewReason != "" || got.State != "valid" {
		t.Errorf("found again: %s %+v", out, got)
	}
	// a payment of a source nobody knows is an orphan; anything that is not a bill payment is ignored
	out, err = e.st.ApplyFinanceState(ctx, FinanceCreated, src(key()), snap(func(*financev1.TransactionSnapshot) {}))
	e.ok(err)
	if out != OutcomeOrphan {
		t.Errorf("orphan: %s", out)
	}
	out, _ = e.st.ApplyFinanceState(ctx, FinanceCreated, &financev1.TransactionSource{Type: "OTHER", Id: key()}, snap(func(*financev1.TransactionSnapshot) {}))
	if out != OutcomeNoop {
		t.Errorf("other source type: %s", out)
	}
	h, err := e.st.HasPaymentOrOperation(ctx, p.Payment.Id)
	e.ok(err)
	if !h {
		t.Error("HasPaymentOrOperation")
	}
}

func TestACreatedEventCompletesAnOperationNobodyCameBackFor(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	e.fin.AfterCreate = func() error { return financeclient.Unavailable() }
	k := key()
	_, err := e.pay(e.member, b.Id, 800_000, discountFixed(200_000), viaAccount(e.acct), withKey(k))
	e.wantReason(err, ReasonFinanceUnavailable, "lost answer")
	if e.opStatus(k) != OpPending || e.get(e.member, b.Id).PaidMinor != 0 {
		t.Fatal("the operation should be pending")
	}
	// the worker: no user token, only the event
	e.feed(0)
	g := e.get(e.member, b.Id)
	if e.opStatus(k) != OpCompleted || g.PaidMinor != 800_000 || g.AmountMinor != 800_000 || g.Status != status.Settled {
		t.Errorf("completed by the event: %s %+v", e.opStatus(k), g)
	}
	// the caller's retry now only reads
	e.fin.AfterCreate = nil
	calls := e.fin.Calls("CreateTransaction")
	r := e.mustPay(e.member, b.Id, 800_000, discountFixed(200_000), viaAccount(e.acct), withKey(k))
	if !r.Replayed || r.Operation.Status != OpCompleted || e.fin.Calls("CreateTransaction") != calls || e.expenses() != 1 {
		t.Errorf("%+v", r)
	}
}

func TestAnEventThatDoesNotMatchTheOperationNeedsReconciliation(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	e.fin.AfterCreate = func() error { return financeclient.Unavailable() }
	k := key()
	_, _ = e.pay(e.member, b.Id, 500_000, viaAccount(e.acct), withKey(k))
	tr := e.fin.Transactions()[0]
	// the created event says 400k where the operation holds 500k
	_, err := e.st.ApplyFinanceState(context.Background(), FinanceCreated, tr.Source, &financev1.TransactionSnapshot{WorkspaceId: e.ws, TransactionId: tr.Id,
		AccountId: e.acct, Type: tr.Type, AmountMinor: 400_000, Currency: vnd, Active: true})
	e.ok(err)
	if e.opStatus(k) != OpReconciliation {
		t.Errorf("operation %s", e.opStatus(k))
	}
	if g := e.get(e.member, b.Id); g.PaidMinor != 0 || g.RemainingMinor != 500_000 || g.NeedsAttentionCount != 1 {
		t.Errorf("%+v", g)
	}
}

func TestFinanceVoidingBeforeTheOperationCompletedAbandonsIt(t *testing.T) {
	e := newEnv(t)
	b := e.bill(e.member, 1_000_000)
	e.fin.AfterCreate = func() error { return financeclient.Unavailable() }
	k := key()
	_, _ = e.pay(e.member, b.Id, 500_000, viaAccount(e.acct), withKey(k))
	e.fin.Void(e.fin.Transactions()[0].Id)
	// a reconciliation reads the snapshot of the source: voided
	list, err := e.fin.ListTransactionsBySource(context.Background(), SourceBillPayment, []string{e.payOfOp(k)})
	e.ok(err)
	if len(list) != 1 || list[0].Snapshot.Active {
		t.Fatalf("%+v", list)
	}
	out, err := e.st.ApplyFinanceState(context.Background(), FinanceState, list[0].Source, list[0].Snapshot)
	e.ok(err)
	if out != OutcomeOperationAbandon || e.opStatus(k) != OpFailed {
		t.Errorf("%s %s", out, e.opStatus(k))
	}
	if g := e.get(e.member, b.Id); g.RemainingMinor != 1_000_000 {
		t.Errorf("%+v", g)
	}
}

func (e *tenv) payOfOp(k string) string {
	var id string
	if err := e.pool.QueryRow(context.Background(), `SELECT payment_id::text FROM billing_payment_operations WHERE idempotency_key = $1::uuid`, k).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func TestReconciliationTargetsAndCursor(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000)
	p1 := e.mustPay(e.member, b.Id, 100_000, viaAccount(e.acct))
	e.mustPay(e.member, b.Id, 100_000) // no account: never asked of Finance
	p3 := e.mustPay(e.member, b.Id, 100_000, viaAccount(e.acct))
	var got []string
	after := ""
	for {
		page, err := e.st.ReconcileTargets(ctx, after, 1)
		e.ok(err)
		if len(page) == 0 {
			break
		}
		got = append(got, page...)
		after = page[len(page)-1]
	}
	have := map[string]bool{}
	for _, id := range got {
		have[id] = true
	}
	if !have[p1.Payment.Id] || !have[p3.Payment.Id] || len(got) < 2 {
		t.Errorf("targets %v", got)
	}
	e.ok(e.st.SetFinanceCursor(ctx, 42))
	c, err := e.st.FinanceCursor(ctx)
	e.ok(err)
	if c != 42 {
		t.Errorf("cursor %d", c)
	}
	e.ok(e.st.SetFinanceCursor(ctx, 0))
	e.ok(e.st.AuditOrphan(ctx, e.ws, key(), key()))
}
