package worker

import (
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/huponx/billing/internal/live"
	"github.com/huponx/billing/internal/store"
	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/realtime"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"go.uber.org/zap"
)

// ---- realtime: what the jobs change is published ----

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

// workerWith is the worker of the test with a bus (and the courier of the test).
func (e *env) workerWith(bus *realtime.Bus) *Worker {
	e.t.Helper()
	w, err := New(Deps{Store: e.st, Finance: e.fin, Courier: notifyclient.New(e.courier), Bus: bus, Log: zap.NewNop(),
		Config: Config{WebOrigin: "https://bill.example.test"}}, WithWorkspaces(append([]string{e.ws}, e.extra...)...))
	if err != nil {
		e.t.Fatal(err)
	}
	return w
}

// listen collects the entities published to the workspace.
func listen(t *testing.T, bus *realtime.Bus, ws string) func() []string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch, err := realtime.Subscribe[live.Event](ctx, bus, live.Topic(ws))
	if err != nil {
		t.Fatal(err)
	}
	return func() []string {
		var got []string
		for {
			select {
			case ev := <-ch:
				got = append(got, ev.Entity)
			case <-time.After(300 * time.Millisecond):
				sort.Strings(got)
				return got
			}
		}
	}
}

func TestJobsPublishWhatTheyChange(t *testing.T) {
	bus := testBus(t)
	e := newEnv(t, "2026-11-15 05:00")
	e.w = e.workerWith(bus)
	ctx := context.Background()
	drain := listen(t, bus, e.ws)

	// nothing to generate, nothing published
	e.ok(e.w.Generate(ctx))
	if got := drain(); len(got) != 0 {
		t.Fatalf("a run that changes nothing published %v", got)
	}

	// generation: a month later the template has new periods
	e.template(e.owner, nil)
	e.now = at("2026-12-20 05:00")
	e.ok(e.w.Generate(ctx))
	if got := drain(); len(got) != 1 || got[0] != live.EntityBills {
		t.Errorf("generate published %v", got)
	}

	// the follow-up of Finance: a payment voided there
	b := e.bill(e.member, 1_000_000, "2026-12-25", nil)
	r := e.mustPay(e.member, b.Id, 600_000, e.acct)
	e.ok(e.w.Poll(ctx)) // the created event of a known payment: nothing changes
	if got := drain(); len(got) != 0 {
		t.Errorf("a known created event published %v", got)
	}
	e.fin.Void(r.Payment.FinanceTransactionId)
	e.ok(e.w.Poll(ctx))
	if got := drain(); len(got) != 1 || got[0] != live.EntityBills {
		t.Errorf("poll published %v", got)
	}

	// an operation too old
	b2 := e.bill(e.member, 500_000, "2026-12-25", nil)
	e.fin.Fail = func(call string) error {
		if call == "CreateTransaction" {
			return errors.New("timeout")
		}
		return nil
	}
	_, _ = e.pay(e.member, b2.Id, 100_000, e.acct)
	e.fin.Fail = nil
	e.exec(`UPDATE billing_payment_operations SET updated_at = now() - interval '16 minutes' WHERE bill_id = $1::uuid`, b2.Id)
	drain()
	e.ok(e.w.Operations(ctx))
	if got := drain(); len(got) != 1 || got[0] != live.EntityBills {
		t.Errorf("operations published %v", got)
	}

	// the hand-over of a member who left: the bills and the templates
	shared := e.bill(e.member, 1_000_000, "2026-12-25", func(r *billingv1.CreateBillRequest) { r.AssigneeId = e.member.UserID })
	_ = shared
	e.template(e.member, func(r *billingv1.CreateTemplateRequest) { r.Name = "Mine" })
	e.exec(`DELETE FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`, e.ws, e.member.UserID)
	drain()
	e.ok(e.w.TransferOwners(ctx))
	got := drain()
	if strings.Join(got, ",") != "bills,templates" {
		t.Errorf("hand-over published %v", got)
	}
}

// ---- notifications of the payments ----

