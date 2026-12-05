package worker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/huponx/billing/internal/store"
	"github.com/huponx/gocommon/integrationclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
	"go.uber.org/zap"
)

type ienv struct {
	*env
	fake *integrationclient.Fake
	conn string
}

func newIEnv(t *testing.T) *ienv {
	e := newEnv(t, "2026-11-20 09:00")
	ie := &ienv{env: e, fake: integrationclient.NewFake(), conn: uuid.NewString()}
	w, err := New(Deps{Store: e.st, Finance: e.fin, Integration: ie.fake, Log: zap.NewNop()}, WithWorkspaces(e.ws))
	if err != nil {
		t.Fatal(err)
	}
	e.w = w
	e.ok(e.st.SetIntegrationCursor(context.Background(), 0))
	t.Cleanup(func() { _ = e.st.SetIntegrationCursor(context.Background(), 0) })
	return ie
}

func (ie *ienv) invoice(key, payload string) *integrationv1.Record {
	return ie.fake.Upsert(&integrationv1.Record{ConnectionId: ie.conn, WorkspaceId: ie.ws, Kind: "invoice", ExternalKey: key, PayloadJson: payload}, ie.owner.UserID)
}

func payload(key string, amount any, paid bool) string {
	return fmt.Sprintf(`{"externalKey":%q,"name":"EVN %s","period":"2026-08","amountMinor":%v,"currency":"VND","issuedOn":"2026-09-01","dueOn":"2026-09-20","paid":%v,"url":"https://x"}`, key, key, amount, paid)
}

func (ie *ienv) bills() int {
	return ie.count(`SELECT count(*) FROM billing_bills WHERE connection_id = $1::uuid`, ie.conn)
}

func TestIntegrationImportIsIdempotent(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	rec := ie.invoice("INV1", payload("INV1", `"350000"`, false))
	ie.ok(ie.w.PollIntegration(ctx))
	ie.ok(ie.w.PollIntegration(ctx))
	// the same record changes again (a second change for the same record) and the cursor goes back: still one bill
	ie.fake.Upsert(rec, ie.owner.UserID)
	ie.ok(ie.st.SetIntegrationCursor(ctx, 0))
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.bills() != 1 {
		t.Fatalf("bills = %d", ie.bills())
	}
	if got := ie.count(`SELECT amount_minor FROM billing_bills WHERE connection_id = $1::uuid AND source = 'integration' AND external_id = 'INV1'
		AND owner_id = $2::uuid AND created_by = $2::uuid AND direction = 'payable' AND visibility = 'shared' AND version = 1`, ie.conn, ie.owner.UserID); got != 350000 {
		t.Fatalf("amount = %d", got)
	}
	if n := ie.count(`SELECT count(*) FROM billing_audit WHERE workspace_id = $1::uuid AND action = 'bill.imported'`, ie.ws); n != 1 {
		t.Fatalf("audit rows = %d", n)
	}
	if c, _ := ie.st.IntegrationCursor(ctx); c != 2 {
		t.Fatalf("cursor = %d", c)
	}
}

func TestIntegrationSettingsAndUpdate(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	p := `{"externalKey":"A","name":"Water","amountMinor":100000,"currency":"VND","dueOn":"2026-09-20","_settings":{"direction":"receivable","visibility":"shared","assigneeId":"` + ie.admin.UserID + `"}}`
	ie.invoice("A", p)
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.count(`SELECT count(*) FROM billing_bills WHERE connection_id = $1::uuid AND direction = 'receivable' AND assignee_id = $2::uuid`, ie.conn, ie.admin.UserID) != 1 {
		t.Fatal("settings not applied")
	}
	// untouched bill: the provider's new amount and the paid flag come through, without a payment
	ie.invoice("A", `{"externalKey":"A","name":"Water 2","amountMinor":120000,"currency":"VND","dueOn":"2026-09-25","paid":true}`)
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.count(`SELECT count(*) FROM billing_bills WHERE connection_id = $1::uuid AND amount_minor = 120000 AND name = 'Water 2' AND due_on = '2026-09-25' AND provider_paid AND note <> ''`, ie.conn) != 1 {
		t.Fatal("not refreshed")
	}
	// ... and the paid flag settles it with one provider payment for the new amount
	if ie.count(`SELECT count(*) FROM billing_payments WHERE workspace_id = $1::uuid AND method = 'provider' AND amount_minor = 120000 AND state = 'valid'`, ie.ws) != 1 {
		t.Fatal("no auto payment")
	}
	// bad settings fall back to the defaults
	ie.invoice("B", `{"externalKey":"B","name":"Gas","amountMinor":5000,"currency":"VND","dueOn":"2026-09-20","_settings":{"direction":"x","visibility":"personal","assigneeId":"zzz"}}`)
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.count(`SELECT count(*) FROM billing_bills WHERE connection_id = $1::uuid AND external_id = 'B' AND direction = 'payable' AND visibility = 'personal' AND assignee_id = owner_id`, ie.conn) != 1 {
		t.Fatal("defaults not applied")
	}
}

