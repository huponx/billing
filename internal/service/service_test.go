package service

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/billing/internal/live"
	"github.com/huponx/billing/internal/store"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/authn"
	"github.com/huponx/gocommon/financeclient"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/realtime"
	"github.com/huponx/gocommon/workspaceclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
)

// These tests need a database migrated to V74 or later: BILLING_TEST_POSTGRES_URL (the realtime one also
// BILLING_TEST_REDIS_URL). They make up their own users and workspaces (ids only; the workspace service is the fake of gocommon/workspaceclient) and delete the billing rows of what they made.

type tenv struct {
	t    *testing.T
	pool *pgxpool.Pool
	st   *store.Store
	svc  *Service
	fake *workspaceclient.Fake
	fin  *financeclient.Fake
	dir  *workspaceclient.FakeDirectory
	ids  *identityclient.Fake
	wss  []string
	ws   string
}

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
	e := &tenv{t: t, pool: pool, fake: workspaceclient.NewFake(), fin: financeclient.NewFake(), dir: workspaceclient.NewFakeDirectory(), ids: identityclient.NewFake()}
	e.st = store.NewFromPool(pool)
	e.st.SetFinance(e.fin)
	e.st.SetDirectory(e.dir)
	e.st.SetUsers(e.ids)
	e.svc = New(e.st, e.fake)
	t.Cleanup(func() {
		for _, ws := range e.wss {
			_ = e.st.DeleteWorkspace(context.Background(), ws)
		}
	})
	return e
}

func (e *tenv) user(name string) (string, context.Context) {
	e.t.Helper()
	id := uuid.NewString()
	e.ids.Set(identityclient.User{ID: id, Name: name, Email: name + "@example.test"})
	return id, authn.WithPrincipal(context.Background(), &authn.Principal{Subject: id, ClientID: "gatekeeper"})
}

func (e *tenv) family(owner string) string {
	e.t.Helper()
	id := uuid.NewString()
	e.dir.AddWorkspace(id, workspaceclient.Family, "Home")
	e.dir.SetMember(id, owner, workspaceclient.Owner)
	e.wss = append(e.wss, id)
	e.fake.Set(owner, id, workspaceclient.Membership{Role: workspaceclient.Owner, Kind: workspaceclient.Family})
	return id
}

func (e *tenv) join(ws, user string, role workspaceclient.Role) {
	e.t.Helper()
	e.dir.SetMember(ws, user, role)
	e.fake.Set(user, ws, workspaceclient.Membership{Role: role, Kind: workspaceclient.Family})
}

