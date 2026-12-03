package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/billing/internal/notify"
	"github.com/huponx/billing/internal/store"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"go.uber.org/zap"
)

func TestPhase(t *testing.T) {
	today := at("2026-12-15 00:00")
	for _, tt := range []struct {
		due, want string
	}{
		{"2026-12-19", ""}, {"2026-12-18", "due_soon"}, {"2026-12-16", "due_soon"}, {"2026-12-15", "due_today"},
		{"2026-12-14", "overdue"}, {"2026-12-08", "overdue"}, {"2026-12-07", ""}, {"2026-10-01", ""},
	} {
		if got := phase(at(tt.due+" 00:00"), today); got != tt.want {
			t.Errorf("due %s: %q, want %q", tt.due, got, tt.want)
		}
	}
}

// ---- 1. generation ----

func TestOfflineTwoMonthsGeneratesEveryMissedPeriodAndNotifiesOnlyWhatIsFresh(t *testing.T) {
	e := newEnv(t, "2026-09-15 05:00")
	ctx := context.Background()
	monthly := e.template(e.member, nil) // the 10th, since 10 September: 9/10 and 10/10 now
	daily := e.template(e.member, func(r *billingv1.CreateTemplateRequest) {
		r.Name = "Coffee"
		r.Recurrence = &billingv1.Recurrence{Unit: "day", Every: 1}
		r.StartOn = "2026-09-15"
	})
	if got := e.periods(monthly.Id); !eq(got, []string{"2026-09-10", "2026-10-10"}) {
		t.Fatalf("before: %v", got)
	}

	// the worker is down for two months
	e.now = at("2026-12-15 05:00")
	e.ok(e.w.Generate(ctx))
	if got := e.periods(monthly.Id); !eq(got, []string{"2026-09-10", "2026-10-10", "2026-11-10", "2026-12-10", "2027-01-10"}) {
		t.Fatalf("monthly after the outage: %v", got)
	}
	d := e.periods(daily.Id)
	if len(d) != 122 || d[0] != "2026-09-15" || d[len(d)-1] != "2027-01-14" { // 15 Sep .. 14 Jan, no gap, no duplicate
		t.Fatalf("daily: %d periods %v .. %v", len(d), d[0], d[len(d)-1])
	}
	for i := 1; i < len(d); i++ {
		a, _ := time.Parse("2006-01-02", d[i-1])
		b, _ := time.Parse("2006-01-02", d[i])
		if b.Sub(a) != 24*time.Hour {
			t.Fatalf("gap between %s and %s", d[i-1], d[i])
		}
	}
	// the old periods are there and show as overdue (bills of the template, not skipped)
	if n := e.count(`SELECT count(*) FROM billing_bills WHERE template_id = $1::uuid AND lifecycle = 'active'`, monthly.Id); n != 5 {
		t.Errorf("active bills: %d", n)
	}

	// notifications: due_soon only for the days still to come, due_today, overdue only for the last 7 days
	e.ok(e.w.Notify(ctx))
	want := []string{}
	for _, d := range []string{"2026-12-16", "2026-12-17", "2026-12-18"} {
		want = append(want, "bill.due_soon "+d)
	}
	want = append(want, "bill.due_today 2026-12-15")
	for _, d := range []string{"2026-12-08", "2026-12-09", "2026-12-10", "2026-12-11", "2026-12-12", "2026-12-13", "2026-12-14"} {
		want = append(want, "bill.overdue "+d)
	}
	want = append(want, "bill.overdue 2026-12-10") // the monthly rent of the 10th
	sortStrings(want)
	if got := e.sentTypes(); !eq(got, want) {
		t.Errorf("sent:\n got  %v\n want %v", got, want)
	}
	// the second run (an hour later) sends nothing: everything was claimed
	n := len(e.courier.sent())
	e.now = e.now.Add(time.Hour)
	e.ok(e.w.Notify(ctx))
	if got := len(e.courier.sent()); got != n {
		t.Errorf("second run sent %d more", got-n)
	}
}

func TestResumeDoesNotBackfillThePause(t *testing.T) {
	e := newEnv(t, "2026-09-15 05:00")
	ctx := context.Background()
	tpl := e.template(e.member, nil)
	p, err := e.st.PauseTemplate(ctx, e.member, &billingv1.PauseTemplateRequest{WorkspaceId: e.ws, TemplateId: tpl.Id, ExpectedVersion: tpl.Version})
	e.ok(err)
	e.now = at("2026-12-15 05:00")
	e.ok(e.w.Generate(ctx)) // paused: nothing
	if got := e.periods(tpl.Id); !eq(got, []string{"2026-09-10", "2026-10-10"}) {
		t.Fatalf("paused: %v", got)
	}
	_, err = e.st.ResumeTemplate(ctx, e.member, &billingv1.ResumeTemplateRequest{WorkspaceId: e.ws, TemplateId: tpl.Id, ExpectedVersion: p.Template.Version})
	e.ok(err)
	e.ok(e.w.Generate(ctx))
	// 10 Nov and 10 Dec fell in the pause and are not made up; the next one is
	if got := e.periods(tpl.Id); !eq(got, []string{"2026-09-10", "2026-10-10", "2027-01-10"}) {
		t.Errorf("after resume: %v", got)
	}
}