func TestIntegrationDefaultAccount(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	acc := uuid.NewString()
	ie.invoice("A", `{"externalKey":"A","name":"Water","amountMinor":100000,"currency":"VND","dueOn":"2026-09-20","_settings":{"financeAccountId":"`+acc+`"}}`)
	// a value that is not an account id is dropped, and so is none
	ie.invoice("B", `{"externalKey":"B","name":"Gas","amountMinor":5000,"currency":"VND","dueOn":"2026-09-20","_settings":{"financeAccountId":"zzz"}}`)
	ie.invoice("C", `{"externalKey":"C","name":"Net","amountMinor":5000,"currency":"VND","dueOn":"2026-09-20"}`)
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.count(`SELECT count(*) FROM billing_bills WHERE connection_id = $1::uuid AND external_id = 'A' AND default_account_id = $2::uuid`, ie.conn, acc) != 1 {
		t.Fatal("the default account was not stored")
	}
	if ie.count(`SELECT count(*) FROM billing_bills WHERE connection_id = $1::uuid AND external_id IN ('B', 'C') AND default_account_id IS NULL`, ie.conn) != 2 {
		t.Fatal("a missing or bad account must leave none")
	}
	// the bill tells the app which account to offer
	var id string
	ie.ok(ie.pool.QueryRow(ctx, `SELECT id::text FROM billing_bills WHERE connection_id = $1::uuid AND external_id = 'A'`, ie.conn).Scan(&id))
	got, err := ie.st.GetBill(ctx, ie.owner, &billingv1.GetBillRequest{WorkspaceId: ie.ws, BillId: id})
	ie.ok(err)
	if got.GetBill().GetDefaultAccountId() != acc {
		t.Fatalf("default account %q", got.GetBill().GetDefaultAccountId())
	}
}

func TestIntegrationKeepsPaidAndEditedBills(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	ie.invoice("PAID", payload("PAID", 200000, false))
	ie.invoice("EDIT", payload("EDIT", 200000, false))
	ie.ok(ie.w.PollIntegration(ctx))
	id := func(k string) string {
		return ie.str(`SELECT id::text FROM billing_bills WHERE connection_id = $1::uuid AND external_id = $2`, ie.conn, k)
	}
	if _, err := ie.pay(ie.owner, id("PAID"), 50000, ie.acct); err != nil {
		t.Fatal(err)
	}
	b, err := ie.st.GetBill(ctx, ie.owner, &billingv1.GetBillRequest{WorkspaceId: ie.ws, BillId: id("EDIT")})
	ie.ok(err)
	_, err = ie.st.UpdateBill(ctx, ie.owner, &billingv1.UpdateBillRequest{WorkspaceId: ie.ws, BillId: id("EDIT"), IdempotencyKey: uuid.NewString(), Note: "mine", ExpectedVersion: b.Bill.Version, DueOn: "2026-09-21"})
	ie.ok(err)
	if ie.count(`SELECT count(*) FROM billing_bills WHERE id = $1::uuid AND user_edited`, id("EDIT")) != 1 {
		t.Fatal("UpdateBill did not set user_edited")
	}
	ie.invoice("PAID", payload("PAID", 999000, true))
	ie.invoice("EDIT", payload("EDIT", 999000, false))
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.count(`SELECT count(*) FROM billing_bills WHERE connection_id = $1::uuid AND amount_minor = 200000`, ie.conn) != 2 {
		t.Fatal("an amount was overwritten")
	}
	if ie.count(`SELECT count(*) FROM billing_bills WHERE id = $1::uuid AND due_on = '2026-09-21'`, id("EDIT")) != 1 {
		t.Fatal("the user's date was overwritten")
	}
	if ie.count(`SELECT count(*) FROM billing_bills WHERE id = $1::uuid AND provider_paid`, id("PAID")) != 1 {
		t.Fatal("provider_paid not set on a bill with a payment")
	}
}

