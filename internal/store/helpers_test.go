package store

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/financeclient"
	"github.com/huponx/gocommon/workspaceclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
)

// These tests need a database migrated to V74 or later: BILLING_TEST_POSTGRES_URL. They create their own users and
// workspaces and delete everything they made. Finance is the fake of gocommon/financeclient.

type tenv struct {
	t    *testing.T
	pool *pgxpool.Pool
	st   *Store
	fin  *financeclient.Fake
	pfx  string
	now  time.Time
	// the workspace: a family with an owner, an admin and a member
	ws     string
	owner  Actor
	admin  Actor
	member Actor
	other  Actor // a member who owns nothing
	acct   string
	cats   map[string]string
}

const (
	today  = "2026-11-15"
	vnd    = "VND"
	nobody = ""
)

func newEnv(t *testing.T) *tenv {
	t.Helper()
	url := os.Getenv("BILLING_TEST_POSTGRES_URL")
	if url == "" {
		t.Skip("BILLING_TEST_POSTGRES_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	e := &tenv{t: t, pool: pool, fin: financeclient.NewFake(), pfx: fmt.Sprintf("bil%d", time.Now().UnixNano()), now: time.Date(2026, 11, 15, 5, 0, 0, 0, time.UTC), cats: map[string]string{}}
	e.st = NewFromPool(pool)
	e.st.SetClock(func() time.Time { return e.now })
	e.st.SetFinance(e.fin)
	t.Cleanup(e.cleanup)
	ownerID := e.user("owner")
	e.ws = e.family(ownerID)
	e.owner = Actor{WorkspaceID: e.ws, UserID: ownerID, Role: workspaceclient.Owner, Kind: workspaceclient.Family}
	e.admin = e.join("admin", workspaceclient.Admin)
	e.member = e.join("member", workspaceclient.Member)
	e.other = e.join("other", workspaceclient.Member)
	e.setupFinance()
	return e
}

func (e *tenv) cleanup() {
	ctx := context.Background()
	wsq := `SELECT id FROM workspace_workspaces WHERE created_by IN (SELECT id FROM identity_users WHERE email LIKE $1)`
	for _, q := range []string{
		`DELETE FROM billing_adjustments WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM billing_payments WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM billing_payment_operations WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM billing_bills WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM billing_templates WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM finance_settings WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM workspace_workspaces WHERE created_by IN (SELECT id FROM identity_users WHERE email LIKE $1)`,
		`DELETE FROM identity_users WHERE email LIKE $1`,
	} {
		if _, err := e.pool.Exec(ctx, q, e.pfx+"%"); err != nil {
			e.t.Logf("cleanup: %v", err)
		}
	}
}

func (e *tenv) user(name string) string {
	e.t.Helper()
	var id string
	if err := e.pool.QueryRow(context.Background(), `INSERT INTO identity_users (email, name) VALUES ($1, $2) RETURNING id::text`,
		e.pfx+"-"+name+"@example.test", name).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *tenv) family(owner string) string {
	e.t.Helper()
	var id string
	if err := e.pool.QueryRow(context.Background(), `INSERT INTO workspace_workspaces (kind, name, created_by) VALUES ('family', 'Home', $1) RETURNING id::text`, owner).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`, id, owner); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *tenv) join(name string, role workspaceclient.Role) Actor {
	e.t.Helper()
	id := e.user(name)
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, $3)`, e.ws, id, string(role)); err != nil {
		e.t.Fatal(err)
	}
	return Actor{WorkspaceID: e.ws, UserID: id, Role: role, Kind: workspaceclient.Family}
}

// setupFinance gives the fake Finance a VND account, a USD account, and the categories.
func (e *tenv) setupFinance() {
	e.acct = uuid.NewString()
	e.fin.SetAccount(&financev1.Account{Id: e.acct, Name: "Bank", Currency: vnd, CanWrite: true})
	exp, inc := financev1.CategoryKind_CATEGORY_KIND_EXPENSE, financev1.CategoryKind_CATEGORY_KIND_INCOME
	mk := func(name string, kind financev1.CategoryKind, key string, archived, protected bool) {
		id := uuid.NewString()
		e.cats[name] = id
		_ = key
		e.fin.SetCategories(e.ws, append(e.catList(), &financev1.Category{Id: id, Kind: kind, Name: name, SystemKey: key, Archived: archived, Protected: protected})...)
	}
	mk("other", exp, "other", false, false)
	mk("other_income", inc, "other_income", false, false)
	mk("electricity", exp, "", false, false)
	mk("salary", inc, "", false, false)
	mk("old", exp, "", true, false)
	mk("transfer_fee", exp, "transfer_fee", false, true)
}

func (e *tenv) catList() []*financev1.Category {
	cs, _ := e.fin.ListCategories(context.Background(), e.ws, true)
	return cs
}

func (e *tenv) account(currency string, canWrite bool) string {
	id := uuid.NewString()
	e.fin.SetAccount(&financev1.Account{Id: id, Name: "Acc " + currency, Currency: currency, CanWrite: canWrite})
	return id
}

func key() string { return uuid.NewString() }

func code(err error) codes.Code {
	if err == nil {
		return codes.OK
	}
	return apperror.From(err).Code
}

func reasonOf(err error) string {
	if err == nil {
		return ""
	}
	return apperror.From(err).Reason
}

func (e *tenv) ok(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatalf("unexpected error: %v (reason %q)", err, reasonOf(err))
	}
}