func TestTwoRunsAtOnceDoNotDuplicate(t *testing.T) {
	e := newEnv(t, "2026-09-15 05:00")
	var ids []string
	for i := 0; i < 5; i++ {
		tpl := e.template(e.member, func(r *billingv1.CreateTemplateRequest) {
			r.Name = fmt.Sprintf("Daily %d", i)
			r.Recurrence = &billingv1.Recurrence{Unit: "day", Every: 1}
			r.StartOn = "2026-09-15"
		})
		ids = append(ids, tpl.Id)
	}
	e.now = at("2026-12-15 05:00")
	var wg sync.WaitGroup
	var mu sync.Mutex
	created, runs := 0, 6
	for i := 0; i < runs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := e.st.GeneratePeriods(context.Background(), []string{e.ws})
			mu.Lock()
			created += st.Created
			mu.Unlock()
			if err != nil {
				t.Errorf("run: %v", err)
			}
		}()
	}
	wg.Wait()
	total := 0
	for _, id := range ids {
		d := e.periods(id)
		total += len(d)
		if len(d) != 122 {
			t.Errorf("template %s: %d periods", id, len(d))
		}
	}
	if e.count(`SELECT count(*) FROM (SELECT template_id, period_on FROM billing_bills WHERE workspace_id = $1 GROUP BY 1, 2 HAVING count(*) > 1) d`, e.ws) != 0 {
		t.Error("duplicate periods")
	}
	// the periods created by the runs are exactly the ones after the first 31 of each template (made when they were created)
	if created != total-5*31 {
		t.Errorf("runs created %d, want %d (every period once)", created, total-5*31)
	}
	// and every generation wrote exactly one audit row
	if n := e.count(`SELECT count(*) FROM billing_audit WHERE workspace_id = $1 AND action = 'bill.generated'`, e.ws); n != total {
		t.Errorf("audit rows %d, want %d", n, total)
	}
}

func TestEndOnIsInclusiveInTheWorker(t *testing.T) {
	e := newEnv(t, "2026-09-15 05:00")
	tpl := e.template(e.member, func(r *billingv1.CreateTemplateRequest) { r.EndOn = "2026-12-10" })
	e.now = at("2026-12-15 05:00")
	e.ok(e.w.Generate(context.Background()))
	if got := e.periods(tpl.Id); !eq(got, []string{"2026-09-10", "2026-10-10", "2026-11-10", "2026-12-10"}) {
		t.Errorf("periods: %v (the 10th of December is the end and is generated, January is not)", got)
	}
}

func TestTodayFollowsTheTimeZoneOfTheWorkspace(t *testing.T) {
	e := newEnv(t, "2026-11-01 05:00")
	auckland := e.owner
	e.setTZ(e.ws, "Pacific/Auckland")
	la := e.otherFamily("America/Los_Angeles")
	mk := func(a store.Actor) *billingv1.Template {
		return e.template(a, func(r *billingv1.CreateTemplateRequest) {
			r.Recurrence = &billingv1.Recurrence{Unit: "month", Every: 1, DayOfMonth: 16}
			r.StartOn = "2026-11-01"
		})
	}
	ta, tl := mk(auckland), mk(la)
	if got := e.periods(ta.Id); !eq(got, []string{"2026-11-16"}) {
		t.Fatalf("auckland at creation: %v", got)
	}
	// 20:00 UTC on the 15th is already the 16th in Auckland (horizon 16 Dec) and still the 15th in Los Angeles (horizon 15 Dec)
	e.now = at("2026-11-15 20:00")
	e.ok(e.w.Generate(context.Background()))
	if got := e.periods(ta.Id); !eq(got, []string{"2026-11-16", "2026-12-16"}) {
		t.Errorf("auckland: %v", got)
	}
	if got := e.periods(tl.Id); !eq(got, []string{"2026-11-16"}) {
		t.Errorf("los angeles: %v", got)
	}
	// an hour of the Los Angeles day later it is the 16th there too... eventually
	e.now = at("2026-11-16 08:00")
	e.ok(e.w.Generate(context.Background()))
	if got := e.periods(tl.Id); !eq(got, []string{"2026-11-16", "2026-12-16"}) {
		t.Errorf("los angeles later: %v", got)
	}
}