func TestIntegrationIgnoresOtherKindsAndSkipsBadPayloads(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	ie.fake.Upsert(&integrationv1.Record{ConnectionId: ie.conn, WorkspaceId: ie.ws, Kind: "usage", ExternalKey: "U", PayloadJson: payload("U", 1, false)}, ie.owner.UserID)
	ie.invoice("BAD1", `not json`)
	ie.invoice("BAD2", `{"externalKey":"BAD2","amountMinor":"abc","currency":"VND","dueOn":"2026-09-20"}`)
	ie.invoice("BAD3", `{"externalKey":"BAD3","amountMinor":10,"currency":"ZZZ","dueOn":"2026-09-20"}`)
	ie.invoice("GOOD", payload("GOOD", 700, false))
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.bills() != 1 || ie.count(`SELECT count(*) FROM billing_bills WHERE connection_id = $1::uuid AND external_id = 'GOOD'`, ie.conn) != 1 {
		t.Fatalf("bills = %d", ie.bills())
	}
	if c, _ := ie.st.IntegrationCursor(ctx); c != 5 {
		t.Fatalf("cursor = %d, want 5", c)
	}
	// a trailing change that imports nothing still moves the cursor
	ie.fake.Upsert(&integrationv1.Record{ConnectionId: ie.conn, WorkspaceId: ie.ws, Kind: "usage", ExternalKey: "U2"}, ie.owner.UserID)
	ie.ok(ie.w.PollIntegration(ctx))
	if c, _ := ie.st.IntegrationCursor(ctx); c != 6 {
		t.Fatalf("cursor = %d, want 6", c)
	}
}

func TestIntegrationLostCursor(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	for i := 1; i <= 4; i++ {
		ie.invoice(fmt.Sprint("K", i), payload(fmt.Sprint("K", i), i*1000, false))
	}
	ie.fake.Purge(2) // changes 1 and 2 left the log; the cursor (0) is below min_available_id-1 (2)
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.bills() != 2 {
		t.Fatalf("bills = %d, want the 2 that are still in the log", ie.bills())
	}
	if c, _ := ie.st.IntegrationCursor(ctx); c != 4 {
		t.Fatalf("cursor = %d", c)
	}
	// the integration database is reset: the cursor is above its maximum
	ie.fake.Reset()
	ie.ok(ie.w.PollIntegration(ctx))
	if c, _ := ie.st.IntegrationCursor(ctx); c != 0 {
		t.Fatalf("cursor after reset = %d", c)
	}
	ie.invoice("NEW", payload("NEW", 1, false))
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.count(`SELECT count(*) FROM billing_bills WHERE connection_id = $1::uuid AND external_id = 'NEW'`, ie.conn) != 1 {
		t.Fatal("a change after a reset was not read")
	}
	// the daily run repairs a cursor nobody polled with
	ie.ok(ie.st.SetIntegrationCursor(ctx, 99))
	ie.ok(ie.w.ReconcileIntegration(ctx))
	if c, _ := ie.st.IntegrationCursor(ctx); c != 1 {
		t.Fatalf("cursor after reconcile = %d", c)
	}
}

func TestIntegrationErrorsKeepTheCursor(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	ie.invoice("E", payload("E", 100, false))
	ie.fake.Fail = func(call string) error {
		if call == "GetRecords" {
			return errors.New("down")
		}
		return nil
	}
	if err := ie.w.PollIntegration(ctx); err == nil {
		t.Fatal("expected the error")
	}
	if c, _ := ie.st.IntegrationCursor(ctx); c != 0 || ie.bills() != 0 {
		t.Fatalf("cursor = %d, bills = %d", c, ie.bills())
	}
	ie.fake.Fail = nil
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.bills() != 1 {
		t.Fatal("not imported after recovery")
	}
	_ = store.SourceIntegration
}