// sentTo lists "event type -> recipients" of what courier got, sorted.
func (e *env) sentTo() []string {
	var out []string
	for _, r := range e.courier.sent() {
		users := append([]string(nil), r.GetUserIds()...)
		for i, u := range users {
			switch u {
			case e.owner.UserID:
				users[i] = "owner"
			case e.admin.UserID:
				users[i] = "admin"
			case e.member.UserID:
				users[i] = "member"
			}
		}
		sort.Strings(users)
		out = append(out, r.GetEventType()+" -> "+strings.Join(users, ","))
	}
	sort.Strings(out)
	return out
}

func (e *env) setSwitches(due, assignment, review bool) {
	e.t.Helper()
	e.exec(`INSERT INTO billing_workspace_settings (workspace_id) VALUES ($1) ON CONFLICT DO NOTHING`, e.ws)
	e.exec(`UPDATE billing_workspace_settings SET notify_due = $2, notify_assignment = $3, notify_review = $4 WHERE workspace_id = $1`, e.ws, due, assignment, review)
}

func TestAPaymentRemovedInFinanceTellsThePeopleOfTheBillOnce(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	// a shared bill of the member assigned to the admin; the owner of the workspace is told of nothing
	b := e.bill(e.member, 1_000_000, "2026-12-25", func(r *billingv1.CreateBillRequest) { r.AssigneeId = e.admin.UserID })
	r := e.mustPay(e.member, b.Id, 600_000, e.acct)
	e.fin.Void(r.Payment.FinanceTransactionId)
	e.ok(e.w.Poll(ctx))
	want := []string{"bill.payment_voided -> admin,member"}
	if got := e.sentTo(); !eq(got, want) {
		t.Fatalf("sent %v, want %v", got, want)
	}
	req := e.courier.sent()[0]
	data := req.GetData().AsMap()
	if data["bill"] != "Electricity" || data["amount"] != "600,000 VND" || data["direction"] != "payable" || data["workspace"] != "Home" ||
		data["link"] != "https://bill.example.test/w/"+e.ws+"/bills/"+b.Id {
		t.Errorf("data %v", data)
	}

	// the daily reconciliation and a second poll meet the same state: nothing more is sent
	e.ok(e.w.Reconcile(ctx))
	e.ok(e.w.Poll(ctx))
	if got := e.sentTo(); !eq(got, want) {
		t.Errorf("after the overlap: %v", got)
	}

	// a personal bill tells its owner only
	p := e.bill(e.member, 400_000, "2026-12-25", func(r *billingv1.CreateBillRequest) { r.Visibility = store.VisibilityPersonal; r.Name = "Mine" })
	pr := e.mustPay(e.member, p.Id, 400_000, e.acct)
	e.fin.Void(pr.Payment.FinanceTransactionId)
	e.ok(e.w.Poll(ctx))
	want = []string{"bill.payment_voided -> admin,member", "bill.payment_voided -> member"}
	if got := e.sentTo(); !eq(got, want) {
		t.Errorf("personal: %v, want %v", got, want)
	}
}

func TestAPaymentThatCannotBeTakenBackNeedsADecision(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000, "2026-12-25", nil)
	r := e.mustPay(e.member, b.Id, 600_000, e.acct)
	tx := r.Payment.FinanceTransactionId
	e.fin.Void(tx)
	e.ok(e.w.Poll(ctx))
	// restored with another amount: it does not match, a person decides
	e.fin.Mutate(tx, func(t *financev1.Transaction) { t.AmountMinor = 650_000 })
	e.fin.Restore(tx)
	e.ok(e.w.Poll(ctx))
	if got := e.payState(r.Payment.Id); !strings.HasPrefix(got, "voided/") || strings.HasSuffix(got, "/") {
		t.Fatalf("not in review: %s", got)
	}
	var review []string
	for _, s := range e.sentTo() {
		if strings.HasPrefix(s, "bill.payment_review") {
			review = append(review, s)
		}
	}
	if !eq(review, []string{"bill.payment_review -> member"}) {
		t.Errorf("review notifications %v (all: %v)", review, e.sentTo())
	}
}