func (e *tenv) ok(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

func createBill(ws string, amount int64) *billingv1.CreateBillRequest {
	return &billingv1.CreateBillRequest{WorkspaceId: ws, IdempotencyKey: uuid.NewString(), Direction: "payable", Name: "Water", Currency: "VND", AmountMinor: amount, DueOn: "2030-01-01"}
}

func TestTheServiceChecksMembershipAndTakesTheUserOfTheToken(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	_, sctx := e.user("stranger") // not a member of ws
	_, err := e.svc.CreateBill(sctx, createBill(ws, 1000))
	if got := apperror.From(err).Code; got != codes.NotFound {
		t.Errorf("a stranger creates a bill: %v", err)
	}
	_, err = e.svc.ListBills(sctx, &billingv1.ListBillsRequest{WorkspaceId: ws})
	if got := apperror.From(err).Code; got != codes.NotFound {
		t.Errorf("a stranger lists: %v", err)
	}
	// no user in the context: unauthenticated
	_, err = e.svc.ListBills(context.Background(), &billingv1.ListBillsRequest{WorkspaceId: ws})
	if err == nil {
		t.Error("no user: no error")
	}
	// the member does the whole thing through the service
	r, err := e.svc.CreateBill(octx, createBill(ws, 1_000_000))
	e.ok(err)
	if r.Bill.OwnerId != owner || r.Bill.Status != "upcoming" || !r.Bill.CanWrite {
		t.Errorf("%+v", r.Bill)
	}
	pay, err := e.svc.RecordPayment(octx, &billingv1.RecordPaymentRequest{WorkspaceId: ws, BillId: r.Bill.Id, IdempotencyKey: uuid.NewString(), AmountMinor: 1_000_000})
	e.ok(err)
	if pay.Bill.Status != "settled" {
		t.Errorf("%+v", pay.Bill)
	}
	list, err := e.svc.ListBills(octx, &billingv1.ListBillsRequest{WorkspaceId: ws, Tab: "paid"})
	e.ok(err)
	if len(list.Bills) != 1 {
		t.Errorf("%d paid bills", len(list.Bills))
	}
	ov, err := e.svc.GetOverview(octx, &billingv1.GetOverviewRequest{WorkspaceId: ws, Month: "2030-01"})
	e.ok(err)
	if len(ov.Payable) != 1 || ov.Payable[0].PaidMinor != 1_000_000 {
		t.Errorf("%+v", ov.Payable)
	}
	st, err := e.svc.GetSettings(octx, &billingv1.GetSettingsRequest{WorkspaceId: ws})
	e.ok(err)
	if st.Settings.Timezone == "" {
		t.Error("no time zone")
	}
}

// CountOwnedBills is asked by the workspace service as itself: a service token has no user and no membership.
func TestCountOwnedBillsAsTheWorkspaceService(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	member, mctx := e.user("member")
	e.join(ws, member, workspaceclient.Member)
	_, err := e.svc.CreateBill(mctx, createBill(ws, 1000))
	e.ok(err)
	_, err = e.svc.CreateTemplate(mctx, &billingv1.CreateTemplateRequest{WorkspaceId: ws, IdempotencyKey: uuid.NewString(), Direction: "payable", Name: "Rent", Currency: "VND",
		AmountMinor: 1000, StartOn: "2026-12-01", Recurrence: &billingv1.Recurrence{Unit: "month", Every: 1, DayOfMonth: 1}})
	e.ok(err)
	_ = octx
	svcCtx := authn.WithPrincipal(context.Background(), &authn.Principal{Subject: "client:workspace-dev", ClientID: "workspace-dev"})
	n, err := e.svc.CountOwnedBills(svcCtx, &billingv1.CountOwnedBillsRequest{WorkspaceId: ws, UserId: member})
	e.ok(err)
	if n.SharedBills < 1 || n.SharedTemplates != 1 {
		t.Errorf("%+v", n)
	}
	n, err = e.svc.CountOwnedBills(svcCtx, &billingv1.CountOwnedBillsRequest{WorkspaceId: ws, UserId: owner})
	e.ok(err)
	if n.SharedBills != 0 || n.SharedTemplates != 0 {
		t.Errorf("%+v", n)
	}
	_, err = e.svc.CountOwnedBills(svcCtx, &billingv1.CountOwnedBillsRequest{WorkspaceId: ws})
	if apperror.From(err).Code != codes.InvalidArgument {
		t.Errorf("no user_id: %v", err)
	}
}

func testBus(t *testing.T) *realtime.Bus {
	t.Helper()
	url := os.Getenv("BILLING_TEST_REDIS_URL")
	if url == "" {
		t.Skip("BILLING_TEST_REDIS_URL is not set")
	}
	b, err := realtime.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

func expectEntity(t *testing.T, ch <-chan live.Event, want string) {
	t.Helper()
	select {
	case ev := <-ch:
		if ev.Entity != want {
			t.Fatalf("entity %q, want %q", ev.Entity, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("no %q event", want)
	}
}

func expectNone(t *testing.T, ch <-chan live.Event) {
	t.Helper()
	select {
	case ev := <-ch:
		t.Fatalf("unexpected event %+v", ev)
	case <-time.After(250 * time.Millisecond):
	}
}

func TestWritesReachTheWorkspaceOnly(t *testing.T) {
	bus := testBus(t)
	e := newEnv(t)
	e.svc = New(e.st, e.fake, WithBus(bus))
	owner, ctx := e.user("owner")
	ws, other := e.family(owner), e.family(owner)
	lctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mine, err := realtime.Subscribe[live.Event](lctx, bus, live.Topic(ws))
	e.ok(err)
	theirs, err := realtime.Subscribe[live.Event](lctx, bus, live.Topic(other))
	e.ok(err)

	r, err := e.svc.CreateBill(ctx, createBill(ws, 1_000_000))
	e.ok(err)
	expectEntity(t, mine, EntityBills)
	_, err = e.svc.RecordPayment(ctx, &billingv1.RecordPaymentRequest{WorkspaceId: ws, BillId: r.Bill.Id, IdempotencyKey: uuid.NewString(), AmountMinor: 100})
	e.ok(err)
	expectEntity(t, mine, EntityBills)
	_, err = e.svc.CreateTemplate(ctx, &billingv1.CreateTemplateRequest{WorkspaceId: ws, IdempotencyKey: uuid.NewString(), Direction: "payable", Name: "Rent", Currency: "VND",
		AmountMinor: 1000, StartOn: "2026-12-01", Recurrence: &billingv1.Recurrence{Unit: "month", Every: 1, DayOfMonth: 1}})
	e.ok(err)
	expectEntity(t, mine, EntityTemplates)
	_, err = e.svc.UpdateSettings(ctx, &billingv1.UpdateSettingsRequest{WorkspaceId: ws, Timezone: "Asia/Tokyo"})
	e.ok(err)
	expectEntity(t, mine, EntitySettings)

	// reads publish nothing; a failed write publishes nothing
	_, err = e.svc.ListBills(ctx, &billingv1.ListBillsRequest{WorkspaceId: ws})
	e.ok(err)
	_, err = e.svc.RecordPayment(ctx, &billingv1.RecordPaymentRequest{WorkspaceId: ws, BillId: r.Bill.Id, IdempotencyKey: uuid.NewString(), AmountMinor: 99_999_999})
	if err == nil {
		t.Fatal("an overpayment succeeded")
	}
	expectNone(t, mine)
	// a preview writes nothing and publishes nothing
	tpls, _ := e.svc.ListTemplates(ctx, &billingv1.ListTemplatesRequest{WorkspaceId: ws})
	_, err = e.svc.UpdateTemplate(ctx, &billingv1.UpdateTemplateRequest{WorkspaceId: ws, TemplateId: tpls.Templates[0].Id, ExpectedVersion: tpls.Templates[0].Version, AmountMinor: 2000, Preview: true})
	e.ok(err)
	expectNone(t, mine)
	// the other workspace heard nothing of all this
	expectNone(t, theirs)
	_ = financev1.TransactionType_TRANSACTION_TYPE_EXPENSE
}

// ResetWorkspaceData with remove = true is the delete of a workspace: the settings go too; without it they stay.
func TestResetWorkspaceDataRemove(t *testing.T) {
	e := newEnv(t)
	owner, octx := e.user("owner")
	ws := e.family(owner)
	_, err := e.svc.CreateBill(octx, createBill(ws, 1000))
	e.ok(err)
	_, err = e.st.Timezone(octx, ws) // the settings row
	e.ok(err)
	settings := func() int {
		var n int
		e.ok(e.pool.QueryRow(context.Background(), `SELECT count(*) FROM billing_workspace_settings WHERE workspace_id = $1`, ws).Scan(&n))
		return n
	}
	_, err = e.svc.ResetWorkspaceData(context.Background(), &billingv1.ResetWorkspaceDataRequest{WorkspaceId: ws})
	e.ok(err)
	if settings() != 1 {
		t.Fatal("a reset keeps the settings")
	}
	_, err = e.svc.ResetWorkspaceData(context.Background(), &billingv1.ResetWorkspaceDataRequest{WorkspaceId: ws, Remove: true})
	e.ok(err)
	if settings() != 0 {
		t.Fatal("a delete removes the settings")
	}
}