func paidPayload(key, paidOn string) string {
	p := payload(key, 250000, true)
	if paidOn != "" {
		p = strings.Replace(p, `"paid":true`, `"paid":true,"paidOn":"`+paidOn+`"`, 1)
	}
	return p
}

func (ie *ienv) billID(key string) string {
	return ie.str(`SELECT id::text FROM billing_bills WHERE connection_id = $1::uuid AND external_id = $2`, ie.conn, key)
}

func (ie *ienv) providerPayments(key string) int {
	return ie.count(`SELECT count(*) FROM billing_payments WHERE bill_id = $1::uuid AND method = 'provider'`, ie.billID(key))
}

func TestIntegrationPaidInvoiceCreatesAPayment(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	ie.invoice("P1", paidPayload("P1", "2026-11-05"))
	ie.invoice("P2", paidPayload("P2", ""))
	ie.invoice("P3", paidPayload("P3", "2027-01-01")) // the future: clamped to today
	ie.invoice("P4", payload("P4", 250000, false))
	ie.ok(ie.w.PollIntegration(ctx))
	for _, k := range []string{"P1", "P2", "P3"} {
		if ie.providerPayments(k) != 1 {
			t.Fatalf("%s: payments = %d", k, ie.providerPayments(k))
		}
		if ie.count(`SELECT count(*) FROM billing_bills WHERE id = $1::uuid AND paid_minor = amount_minor AND paid_minor = 250000`, ie.billID(k)) != 1 {
			t.Fatalf("%s is not settled", k)
		}
		if ie.count(`SELECT count(*) FROM billing_payments WHERE bill_id = $1::uuid AND created_by = $2::uuid AND reference = $3 AND account_id IS NULL AND finance_transaction_id IS NULL`,
			ie.billID(k), ie.owner.UserID, k) != 1 {
			t.Fatalf("%s: payment fields", k)
		}
	}
	date := func(k string) string {
		return ie.str(`SELECT paid_on::text FROM billing_payments WHERE bill_id = $1::uuid`, ie.billID(k))
	}
	if d := date("P1"); d != "2026-11-05" {
		t.Fatalf("paid_on = %s", d)
	}
	if d := date("P2"); d != "2026-11-20" {
		t.Fatalf("no paidOn: paid_on = %s, want the import date", d)
	}
	if d := date("P3"); d != "2026-11-20" {
		t.Fatalf("future paidOn: paid_on = %s, want today", d)
	}
	if ie.count(`SELECT count(*) FROM billing_payments WHERE bill_id = $1::uuid`, ie.billID("P4")) != 0 {
		t.Fatal("an unpaid invoice got a payment")
	}
	if ie.count(`SELECT count(*) FROM billing_audit WHERE bill_id = $1::uuid AND action = 'payment.recorded'`, ie.billID("P1")) != 1 {
		t.Fatal("no payment audit")
	}
	// replay: the same changes twice and a new change for the same record are still one payment; the date follows the provider's latest
	ie.ok(ie.st.SetIntegrationCursor(ctx, 0))
	ie.ok(ie.w.PollIntegration(ctx))
	ie.invoice("P1", paidPayload("P1", "2026-11-06"))
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.providerPayments("P1") != 1 || date("P1") != "2026-11-06" {
		t.Fatalf("replay: payments = %d, date %s", ie.providerPayments("P1"), date("P1"))
	}
	if ie.count(`SELECT count(*) FROM billing_payment_operations WHERE bill_id = $1::uuid`, ie.billID("P1")) != 1 {
		t.Fatal("more than one operation")
	}
	// the amount changes after the auto payment: nothing breaks, nothing is repriced
	ie.invoice("P1", payload("P1", 999000, true))
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.providerPayments("P1") != 1 || ie.count(`SELECT count(*) FROM billing_bills WHERE id = $1::uuid AND amount_minor = 250000 AND paid_minor = 250000`, ie.billID("P1")) != 1 {
		t.Fatal("re-import with a new amount changed the bill")
	}
}