func TestTheSwitchOfReviewSilencesThePaymentNotifications(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	e.setSwitches(true, true, false)
	b := e.bill(e.member, 1_000_000, "2026-12-25", nil)
	r := e.mustPay(e.member, b.Id, 600_000, e.acct)
	e.fin.Void(r.Payment.FinanceTransactionId)
	e.ok(e.w.Poll(ctx))
	if e.payState(r.Payment.Id) != "voided/finance_voided/" {
		t.Fatalf("the void was not applied: %s", e.payState(r.Payment.Id))
	}
	if got := e.sentTo(); len(got) != 0 {
		t.Errorf("sent with the switch off: %v", got)
	}
	// the reminders have their own switch
	e.bill(e.member, 1_000_000, "2026-11-15", nil)
	e.setSwitches(false, true, true)
	e.now = at("2026-11-15 09:00")
	e.ok(e.w.Notify(ctx))
	if got := e.sentTo(); len(got) != 0 {
		t.Errorf("reminders with the switch off: %v", got)
	}
	e.setSwitches(true, true, true)
	e.ok(e.w.Notify(ctx))
	if got := e.sentTo(); len(got) == 0 {
		t.Error("no reminder with the switch on")
	}
}

func TestAnOperationThatStaysPendingTellsItsCreatorAndTheOwner(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	b := e.bill(e.admin, 1_000_000, "2026-12-25", func(r *billingv1.CreateBillRequest) { r.AssigneeId = e.member.UserID })
	e.fin.Fail = func(call string) error {
		if call == "CreateTransaction" {
			return errors.New("timeout")
		}
		return nil
	}
	if _, err := e.pay(e.member, b.Id, 100_000, e.acct); err == nil {
		t.Fatal("no error")
	}
	e.fin.Fail = nil
	e.exec(`UPDATE billing_payment_operations SET updated_at = now() - interval '16 minutes' WHERE bill_id = $1::uuid`, b.Id)
	e.ok(e.w.Operations(ctx))
	want := []string{"bill.payment_failed -> admin,member"}
	if got := e.sentTo(); !eq(got, want) {
		t.Fatalf("sent %v, want %v", got, want)
	}
	// once: the next run of the job and the poll that then finds Finance without the transaction say nothing more
	e.ok(e.w.Operations(ctx))
	e.ok(e.w.Reconcile(ctx))
	if got := e.sentTo(); !eq(got, want) {
		t.Errorf("after more runs: %v", got)
	}
}

func TestHandOverTellsTheNewHolderNotTheOneWhoLeft(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	e.bill(e.member, 1_000_000, "2027-02-25", func(r *billingv1.CreateBillRequest) { r.AssigneeId = e.member.UserID })
	e.template(e.member, func(r *billingv1.CreateTemplateRequest) { r.StartOn = "2027-06-10" }) // no bill yet
	// only the assignee leaves: the owner has the bill already and is told nothing, the new assignee is
	e.bill(e.admin, 300_000, "2027-02-25", func(r *billingv1.CreateBillRequest) { r.AssigneeId = e.member.UserID; r.Name = "Assigned" })
	e.exec(`DELETE FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`, e.ws, e.member.UserID)
	e.ok(e.w.TransferOwners(ctx))
	got := e.sentTo()
	want := []string{"bill.assigned -> admin", "bill.assigned -> owner", "bill.assigned -> owner"}
	if !eq(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
	// a second run hands nothing over and tells nothing
	e.ok(e.w.TransferOwners(ctx))
	if again := e.sentTo(); !eq(again, want) {
		t.Errorf("second run: %v", again)
	}
	// with the switch off nothing is told
	e2 := newEnv(t, "2026-11-15 05:00")
	e2.setSwitches(true, false, true)
	e2.bill(e2.member, 1_000_000, "2027-02-25", nil)
	e2.exec(`DELETE FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`, e2.ws, e2.member.UserID)
	e2.ok(e2.w.TransferOwners(ctx))
	if got := e2.sentTo(); len(got) != 0 {
		t.Errorf("assignment switch off: %v", got)
	}
}