func (e *tenv) wantReason(err error, reason, what string) {
	e.t.Helper()
	if err == nil {
		e.t.Errorf("%s: no error, want reason %s", what, reason)
		return
	}
	if got := reasonOf(err); got != reason {
		e.t.Errorf("%s: reason %q (%v), want %q", what, got, err, reason)
	}
}

func (e *tenv) wantCode(err error, c codes.Code, what string) {
	e.t.Helper()
	if got := code(err); got != c {
		e.t.Errorf("%s: code %v (%v), want %v", what, got, err, c)
	}
}

// ---- bills ----

type billOpt func(*billingv1.CreateBillRequest)

func withDue(d string) billOpt { return func(r *billingv1.CreateBillRequest) { r.DueOn = d } }
func personal() billOpt {
	return func(r *billingv1.CreateBillRequest) { r.Visibility = VisibilityPersonal }
}
func receivable() billOpt {
	return func(r *billingv1.CreateBillRequest) { r.Direction = DirectionReceivable }
}
func inCurrency(c string) billOpt { return func(r *billingv1.CreateBillRequest) { r.Currency = c } }
func assignedTo(id string) billOpt {
	return func(r *billingv1.CreateBillRequest) { r.AssigneeId = id }
}
func inCategory(id string) billOpt {
	return func(r *billingv1.CreateBillRequest) { r.FinanceCategoryId = id }
}

// bill creates a payable bill of the amount (VND, due in ten days) as the actor.
func (e *tenv) bill(a Actor, amount int64, opts ...billOpt) *billingv1.Bill {
	e.t.Helper()
	req := &billingv1.CreateBillRequest{WorkspaceId: a.WorkspaceID, IdempotencyKey: key(), Direction: DirectionPayable, Name: "Electricity",
		Currency: vnd, AmountMinor: amount, DueOn: "2026-11-25"}
	for _, o := range opts {
		o(req)
	}
	r, err := e.st.CreateBill(context.Background(), a, req)
	e.ok(err)
	return r.Bill
}

func (e *tenv) get(a Actor, id string) *billingv1.Bill {
	e.t.Helper()
	r, err := e.st.GetBill(context.Background(), a, &billingv1.GetBillRequest{WorkspaceId: a.WorkspaceID, BillId: id})
	e.ok(err)
	return r.Bill
}

func (e *tenv) detail(a Actor, id string) *billingv1.GetBillResponse {
	e.t.Helper()
	r, err := e.st.GetBill(context.Background(), a, &billingv1.GetBillRequest{WorkspaceId: a.WorkspaceID, BillId: id})
	e.ok(err)
	return r
}

type payOpt func(*billingv1.RecordPaymentRequest)

func viaAccount(id string) payOpt {
	return func(r *billingv1.RecordPaymentRequest) { r.AccountId = id }
}
func withKey(k string) payOpt {
	return func(r *billingv1.RecordPaymentRequest) { r.IdempotencyKey = k }
}
func discountFixed(v int64) payOpt {
	return func(r *billingv1.RecordPaymentRequest) {
		r.Discount = &billingv1.Discount{Kind: DiscountKindFixed, Value: v}
	}
}
func discountPercent(bp int64) payOpt {
	return func(r *billingv1.RecordPaymentRequest) {
		r.Discount = &billingv1.Discount{Kind: DiscountKindPercent, Value: bp}
	}
}

func (e *tenv) payReq(a Actor, billID string, amount int64, opts ...payOpt) *billingv1.RecordPaymentRequest {
	req := &billingv1.RecordPaymentRequest{WorkspaceId: a.WorkspaceID, BillId: billID, IdempotencyKey: key(), AmountMinor: amount, PaidOn: today}
	for _, o := range opts {
		o(req)
	}
	return req
}

