package worker

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/billing/internal/store"
	"github.com/huponx/gocommon/financeclient"
	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/workspaceclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	courierv1 "github.com/huponx/protogen/go/courier/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

// These tests need a database migrated to V74 or later: BILLING_TEST_POSTGRES_URL. They create their own users and
// workspaces, scope every job to them (other tests may share the database) and delete everything they made. They share
// the one Finance cursor of the database, so none of them runs in parallel.

const vnd = "VND"

// fakeCourier is the gRPC client of courier the notifier talks to through notifyclient.
type fakeCourier struct {
	courierv1.CourierServiceClient
	mu   sync.Mutex
	reqs []*courierv1.NotifyRequest
	fail func() error
}

func (f *fakeCourier) Notify(_ context.Context, in *courierv1.NotifyRequest, _ ...grpc.CallOption) (*courierv1.NotifyResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		if err := f.fail(); err != nil {
			return nil, err
		}
	}
	f.reqs = append(f.reqs, in)
	return &courierv1.NotifyResponse{EventId: uuid.NewString(), Queued: int32(len(in.GetUserIds()))}, nil
}

func (f *fakeCourier) sent() []*courierv1.NotifyRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*courierv1.NotifyRequest(nil), f.reqs...)
}

type env struct {
	t       *testing.T
	pool    *pgxpool.Pool
	st      *store.Store
	fin     *financeclient.Fake
	courier *fakeCourier
	w       *Worker
	pfx     string
	now     time.Time

	ws                   string
	owner, admin, member store.Actor
	extra                []string // other workspaces of the test
	acct                 string
}

func at(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		panic(err)
	}
	return t
}

// newEnv makes a family (owner, admin, member), starts the clock at `now` (UTC) and a worker scoped to the family.
func newEnv(t *testing.T, now string) *env {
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
	e := &env{t: t, pool: pool, fin: financeclient.NewFake(), courier: &fakeCourier{}, pfx: fmt.Sprintf("wrk%d", time.Now().UnixNano()), now: at(now)}
	e.st = store.NewFromPool(pool)
	e.st.SetClock(func() time.Time { return e.now })
	e.st.SetFinance(e.fin)
	t.Cleanup(e.cleanup)
	ownerID := e.user("owner")
	e.ws = e.family(ownerID)
	e.owner = store.Actor{WorkspaceID: e.ws, UserID: ownerID, Role: workspaceclient.Owner, Kind: workspaceclient.Family}
	e.admin = e.join("admin", workspaceclient.Admin)
	e.member = e.join("member", workspaceclient.Member)
	e.acct = uuid.NewString()
	e.fin.SetAccount(&financev1.Account{Id: e.acct, Name: "Bank", Currency: vnd, CanWrite: true})
	e.w = e.worker()
	if err := e.st.SetFinanceCursor(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) worker() *Worker {
	e.t.Helper()
	w, err := New(Deps{Store: e.st, Finance: e.fin, Courier: notifyclient.New(e.courier), Log: zap.NewNop(),
		Config: Config{WebOrigin: "https://bill.example.test"}}, WithWorkspaces(append([]string{e.ws}, e.extra...)...))
	if err != nil {
		e.t.Fatal(err)
	}
	return w
}

func (e *env) cleanup() {
	ctx := context.Background()
	wsq := `SELECT id FROM workspace_workspaces WHERE created_by IN (SELECT id FROM identity_users WHERE email LIKE $1)`
	for _, q := range []string{
		`DELETE FROM billing_adjustments WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM billing_payments WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM billing_payment_operations WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM billing_bills WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM billing_templates WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM billing_idempotency_keys WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM finance_settings WHERE workspace_id IN (` + wsq + `)`,
		`DELETE FROM workspace_workspaces WHERE created_by IN (SELECT id FROM identity_users WHERE email LIKE $1)`,
		`DELETE FROM identity_users WHERE email LIKE $1`,
	} {
		if _, err := e.pool.Exec(ctx, q, e.pfx+"%"); err != nil {
			e.t.Logf("cleanup: %v", err)
		}
	}
}

func (e *env) user(name string) string {
	e.t.Helper()
	var id string
	if err := e.pool.QueryRow(context.Background(), `INSERT INTO identity_users (email, name) VALUES ($1, $2) RETURNING id::text`,
		strings.ToLower(e.pfx+"-"+name+"@example.test"), name).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) family(owner string) string {
	e.t.Helper()
	var id string
	if err := e.pool.QueryRow(context.Background(), `INSERT INTO workspace_workspaces (kind, name, created_by) VALUES ('family', 'Home', $1) RETURNING id::text`, owner).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	e.exec(`INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'owner')`, id, owner)
	return id
}

func (e *env) join(name string, role workspaceclient.Role) store.Actor {
	e.t.Helper()
	id := e.user(name)
	e.exec(`INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, $3)`, e.ws, id, string(role))
	return store.Actor{WorkspaceID: e.ws, UserID: id, Role: role, Kind: workspaceclient.Family}
}

// otherFamily makes a second workspace (own owner) in a time zone, scoped into the worker.
func (e *env) otherFamily(tz string) store.Actor {
	e.t.Helper()
	id := e.user("owner2-" + strings.ReplaceAll(tz, "/", "-"))
	ws := e.family(id)
	e.setTZ(ws, tz)
	e.extra = append(e.extra, ws)
	e.w = e.worker()
	return store.Actor{WorkspaceID: ws, UserID: id, Role: workspaceclient.Owner, Kind: workspaceclient.Family}
}

func (e *env) setTZ(ws, tz string) {
	e.t.Helper()
	e.exec(`INSERT INTO billing_workspace_settings (workspace_id, timezone) VALUES ($1, $2) ON CONFLICT (workspace_id) DO UPDATE SET timezone = $2`, ws, tz)
}

func (e *env) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

func (e *env) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (e *env) str(sql string, args ...any) string {
	e.t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return s
}

func (e *env) ok(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatalf("unexpected error: %v", err)
	}
}