// ---- 2. notifications ----

func TestNotificationIsClaimedOnceAndGoesToTheRightPeople(t *testing.T) {
	e := newEnv(t, "2026-11-15 00:00") // 07:00 in Ho Chi Minh: too early
	ctx := context.Background()
	shared := e.bill(e.member, 1_000_000, "2026-11-15", func(r *billingv1.CreateBillRequest) { r.AssigneeId = e.admin.UserID; r.Counterparty = "EVN" })
	personal := e.bill(e.member, 500_000, "2026-11-15", func(r *billingv1.CreateBillRequest) { r.Visibility = store.VisibilityPersonal; r.Name = "Gym" })
	recv := e.bill(e.admin, 2_000_000, "2026-11-18", func(r *billingv1.CreateBillRequest) {
		r.Direction = store.DirectionReceivable
		r.Name = "Rent from Lan"
	})
	e.ok(e.w.Notify(ctx))
	if n := len(e.courier.sent()); n != 0 {
		t.Fatalf("sent %d before 08:00 local", n)
	}
	e.now = at("2026-11-15 01:30") // 08:30
	e.ok(e.w.Notify(ctx))
	e.ok(e.w.Notify(ctx)) // the second run sends nothing
	sent := e.courier.sent()
	if len(sent) != 3 {
		t.Fatalf("sent %d: %v", len(sent), e.sentTypes())
	}
	by := map[string]*struct {
		typ   string
		users []string
		data  map[string]any
		key   string
	}{}
	for _, r := range sent {
		by[r.GetData().AsMap()["bill"].(string)] = &struct {
			typ   string
			users []string
			data  map[string]any
			key   string
		}{r.GetEventType(), r.GetUserIds(), r.GetData().AsMap(), r.GetIdempotencyKey()}
	}
	sh := by["Electricity"]
	if sh == nil || sh.typ != notify.TypeDueToday || len(sh.users) != 2 || sh.data["amount"] != "1,000,000 VND" || sh.data["direction"] != "payable" ||
		sh.data["due_on"] != "2026-11-15" || sh.data["counterparty"] != "EVN" || sh.data["workspace"] != "Home" ||
		sh.data["link"] != "https://bill.example.test/w/"+e.ws+"/bills/"+shared.Id {
		t.Errorf("shared: %+v", sh)
	}
	if sh != nil && sh.key != "billing:"+e.ws+":"+shared.Id+":2026-11-15:due_today:due_today" {
		t.Errorf("key %q", sh.key)
	}
	if p := by["Gym"]; p == nil || len(p.users) != 1 || p.users[0] != e.member.UserID || p.data["bill"] == nil {
		t.Errorf("personal bill goes to its owner only: %+v (%s)", p, personal.Id)
	}
	if r := by["Rent from Lan"]; r == nil || r.typ != notify.TypeDueSoon || r.data["direction"] != "receivable" || len(r.users) != 1 || r.users[0] != e.admin.UserID {
		t.Errorf("receivable: %+v (%s)", r, recv.Id)
	}
	if e.count(`SELECT count(*) FROM billing_notification_log WHERE workspace_id = $1 AND key LIKE 'billing:%'`, e.ws) != 3 {
		t.Error("claims")
	}

	// a member who left is not told; a partly paid bill gets the remaining reminder; a paid one nothing
	e.exec(`DELETE FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`, e.ws, e.admin.UserID)
	due2 := e.bill(e.member, 900_000, "2026-11-16", func(r *billingv1.CreateBillRequest) { r.AssigneeId = e.owner.UserID; r.Name = "Water" })
	e.mustPay(e.member, due2.Id, 300_000, "")
	paid := e.bill(e.member, 100_000, "2026-11-16", func(r *billingv1.CreateBillRequest) { r.Name = "Paid" })
	e.mustPay(e.member, paid.Id, 100_000, "")
	e.ok(e.w.Notify(ctx))
	got := e.courier.sent()[3:]
	if len(got) != 1 {
		t.Fatalf("sent %d more", len(got))
	}
	d := got[0].GetData().AsMap()
	if got[0].GetEventType() != notify.TypePartiallyPaid || d["bill"] != "Water" || d["remaining"] != "600,000 VND" || d["paid"] != "300,000 VND" || d["remaining_minor"] != "600000" || len(got[0].GetUserIds()) != 2 {
		t.Errorf("partially paid: %v %v", got[0].GetEventType(), d)
	}
}