func (e *tenv) pay(a Actor, billID string, amount int64, opts ...payOpt) (*billingv1.RecordPaymentResponse, error) {
	return e.st.RecordPayment(context.Background(), a, e.payReq(a, billID, amount, opts...))
}

func (e *tenv) mustPay(a Actor, billID string, amount int64, opts ...payOpt) *billingv1.RecordPaymentResponse {
	e.t.Helper()
	r, err := e.pay(a, billID, amount, opts...)
	e.ok(err)
	return r
}

func (e *tenv) adjust(a Actor, b *billingv1.Bill, change func(*billingv1.AdjustBillRequest), reason string) (*billingv1.AdjustBillResponse, error) {
	req := &billingv1.AdjustBillRequest{WorkspaceId: a.WorkspaceID, BillId: b.Id, ExpectedVersion: b.Version, IdempotencyKey: key(), Reason: reason}
	change(req)
	return e.st.AdjustBill(context.Background(), a, req)
}

func setAmount(typ string, v int64) func(*billingv1.AdjustBillRequest) {
	return func(r *billingv1.AdjustBillRequest) {
		r.Change = &billingv1.AdjustBillRequest_SetAmount{SetAmount: &billingv1.SetAmount{AdjustmentType: typ, NewAmountMinor: v}}
	}
}

func fixedDiscount(v int64) func(*billingv1.AdjustBillRequest) {
	return func(r *billingv1.AdjustBillRequest) {
		r.Change = &billingv1.AdjustBillRequest_DiscountFixed{DiscountFixed: &billingv1.DiscountFixed{AmountMinor: v}}
	}
}

func percentDiscount(bp int64) func(*billingv1.AdjustBillRequest) {
	return func(r *billingv1.AdjustBillRequest) {
		r.Change = &billingv1.AdjustBillRequest_DiscountPercent{DiscountPercent: &billingv1.DiscountPercent{PercentBp: bp}}
	}
}

func (e *tenv) mustAdjust(a Actor, b *billingv1.Bill, change func(*billingv1.AdjustBillRequest)) *billingv1.AdjustBillResponse {
	e.t.Helper()
	r, err := e.adjust(a, b, change, "supplier discount")
	e.ok(err)
	return r
}

func (e *tenv) list(a Actor, tab string) []*billingv1.Bill {
	e.t.Helper()
	r, err := e.st.ListBills(context.Background(), a, &billingv1.ListBillsRequest{WorkspaceId: a.WorkspaceID, Tab: tab, PageSize: 200})
	e.ok(err)
	return r.Bills
}

func has(bills []*billingv1.Bill, id string) bool {
	for _, b := range bills {
		if b.Id == id {
			return true
		}
	}
	return false
}

func (e *tenv) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// expenses is how many transactions the fake Finance holds.
func (e *tenv) expenses() int { return len(e.fin.Transactions()) }

// pending waits until the operation of the key exists in the database (the saga reserved) and returns its id.
func (e *tenv) waitReserved(a Actor, k string) {
	e.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if e.count(`SELECT count(*) FROM billing_payment_operations WHERE workspace_id = $1 AND created_by = $2::uuid AND idempotency_key = $3::uuid`, a.WorkspaceID, a.UserID, k) > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatal("the operation was never reserved")
}

func (e *tenv) opStatus(k string) string {
	e.t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), `SELECT status FROM billing_payment_operations WHERE idempotency_key = $1::uuid`, k).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *tenv) tx(fn func(tx pgx.Tx) error) {
	e.t.Helper()
	e.ok(pgx.BeginFunc(context.Background(), e.pool, fn))
}

// feed applies the events Finance wrote after the cursor, as the worker does, and returns the new cursor.
func (e *tenv) feed(after int64) int64 {
	e.t.Helper()
	r, err := e.fin.ListTransactionEvents(context.Background(), after, 500)
	e.ok(err)
	for _, ev := range r.Events {
		kind := map[financev1.TransactionEventKind]FinanceKind{
			financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_CREATED:  FinanceCreated,
			financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_VOIDED:   FinanceVoided,
			financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_RESTORED: FinanceRestored,
		}[ev.Kind]
		if _, err := e.st.ApplyFinanceState(context.Background(), kind, ev.Source, ev.Snapshot); err != nil {
			e.t.Fatalf("event %d: %v", ev.Id, err)
		}
		after = ev.Id
	}
	return after
}

func asApp(err error) *apperror.Error { return apperror.From(err) }