// ---- templates and bills ----

func (e *env) template(a store.Actor, mod func(*billingv1.CreateTemplateRequest)) *billingv1.Template {
	e.t.Helper()
	req := &billingv1.CreateTemplateRequest{WorkspaceId: a.WorkspaceID, IdempotencyKey: uuid.NewString(), Direction: store.DirectionPayable, Name: "Rent", Currency: vnd,
		AmountMinor: 250_000, Recurrence: &billingv1.Recurrence{Unit: "month", Every: 1, DayOfMonth: 10}, StartOn: "2026-09-10"}
	if mod != nil {
		mod(req)
	}
	r, err := e.st.CreateTemplate(context.Background(), a, req)
	e.ok(err)
	return r.Template
}

// periods are the period_on dates of the bills of a template, sorted.
func (e *env) periods(templateID string) []string {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT period_on::text FROM billing_bills WHERE template_id = $1::uuid ORDER BY period_on`, templateID)
	e.ok(err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		e.ok(rows.Scan(&d))
		out = append(out, d)
	}
	return out
}

func (e *env) bill(a store.Actor, amount int64, due string, mod func(*billingv1.CreateBillRequest)) *billingv1.Bill {
	e.t.Helper()
	req := &billingv1.CreateBillRequest{WorkspaceId: a.WorkspaceID, IdempotencyKey: uuid.NewString(), Direction: store.DirectionPayable, Name: "Electricity",
		Currency: vnd, AmountMinor: amount, DueOn: due}
	if mod != nil {
		mod(req)
	}
	r, err := e.st.CreateBill(context.Background(), a, req)
	e.ok(err)
	return r.Bill
}

func (e *env) pay(a store.Actor, billID string, amount int64, account string) (*billingv1.RecordPaymentResponse, error) {
	return e.st.RecordPayment(context.Background(), a, &billingv1.RecordPaymentRequest{WorkspaceId: a.WorkspaceID, BillId: billID, IdempotencyKey: uuid.NewString(),
		AmountMinor: amount, PaidOn: "2026-11-15", AccountId: account})
}

func (e *env) mustPay(a store.Actor, billID string, amount int64, account string) *billingv1.RecordPaymentResponse {
	e.t.Helper()
	r, err := e.pay(a, billID, amount, account)
	e.ok(err)
	return r
}

func (e *env) paid(billID string) int64 {
	e.t.Helper()
	var n int64
	e.ok(e.pool.QueryRow(context.Background(), `SELECT paid_minor FROM billing_bills WHERE id = $1::uuid`, billID).Scan(&n))
	return n
}

func (e *env) payState(paymentID string) string {
	e.t.Helper()
	return e.str(`SELECT state || '/' || COALESCE(void_reason, '') || '/' || COALESCE(review_reason, '') FROM billing_payments WHERE id = $1::uuid`, paymentID)
}

func (e *env) cursor() int64 {
	e.t.Helper()
	c, err := e.st.FinanceCursor(context.Background())
	e.ok(err)
	return c
}

// sentSummary lists "event type -> bill" of what courier got, sorted.
func (e *env) sentTypes() []string {
	var out []string
	for _, r := range e.courier.sent() {
		out = append(out, r.GetEventType()+" "+r.GetData().AsMap()["due_on"].(string))
	}
	sort.Strings(out)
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