func TestAFailedSendGivesTheClaimBack(t *testing.T) {
	e := newEnv(t, "2026-11-15 02:00")
	ctx := context.Background()
	e.bill(e.member, 1_000_000, "2026-11-15", nil)
	boom := true
	e.courier.fail = func() error {
		if boom {
			return errors.New("courier is down")
		}
		return nil
	}
	if err := e.w.Notify(ctx); err == nil {
		t.Fatal("no error from a failed send")
	}
	boom = false
	e.ok(e.w.Notify(ctx))
	e.ok(e.w.Notify(ctx))
	if n := len(e.courier.sent()); n != 1 {
		t.Errorf("sent %d, want 1", n)
	}
}

func TestNoNotificationForSkippedSettledOrFarBills(t *testing.T) {
	e := newEnv(t, "2026-11-15 02:00")
	ctx := context.Background()
	e.bill(e.member, 1_000_000, "2026-11-09", func(r *billingv1.CreateBillRequest) { r.Name = "Too old" }) // overdue for 6 days: yes
	e.bill(e.member, 1_000_000, "2026-11-07", func(r *billingv1.CreateBillRequest) { r.Name = "Older" })   // 8 days: no
	e.bill(e.member, 1_000_000, "2026-11-19", func(r *billingv1.CreateBillRequest) { r.Name = "Later" })   // 4 days ahead: no
	sk := e.bill(e.member, 1_000_000, "2026-11-15", func(r *billingv1.CreateBillRequest) { r.Name = "Skipped" })
	_, err := e.st.SkipBill(ctx, e.member, &billingv1.SkipBillRequest{WorkspaceId: e.ws, BillId: sk.Id, ExpectedVersion: sk.Version})
	e.ok(err)
	e.ok(e.w.Notify(ctx))
	got := e.sentTypes()
	if !eq(got, []string{"bill.overdue 2026-11-09"}) {
		t.Errorf("sent %v", got)
	}
}

// ---- 3. following Finance ----

func TestPollAppliesVoidedRestoredAndCreatedEvents(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000, "2026-11-25", nil)
	r := e.mustPay(e.member, b.Id, 600_000, e.acct)
	tx := r.Payment.FinanceTransactionId
	if tx == "" || e.paid(b.Id) != 600_000 {
		t.Fatalf("payment: %+v", r.Payment)
	}
	e.ok(e.w.Poll(ctx)) // the created event of a payment we know changes nothing
	if e.cursor() != 1 || e.paid(b.Id) != 600_000 {
		t.Fatalf("cursor %d paid %d", e.cursor(), e.paid(b.Id))
	}

	e.fin.Void(tx)
	e.ok(e.w.Poll(ctx))
	if got := e.payState(r.Payment.Id); got != "voided/finance_voided/" || e.paid(b.Id) != 0 || e.cursor() != 2 {
		t.Errorf("voided: %s paid %d cursor %d", got, e.paid(b.Id), e.cursor())
	}
	e.fin.Restore(tx)
	e.ok(e.w.Poll(ctx))
	if got := e.payState(r.Payment.Id); got != "valid//" || e.paid(b.Id) != 600_000 || e.cursor() != 3 {
		t.Errorf("restored: %s paid %d cursor %d", got, e.paid(b.Id), e.cursor())
	}

	// a payment whose caller never came back: Finance recorded it (the answer was lost), the poll completes the operation
	b2 := e.bill(e.member, 400_000, "2026-11-25", nil)
	e.fin.AfterCreate = func() error { return errors.New("answer lost") }
	if _, err := e.pay(e.member, b2.Id, 400_000, e.acct); err == nil {
		t.Fatal("the lost answer was not an error")
	}
	e.fin.AfterCreate = nil
	if got := e.str(`SELECT status FROM billing_payment_operations WHERE bill_id = $1::uuid`, b2.Id); got != "PENDING" {
		t.Fatalf("operation %s", got)
	}
	e.ok(e.w.Poll(ctx))
	if got := e.str(`SELECT status FROM billing_payment_operations WHERE bill_id = $1::uuid`, b2.Id); got != "COMPLETED" || e.paid(b2.Id) != 400_000 {
		t.Errorf("created: operation %s paid %d", got, e.paid(b2.Id))
	}
	if e.cursor() != 4 {
		t.Errorf("cursor %d", e.cursor())
	}
	// the events of other kinds of source are skipped but the cursor goes on
	other := &financev1.CreateTransactionRequest{WorkspaceId: e.ws, IdempotencyKey: uuid.NewString(), Type: financev1.TransactionType_TRANSACTION_TYPE_EXPENSE,
		AccountId: e.acct, AmountMinor: 1, OccurredOn: "2026-11-15", Source: &financev1.TransactionSource{Type: "INSTALLMENT", Id: uuid.NewString()}}
	if _, err := e.fin.CreateTransaction(ctx, other); err != nil {
		t.Fatal(err)
	}
	e.ok(e.w.Poll(ctx))
	if e.cursor() != 5 {
		t.Errorf("cursor after a foreign source: %d", e.cursor())
	}
}