func TestIntegrationUnpaidThenPaidSettlesOnce(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	ie.invoice("U1", payload("U1", 80000, false))
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.providerPayments("U1") != 0 {
		t.Fatal("payment before paid")
	}
	ie.invoice("U1", paidPayload("U1", "2026-11-10"))
	ie.ok(ie.w.PollIntegration(ctx))
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.providerPayments("U1") != 1 || ie.count(`SELECT count(*) FROM billing_bills WHERE id = $1::uuid AND paid_minor = amount_minor AND provider_paid`, ie.billID("U1")) != 1 {
		t.Fatal("not settled once")
	}
	if n := strings.Count(ie.str(`SELECT note FROM billing_bills WHERE id = $1::uuid`, ie.billID("U1")), "marked this bill as paid"); n != 1 {
		t.Fatalf("note count = %d", n)
	}
}

func TestIntegrationVoidedAutoPaymentIsNotRecreated(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	ie.invoice("V1", paidPayload("V1", "2026-11-05"))
	ie.ok(ie.w.PollIntegration(ctx))
	pay := ie.str(`SELECT id::text FROM billing_payments WHERE bill_id = $1::uuid`, ie.billID("V1"))
	_, err := ie.st.VoidPayment(ctx, ie.owner, &billingv1.VoidPaymentRequest{WorkspaceId: ie.ws, PaymentId: pay, IdempotencyKey: uuid.NewString(), Reason: "wrong"})
	ie.ok(err)
	if ie.paid(ie.billID("V1")) != 0 {
		t.Fatal("void did not reopen the bill")
	}
	ie.invoice("V1", paidPayload("V1", "2026-11-05"))
	ie.ok(ie.st.SetIntegrationCursor(ctx, 0))
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.count(`SELECT count(*) FROM billing_payments WHERE bill_id = $1::uuid`, ie.billID("V1")) != 1 || ie.paid(ie.billID("V1")) != 0 {
		t.Fatal("the voided auto payment was recreated")
	}
}

func TestIntegrationEditedBillIsNotAutoPaid(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	ie.invoice("ED", payload("ED", 90000, false))
	ie.ok(ie.w.PollIntegration(ctx))
	b, err := ie.st.GetBill(ctx, ie.owner, &billingv1.GetBillRequest{WorkspaceId: ie.ws, BillId: ie.billID("ED")})
	ie.ok(err)
	_, err = ie.st.UpdateBill(ctx, ie.owner, &billingv1.UpdateBillRequest{WorkspaceId: ie.ws, BillId: ie.billID("ED"), IdempotencyKey: uuid.NewString(), Note: "mine", ExpectedVersion: b.Bill.Version})
	ie.ok(err)
	ie.invoice("ED", payload("ED", 90000, true))
	ie.ok(ie.w.PollIntegration(ctx))
	if ie.count(`SELECT count(*) FROM billing_payments WHERE bill_id = $1::uuid`, ie.billID("ED")) != 0 {
		t.Fatal("an edited bill was auto paid")
	}
	if ie.count(`SELECT count(*) FROM billing_bills WHERE id = $1::uuid AND provider_paid`, ie.billID("ED")) != 1 {
		t.Fatal("provider_paid not set")
	}
}