func TestCursorLostAfterPurgeRunsAFullReconciliation(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000, "2026-11-25", nil)
	r := e.mustPay(e.member, b.Id, 600_000, e.acct) // event 1
	e.fin.Void(r.Payment.FinanceTransactionId)      // event 2, that the worker never sees
	e.fin.Purge(2)                                  // Finance's retention deleted both
	e.ok(e.w.Poll(ctx))
	if got := e.payState(r.Payment.Id); got != "voided/finance_voided/" || e.paid(b.Id) != 0 {
		t.Errorf("reconciled: %s paid %d", got, e.paid(b.Id))
	}
	if e.cursor() != 2 {
		t.Errorf("cursor %d, want the maximum read before the pages (2)", e.cursor())
	}
	// the next poll reads from there
	e.fin.Restore(r.Payment.FinanceTransactionId) // event 3
	e.ok(e.w.Poll(ctx))
	if got := e.payState(r.Payment.Id); got != "valid//" || e.cursor() != 3 {
		t.Errorf("after: %s cursor %d", got, e.cursor())
	}
}

func TestCursorAheadOfFinanceRunsAFullReconciliation(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000, "2026-11-25", nil)
	r := e.mustPay(e.member, b.Id, 600_000, e.acct)
	e.ok(e.w.Poll(ctx))
	e.fin.Void(r.Payment.FinanceTransactionId)
	e.fin.ResetEvents() // a Finance database restored from a backup: the ids start again
	if e.cursor() != 1 {
		t.Fatalf("cursor %d", e.cursor())
	}
	e.ok(e.w.Poll(ctx))
	if got := e.payState(r.Payment.Id); got != "voided/finance_voided/" || e.paid(b.Id) != 0 {
		t.Errorf("reconciled: %s paid %d", got, e.paid(b.Id))
	}
	if e.cursor() != 0 {
		t.Errorf("cursor %d, want 0 (the max of the reset Finance)", e.cursor())
	}
}

func TestReconciliationAndPollOverlapIdempotently(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000, "2026-11-25", nil)
	r := e.mustPay(e.member, b.Id, 600_000, e.acct)
	e.fin.Void(r.Payment.FinanceTransactionId)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _ = e.w.Poll(ctx) }()
		go func() { defer wg.Done(); _ = e.w.Reconcile(ctx) }()
	}
	wg.Wait()
	e.ok(e.w.Poll(ctx))
	e.ok(e.w.Reconcile(ctx))
	if got := e.payState(r.Payment.Id); got != "voided/finance_voided/" || e.paid(b.Id) != 0 {
		t.Errorf("state %s paid %d", got, e.paid(b.Id))
	}
	if n := e.count(`SELECT count(*) FROM billing_audit WHERE bill_id = $1::uuid AND action = 'payment.finance_voided'`, b.Id); n != 1 {
		t.Errorf("voided %d times", n)
	}
	// and applying the same thing again changes nothing, not even the version
	v := e.str(`SELECT version::text FROM billing_bills WHERE id = $1::uuid`, b.Id)
	e.ok(e.w.Reconcile(ctx))
	if v2 := e.str(`SELECT version::text FROM billing_bills WHERE id = $1::uuid`, b.Id); v2 != v {
		t.Errorf("version %s -> %s", v, v2)
	}
}

func TestOrphanTransactionIsReportedNotDeleted(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	orphan := uuid.NewString()
	tr, err := e.fin.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: e.ws, IdempotencyKey: uuid.NewString(),
		Type: financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, AccountId: e.acct, AmountMinor: 77_000, OccurredOn: "2026-11-15",
		Source: &financev1.TransactionSource{Type: store.SourceBillPayment, Id: orphan}})
	e.ok(err)
	e.ok(e.w.Reconcile(ctx))
	e.ok(e.w.Reconcile(ctx)) // the next day finds it again and does not write it twice
	if n := e.count(`SELECT count(*) FROM billing_audit WHERE workspace_id = $1 AND action = 'finance.orphan_transaction' AND detail->>'payment_id' = $2`, e.ws, orphan); n != 1 {
		t.Errorf("orphan audit rows: %d", n)
	}
	if got := e.fin.Transaction(tr.Id); got == nil || got.Voided {
		t.Error("the orphan transaction was touched")
	}
	// the same through the poll: it reports once and the cursor moves on
	e.ok(e.st.SetFinanceCursor(ctx, 0))
	e.ok(e.w.Poll(ctx))
	if n := e.count(`SELECT count(*) FROM billing_audit WHERE workspace_id = $1 AND action = 'finance.orphan_transaction'`, e.ws); n != 1 {
		t.Errorf("after the poll: %d rows", n)
	}
	if e.cursor() != 1 {
		t.Errorf("cursor %d", e.cursor())
	}
	// a voided orphan is no longer money anywhere: not reported
	e2 := uuid.NewString()
	t2, _ := e.fin.CreateTransaction(ctx, &financev1.CreateTransactionRequest{WorkspaceId: e.ws, IdempotencyKey: uuid.NewString(),
		Type: financev1.TransactionType_TRANSACTION_TYPE_EXPENSE, AccountId: e.acct, AmountMinor: 5, OccurredOn: "2026-11-15",
		Source: &financev1.TransactionSource{Type: store.SourceBillPayment, Id: e2}})
	e.fin.Void(t2.Id)
	e.ok(e.w.Reconcile(ctx))
	if n := e.count(`SELECT count(*) FROM billing_audit WHERE workspace_id = $1 AND detail->>'payment_id' = $2`, e.ws, e2); n != 0 {
		t.Errorf("voided orphan reported %d times", n)
	}
}

func TestAFinanceThatDoesNotAnswerChangesNothing(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000, "2026-11-25", nil)
	r := e.mustPay(e.member, b.Id, 600_000, e.acct)
	e.fin.Fail = func(call string) error {
		if call == "ListTransactionsBySource" {
			return errors.New("unavailable")
		}
		return nil
	}
	if err := e.w.Reconcile(ctx); err == nil {
		t.Error("no error")
	}
	if got := e.payState(r.Payment.Id); got != "valid//" {
		t.Errorf("payment %s: a missing answer must not mean a missing transaction", got)
	}
}

// ---- 5. operations ----

func TestStalePendingOperationBecomesReconciliationRequired(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000, "2026-11-25", nil)
	e.fin.Fail = func(call string) error {
		if call == "CreateTransaction" {
			return errors.New("timeout") // unknown outcome: the operation stays PENDING
		}
		return nil
	}
	if _, err := e.pay(e.member, b.Id, 100_000, e.acct); err == nil {
		t.Fatal("no error")
	}
	if _, err := e.pay(e.member, b.Id, 200_000, e.acct); err == nil {
		t.Fatal("no error")
	}
	e.fin.Fail = nil
	if n := e.count(`SELECT count(*) FROM billing_payment_operations WHERE bill_id = $1::uuid AND status = 'PENDING'`, b.Id); n != 2 {
		t.Fatalf("pending %d", n)
	}
	e.ok(e.w.Operations(ctx)) // too young
	if n := e.count(`SELECT count(*) FROM billing_payment_operations WHERE bill_id = $1::uuid AND status = 'PENDING'`, b.Id); n != 2 {
		t.Fatalf("young operations touched: %d", n)
	}
	e.exec(`UPDATE billing_payment_operations SET updated_at = now() - interval '16 minutes' WHERE bill_id = $1::uuid AND amount_minor = 100000`, b.Id)
	e.ok(e.w.Operations(ctx))
	e.ok(e.w.Operations(ctx))
	if got := e.str(`SELECT status FROM billing_payment_operations WHERE bill_id = $1::uuid AND amount_minor = 100000`, b.Id); got != "RECONCILIATION_REQUIRED" {
		t.Errorf("old operation %s", got)
	}
	if got := e.str(`SELECT status FROM billing_payment_operations WHERE bill_id = $1::uuid AND amount_minor = 200000`, b.Id); got != "PENDING" {
		t.Errorf("young operation %s", got)
	}
	if n := e.count(`SELECT count(*) FROM billing_audit WHERE bill_id = $1::uuid AND action = 'payment.operation_reconciliation'`, b.Id); n != 1 {
		t.Errorf("audit rows %d", n)
	}
	// the amount stays held: 300k of the 1M are reserved, so 800k more is refused
	if _, err := e.pay(e.member, b.Id, 800_000, ""); err == nil {
		t.Error("the held amount was released")
	}
}