// The bill says which provider it came from: the name travels with the record, a bill imported before it is labeled on
// its next import, and the API carries source and source_label.
func TestIntegrationSourceLabel(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	ie.invoice("A", `{"externalKey":"A","name":"Water","amountMinor":100000,"currency":"VND","dueOn":"2026-09-20","_provider":{"id":"evn","name":"EVN (electricity)"}}`)
	ie.invoice("B", `{"externalKey":"B","name":"Gas","amountMinor":5000,"currency":"VND","dueOn":"2026-09-20"}`)
	ie.ok(ie.w.PollIntegration(ctx))
	label := func(key string) string {
		var l string
		if err := ie.pool.QueryRow(ctx, `SELECT source_label FROM billing_bills WHERE connection_id = $1::uuid AND external_id = $2`, ie.conn, key).Scan(&l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	if label("A") != "EVN (electricity)" || label("B") != "" {
		t.Fatalf("labels: %q %q", label("A"), label("B"))
	}
	// the name arrives later (the bill was imported without it): no new version, the label is filled
	var v1 int64
	_ = ie.pool.QueryRow(ctx, `SELECT version FROM billing_bills WHERE connection_id = $1::uuid AND external_id = 'B'`, ie.conn).Scan(&v1)
	ie.invoice("B", `{"externalKey":"B","name":"Gas","amountMinor":5000,"currency":"VND","dueOn":"2026-09-20","note":"x","_provider":{"id":"evn","name":"EVN (electricity)"}}`)
	ie.ok(ie.w.PollIntegration(ctx))
	var v2 int64
	_ = ie.pool.QueryRow(ctx, `SELECT version FROM billing_bills WHERE connection_id = $1::uuid AND external_id = 'B'`, ie.conn).Scan(&v2)
	if label("B") != "EVN (electricity)" || v2 != v1 {
		t.Fatalf("backfill: %q version %d -> %d", label("B"), v1, v2)
	}
	// the API carries them
	r, err := ie.st.GetBill(ctx, ie.admin, &billingv1.GetBillRequest{WorkspaceId: ie.ws, BillId: ie.billID("A")})
	ie.ok(err)
	if b := r.GetBill(); b.GetSource() != "integration" || b.GetSourceLabel() != "EVN (electricity)" {
		t.Fatalf("api: %q %q", b.GetSource(), b.GetSourceLabel())
	}
}

// The payment the importer made follows the date the provider reports when it arrives later; a payment of a person or a
// voided one is not touched.
func TestIntegrationPaidOnCorrected(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	date := func(key string) string {
		var d string
		if err := ie.pool.QueryRow(ctx, `SELECT p.paid_on::text FROM billing_payments p JOIN billing_bills b ON b.id = p.bill_id
			WHERE b.connection_id = $1::uuid AND b.external_id = $2 AND p.method = 'provider' AND p.state = 'valid'`, ie.conn, key).Scan(&d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	// first import: paid, no date from the provider: the day of the import (2026-11-20 in the test clock)
	ie.invoice("A", `{"externalKey":"A","name":"Water","amountMinor":100000,"currency":"VND","dueOn":"2026-09-20","paid":true}`)
	ie.ok(ie.w.PollIntegration(ctx))
	if d := date("A"); d != "2026-11-20" {
		t.Fatalf("first date %s", d)
	}
	// the provider's date arrives: the payment moves to it, the bill stays settled with one payment
	ie.invoice("A", `{"externalKey":"A","name":"Water","amountMinor":100000,"currency":"VND","dueOn":"2026-09-20","paid":true,"paidOn":"2026-10-02"}`)
	ie.ok(ie.w.PollIntegration(ctx))
	if d := date("A"); d != "2026-10-02" {
		t.Fatalf("corrected date %s", d)
	}
	if ie.providerPayments("A") != 1 {
		t.Fatal("a second payment appeared")
	}
	var paid, op string
	_ = ie.pool.QueryRow(ctx, `SELECT o.paid_on::text FROM billing_payment_operations o JOIN billing_bills b ON b.id = o.bill_id WHERE b.connection_id = $1::uuid AND b.external_id = 'A' AND o.method = 'provider'`, ie.conn).Scan(&op)
	_ = paid
	if op != "2026-10-02" {
		t.Fatalf("operation date %s", op)
	}
	// a date after today is held at today, a bad date is ignored
	ie.invoice("A", `{"externalKey":"A","name":"Water","amountMinor":100000,"currency":"VND","dueOn":"2026-09-20","paid":true,"paidOn":"2027-01-01"}`)
	ie.ok(ie.w.PollIntegration(ctx))
	if d := date("A"); d != "2026-11-20" {
		t.Fatalf("future date %s", d)
	}
	ie.invoice("A", `{"externalKey":"A","name":"Water","amountMinor":100000,"currency":"VND","dueOn":"2026-09-20","paid":true,"paidOn":"nope"}`)
	ie.ok(ie.w.PollIntegration(ctx))
	if d := date("A"); d != "2026-11-20" {
		t.Fatalf("bad date %s", d)
	}
	// a payment the user voided is not brought back or moved
	if _, err := ie.pool.Exec(ctx, `UPDATE billing_payments p SET state = 'voided', void_reason = 'user' FROM billing_bills b WHERE b.id = p.bill_id AND b.external_id = 'A' AND b.connection_id = $1::uuid`, ie.conn); err != nil {
		t.Fatal(err)
	}
	ie.invoice("A", `{"externalKey":"A","name":"Water","amountMinor":100000,"currency":"VND","dueOn":"2026-09-20","paid":true,"paidOn":"2026-10-05"}`)
	ie.ok(ie.w.PollIntegration(ctx))
	var moved int
	_ = ie.pool.QueryRow(ctx, `SELECT count(*) FROM billing_payments p JOIN billing_bills b ON b.id = p.bill_id WHERE b.external_id = 'A' AND b.connection_id = $1::uuid AND p.paid_on = '2026-10-05'`, ie.conn).Scan(&moved)
	if moved != 0 {
		t.Fatal("a voided payment was moved")
	}
}

// The lines of an invoice become the items of the bill when they add up to its amount; otherwise the bill keeps the single amount.
func TestIntegrationItems(t *testing.T) {
	ie := newIEnv(t)
	ctx := context.Background()
	items := func(key string) []string {
		rows, err := ie.pool.Query(ctx, `SELECT i.name || ':' || i.unit_amount_minor || 'x' || i.quantity || '=' || i.amount_minor FROM billing_bill_items i
			JOIN billing_bills b ON b.id = i.bill_id WHERE b.connection_id = $1::uuid AND b.external_id = $2 ORDER BY i.position`, ie.conn, key)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	inv := func(key string, amount int, lines string) string {
		return `{"externalKey":"` + key + `","name":"Power","amountMinor":` + strconv.Itoa(amount) + `,"currency":"VND","dueOn":"2026-09-20","items":` + lines + `}`
	}
	ie.invoice("A", inv("A", 300, `[{"name":"Day","unitAmountMinor":100,"quantity":2},{"name":"Night","unitAmountMinor":"100","quantity":1}]`))
	ie.invoice("B", inv("B", 300, `[{"name":"Day","unitAmountMinor":100,"quantity":2}]`)) // does not add up
	ie.invoice("C", inv("C", 300, `[{"name":"","unitAmountMinor":300,"quantity":1}]`))    // no name
	ie.invoice("D", inv("D", 300, `[{"name":"X","unitAmountMinor":0,"quantity":1}]`))     // zero unit
	ie.invoice("E", inv("E", 300, `[{"name":"X","unitAmountMinor":1,"quantity":1001}]`))  // quantity out of range
	ie.ok(ie.w.PollIntegration(ctx))
	if got := items("A"); len(got) != 2 || got[0] != "Day:100x2=200" || got[1] != "Night:100x1=100" {
		t.Fatalf("A: %v", got)
	}
	for _, k := range []string{"B", "C", "D", "E"} {
		if got := items(k); len(got) != 0 {
			t.Fatalf("%s kept lines that are not right: %v", k, got)
		}
		if ie.count(`SELECT count(*) FROM billing_bills WHERE connection_id = $1::uuid AND external_id = $2 AND amount_minor = 300`, ie.conn, k) != 1 {
			t.Fatalf("%s: the bill must still be imported", k)
		}
	}
	// the lines change at the provider: an untouched bill follows, with a new version
	ie.invoice("A", inv("A", 300, `[{"name":"Day","unitAmountMinor":150,"quantity":2}]`))
	ie.ok(ie.w.PollIntegration(ctx))
	if got := items("A"); len(got) != 1 || got[0] != "Day:150x2=300" {
		t.Fatalf("A after: %v", got)
	}
	// replay: nothing moves
	ie.ok(ie.st.SetIntegrationCursor(ctx, 0))
	ie.ok(ie.w.PollIntegration(ctx))
	if got := items("A"); len(got) != 1 {
		t.Fatalf("A replay: %v", got)
	}
	// a bill the user edited keeps its lines
	if _, err := ie.pool.Exec(ctx, `UPDATE billing_bills SET user_edited = true WHERE connection_id = $1::uuid AND external_id = 'A'`, ie.conn); err != nil {
		t.Fatal(err)
	}
	ie.invoice("A", inv("A", 300, `[{"name":"Other","unitAmountMinor":300,"quantity":1}]`))
	ie.ok(ie.w.PollIntegration(ctx))
	if got := items("A"); len(got) != 1 || got[0] != "Day:150x2=300" {
		t.Fatalf("A edited: %v", got)
	}
}