func TestPostedOperationIsCompletedByTheWorker(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000, "2026-11-25", nil)
	e.fin.AfterCreate = func() error { return errors.New("answer lost") }
	if _, err := e.pay(e.member, b.Id, 400_000, e.acct); err == nil {
		t.Fatal("no error")
	}
	e.fin.AfterCreate = nil
	txs := e.fin.Transactions()
	if len(txs) != 1 {
		t.Fatalf("transactions %d", len(txs))
	}
	// Finance wrote it and the operation got as far as FINANCE_POSTED, then the completion failed
	e.exec(`UPDATE billing_payment_operations SET status = 'FINANCE_POSTED', finance_transaction_id = $2::uuid WHERE bill_id = $1::uuid`, b.Id, txs[0].Id)
	e.ok(e.w.Operations(ctx))
	if got := e.str(`SELECT status FROM billing_payment_operations WHERE bill_id = $1::uuid`, b.Id); got != "COMPLETED" || e.paid(b.Id) != 400_000 {
		t.Errorf("operation %s paid %d", got, e.paid(b.Id))
	}
	if n := e.count(`SELECT count(*) FROM billing_payments WHERE bill_id = $1::uuid AND state = 'valid'`, b.Id); n != 1 {
		t.Errorf("payments %d", n)
	}
	if len(e.fin.Transactions()) != 1 {
		t.Error("a second transaction at Finance")
	}
	e.ok(e.w.Operations(ctx)) // idempotent
	if e.paid(b.Id) != 400_000 {
		t.Error("paid changed")
	}
}

// ---- 4. the safety net ----

func TestDailyReconciliationRepairsPaidMinor(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000, "2026-11-25", nil)
	e.mustPay(e.member, b.Id, 300_000, "")
	e.exec(`UPDATE billing_bills SET paid_minor = 900000 WHERE id = $1::uuid`, b.Id)
	e.ok(e.w.Reconcile(ctx))
	if e.paid(b.Id) != 300_000 {
		t.Errorf("paid %d", e.paid(b.Id))
	}
	if n := e.count(`SELECT count(*) FROM billing_audit WHERE bill_id = $1::uuid AND action = 'bill.paid_repaired'`, b.Id); n != 1 {
		t.Errorf("audit %d", n)
	}
}

// ---- 6. owner left ----

func TestOwnerLeftSharedWorkIsHandedToTheWorkspaceOwner(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	shared := e.bill(e.member, 1_000_000, "2026-11-25", func(r *billingv1.CreateBillRequest) { r.AssigneeId = e.member.UserID })
	stays := e.bill(e.admin, 1_000_000, "2026-11-25", func(r *billingv1.CreateBillRequest) { r.AssigneeId = e.admin.UserID; r.Name = "Admin's" })
	onlyAssignee := e.bill(e.admin, 1_000_000, "2026-11-25", func(r *billingv1.CreateBillRequest) { r.AssigneeId = e.member.UserID; r.Name = "Assigned" })
	personal := e.bill(e.member, 1_000_000, "2026-11-25", func(r *billingv1.CreateBillRequest) { r.Visibility = store.VisibilityPersonal; r.Name = "Mine" })
	sharedT := e.template(e.member, nil)
	personalT := e.template(e.member, func(r *billingv1.CreateTemplateRequest) {
		r.Visibility = store.VisibilityPersonal
		r.Name = "Mine monthly"
	})
	e.exec(`DELETE FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`, e.ws, e.member.UserID)

	e.ok(e.w.TransferOwners(ctx))
	owner := func(table, id string) string {
		return e.str(`SELECT owner_id::text || ' ' || assignee_id::text FROM `+table+` WHERE id = $1::uuid`, id)
	}
	if got := owner("billing_bills", shared.Id); got != e.owner.UserID+" "+e.owner.UserID {
		t.Errorf("shared bill: %s", got)
	}
	if got := owner("billing_bills", onlyAssignee.Id); got != e.admin.UserID+" "+e.admin.UserID {
		t.Errorf("a bill whose assignee left goes to its owner: %s", got)
	}
	if got := owner("billing_bills", stays.Id); got != e.admin.UserID+" "+e.admin.UserID {
		t.Errorf("untouched bill: %s", got)
	}
	if got := owner("billing_bills", personal.Id); got != e.member.UserID+" "+e.member.UserID {
		t.Errorf("a personal bill stays with its owner: %s", got)
	}
	if got := owner("billing_templates", sharedT.Id); got != e.owner.UserID+" "+e.owner.UserID {
		t.Errorf("shared template: %s", got)
	}
	if got := e.str(`SELECT status FROM billing_templates WHERE id = $1::uuid`, personalT.Id); got != "paused" {
		t.Errorf("personal template %s", got)
	}
	if got := e.str(`SELECT status FROM billing_templates WHERE id = $1::uuid`, sharedT.Id); got != "active" {
		t.Errorf("shared template %s", got)
	}
	if n := e.count(`SELECT count(*) FROM billing_audit WHERE workspace_id = $1 AND action = 'bill.owner_transferred' AND bill_id = $2::uuid AND detail->>'to' = $3`, e.ws, shared.Id, e.owner.UserID); n != 1 {
		t.Errorf("bill audit %d", n)
	}
	if n := e.count(`SELECT count(*) FROM billing_audit WHERE workspace_id = $1 AND action = 'template.owner_transferred' AND template_id = $2::uuid`, e.ws, sharedT.Id); n != 1 {
		t.Errorf("template audit %d", n)
	}
	if n := e.count(`SELECT count(*) FROM billing_audit WHERE workspace_id = $1 AND action = 'template.paused' AND template_id = $2::uuid`, e.ws, personalT.Id); n != 1 {
		t.Errorf("pause audit %d", n)
	}
	// nothing more the second time
	before := e.count(`SELECT count(*) FROM billing_audit WHERE workspace_id = $1`, e.ws)
	e.ok(e.w.TransferOwners(ctx))
	if after := e.count(`SELECT count(*) FROM billing_audit WHERE workspace_id = $1`, e.ws); after != before {
		t.Errorf("audit rows %d -> %d", before, after)
	}
	// and the paused personal template is not generated any more
	e.now = at("2026-12-20 05:00")
	e.ok(e.w.Generate(ctx))
	if got := e.periods(personalT.Id); len(got) != 4 { // those made at creation, none since
		t.Errorf("paused template generated: %v", got)
	}
}

// ---- 7. purge ----

func TestPurgeDeletesOldKeysAndClaims(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	oldKey, newKey := uuid.NewString(), uuid.NewString()
	for _, k := range []struct {
		key, age string
	}{{oldKey, "8 days"}, {newKey, "1 hour"}} {
		e.exec(`INSERT INTO billing_idempotency_keys (workspace_id, user_id, key, rpc, request_hash, created_at) VALUES ($1, $2, $3::uuid, 'x', '\x00', now() - $4::interval)`,
			e.ws, e.member.UserID, k.key, k.age)
	}
	e.exec(`INSERT INTO billing_notification_log (workspace_id, key, period, sent_at) VALUES ($1, 'old', 'p', now() - interval '61 days'), ($1, 'new', 'p', now() - interval '2 days')`, e.ws)
	e.w.cfg.AuditRetention = 365 * 24 * time.Hour
	e.exec(`INSERT INTO billing_audit (workspace_id, action, detail, created_at) VALUES
		($1, 'bill.created', '{"mark":"old"}', now() - interval '366 days'), ($1, 'bill.created', '{"mark":"new"}', now() - interval '364 days'),
		($1, 'finance.orphan_transaction', '{"mark":"orphan"}', now() - interval '400 days')`, e.ws)
	e.ok(e.w.Purge(ctx))
	for mark, want := range map[string]int{"old": 0, "new": 1, "orphan": 1} {
		if n := e.count(`SELECT count(*) FROM billing_audit WHERE workspace_id = $1 AND detail->>'mark' = $2`, e.ws, mark); n != want {
			t.Errorf("audit %s: %d rows, want %d", mark, n, want)
		}
	}
	if e.count(`SELECT count(*) FROM billing_idempotency_keys WHERE workspace_id = $1 AND key IN ($2::uuid)`, e.ws, oldKey) != 0 ||
		e.count(`SELECT count(*) FROM billing_idempotency_keys WHERE workspace_id = $1 AND key = $2::uuid`, e.ws, newKey) != 1 {
		t.Error("idempotency keys")
	}
	if e.count(`SELECT count(*) FROM billing_notification_log WHERE workspace_id = $1 AND key = 'old'`, e.ws) != 0 ||
		e.count(`SELECT count(*) FROM billing_notification_log WHERE workspace_id = $1 AND key = 'new'`, e.ws) != 1 {
		t.Error("notification log")
	}
}

// ---- the loops ----

func TestStartRunsTheLoops(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	b := e.bill(e.member, 1_000_000, "2026-11-25", nil)
	r := e.mustPay(e.member, b.Id, 600_000, e.acct)
	e.fin.Void(r.Payment.FinanceTransactionId)
	tpl := e.template(e.member, nil)
	e.now = at("2026-12-15 05:00")

	w, err := New(Deps{Store: e.st, Finance: e.fin, Courier: nil, Log: zap.NewNop(), Config: Config{FinancePollEvery: 20 * time.Millisecond, GenerateEvery: 50 * time.Millisecond}},
		WithWorkspaces(e.ws), WithSender(nil))
	e.ok(err)
	ctx, cancel := context.WithCancel(context.Background())
	w.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e.payState(r.Payment.Id) == "voided/finance_voided/" && len(e.periods(tpl.Id)) == 5 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if got := e.payState(r.Payment.Id); got != "voided/finance_voided/" {
		t.Errorf("the poll loop did not apply the event: %s", got)
	}
	if got := e.periods(tpl.Id); len(got) != 5 {
		t.Errorf("the generate loop: %v", got)
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
