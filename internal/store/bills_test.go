package store

import (
	"context"
	"testing"
	"time"

	"github.com/huponx/billing/internal/status"
	"github.com/huponx/gocommon/financeclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	"google.golang.org/grpc/codes"
)

func TestPersonalBillIsInvisibleToOthers(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	mine := e.bill(e.member, 500_000, personal())
	shared := e.bill(e.member, 300_000)

	for _, who := range []struct {
		name string
		a    Actor
	}{{"the owner of the workspace", e.owner}, {"an admin", e.admin}, {"another member", e.other}} {
		_, err := e.st.GetBill(ctx, who.a, &billingv1.GetBillRequest{WorkspaceId: e.ws, BillId: mine.Id})
		e.wantReason(err, ReasonBillNotFound, who.name+" gets the personal bill")
		if has(e.list(who.a, "all"), mine.Id) {
			t.Errorf("%s lists the personal bill", who.name)
		}
		if !has(e.list(who.a, "all"), shared.Id) {
			t.Errorf("%s does not list the shared bill", who.name)
		}
		_, err = e.st.ListPayments(ctx, who.a, &billingv1.ListPaymentsRequest{WorkspaceId: e.ws, BillId: mine.Id})
		e.wantReason(err, ReasonBillNotFound, who.name+" lists its payments")
		_, err = e.st.UpdateBill(ctx, who.a, &billingv1.UpdateBillRequest{WorkspaceId: e.ws, BillId: mine.Id, ExpectedVersion: 1, Name: "x"})
		e.wantReason(err, ReasonBillNotFound, who.name+" updates it")
		_, err = e.pay(who.a, mine.Id, 100)
		e.wantReason(err, ReasonBillNotFound, who.name+" pays it")
	}
	if !has(e.list(e.member, "all"), mine.Id) {
		t.Error("the owner does not see the personal bill")
	}
	// the overview of the others leaves it out
	ov, err := e.st.GetOverview(ctx, e.owner, &billingv1.GetOverviewRequest{WorkspaceId: e.ws})
	e.ok(err)
	if ov.Payable[0].TotalMinor != 300_000 {
		t.Errorf("the owner's overview adds %d, want 300000 (the shared bill only)", ov.Payable[0].TotalMinor)
	}
	ov, err = e.st.GetOverview(ctx, e.member, &billingv1.GetOverviewRequest{WorkspaceId: e.ws})
	e.ok(err)
	if ov.Payable[0].TotalMinor != 800_000 {
		t.Errorf("the member's overview adds %d, want 800000", ov.Payable[0].TotalMinor)
	}
	// the activity too
	act, err := e.st.ListActivity(ctx, e.owner, &billingv1.ListActivityRequest{WorkspaceId: e.ws})
	e.ok(err)
	for _, it := range act.Items {
		if it.BillId == mine.Id {
			t.Error("the activity of the owner shows the personal bill")
		}
	}
}

func TestWhoMayChangeABill(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 500_000, assignedTo(e.other.UserID))
	update := func(a Actor) error {
		cur := e.get(e.member, b.Id)
		_, err := e.st.UpdateBill(ctx, a, &billingv1.UpdateBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: cur.Version, Name: "Power"})
		return err
	}
	e.ok(update(e.member))
	e.ok(update(e.other)) // the assignee
	e.ok(update(e.admin))
	e.ok(update(e.owner))
	stranger := e.join("stranger", "member")
	e.wantReason(update(stranger), ReasonNotAllowed, "a member who is neither owner nor assignee")
	if e.get(stranger, b.Id).CanWrite {
		t.Error("can_write for a stranger")
	}
	_, err := e.pay(stranger, b.Id, 100)
	e.wantReason(err, ReasonNotAllowed, "a stranger pays")
	_, err = e.adjust(stranger, e.get(stranger, b.Id), fixedDiscount(10), "x")
	e.wantReason(err, ReasonNotAllowed, "a stranger adjusts")

	// a personal bill is only its owner's: not even an admin
	p := e.bill(e.member, 100_000, personal())
	if _, err := e.st.CreateBill(ctx, e.member, &billingv1.CreateBillRequest{WorkspaceId: e.ws, IdempotencyKey: key(), Direction: DirectionPayable, Name: "x",
		Currency: vnd, AmountMinor: 1, DueOn: today, Visibility: VisibilityPersonal, AssigneeId: e.other.UserID}); code(err) != codes.InvalidArgument {
		t.Errorf("a personal bill assigned to someone else: %v", err)
	}
	if !e.get(e.member, p.Id).CanWrite {
		t.Error("the owner of a personal bill cannot write it")
	}
	// an assignee must belong to the workspace
	outsider := e.user("outsider")
	_, err = e.st.CreateBill(ctx, e.member, &billingv1.CreateBillRequest{WorkspaceId: e.ws, IdempotencyKey: key(), Direction: DirectionPayable, Name: "x",
		Currency: vnd, AmountMinor: 1, DueOn: today, AssigneeId: outsider})
	e.wantReason(err, ReasonNotMember, "an assignee outside the workspace")
}

func TestVisibilityChange(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 500_000, personal())
	// personal -> shared
	r, err := e.st.UpdateBill(ctx, e.member, &billingv1.UpdateBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: b.Version, Visibility: VisibilityShared})
	e.ok(err)
	if !has(e.list(e.other, "all"), b.Id) {
		t.Error("a bill made shared is not seen by the others")
	}
	// only the owner changes it
	_, err = e.st.UpdateBill(ctx, e.admin, &billingv1.UpdateBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: r.Bill.Version, Visibility: VisibilityPersonal})
	e.wantReason(err, ReasonOwnerOnly, "an admin makes it personal")
	// someone else records a payment: shared -> personal is refused
	e.mustPay(e.admin, b.Id, 100_000)
	cur := e.get(e.member, b.Id)
	_, err = e.st.UpdateBill(ctx, e.member, &billingv1.UpdateBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: cur.Version, Visibility: VisibilityPersonal})
	e.wantReason(err, ReasonVisibilityChange, "personal after a payment of someone else")
	// without payments of others it works, and the assignee becomes the owner
	c := e.bill(e.member, 1000, assignedTo(e.other.UserID))
	r2, err := e.st.UpdateBill(ctx, e.member, &billingv1.UpdateBillRequest{WorkspaceId: e.ws, BillId: c.Id, ExpectedVersion: c.Version, Visibility: VisibilityPersonal})
	e.ok(err)
	if r2.Bill.Visibility != VisibilityPersonal || r2.Bill.AssigneeId != e.member.UserID {
		t.Errorf("shared -> personal: %+v", r2.Bill)
	}
}

func TestCurrencyRules(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	_, err := e.st.CreateBill(ctx, e.member, &billingv1.CreateBillRequest{WorkspaceId: e.ws, IdempotencyKey: key(), Direction: DirectionPayable, Name: "x",
		Currency: "XXX", AmountMinor: 1, DueOn: today})
	e.wantReason(err, ReasonUnknownCurrency, "unknown currency")
	b := e.bill(e.member, 1_000_000)
	// the amount and the currency cannot be changed by an update
	up, err := e.st.UpdateBill(ctx, e.member, &billingv1.UpdateBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: b.Version, Name: "Renamed"})
	e.ok(err)
	if up.Bill.AmountMinor != 1_000_000 || up.Bill.Currency != vnd || up.Bill.Name != "Renamed" {
		t.Errorf("update: %+v", up.Bill)
	}
	// an account in another currency: refused, the operation fails and releases what it held
	usd := e.account("USD", true)
	k := key()
	_, err = e.pay(e.member, b.Id, 100_000, viaAccount(usd), withKey(k))
	e.wantReason(err, ReasonCurrencyMismatch, "pay from a USD account")
	if got := e.opStatus(k); got != OpFailed {
		t.Errorf("operation %s, want FAILED", got)
	}
	if got := e.get(e.member, b.Id); got.RemainingMinor != 1_000_000 || got.PaidMinor != 0 {
		t.Errorf("after the refusal: remaining %d paid %d", got.RemainingMinor, got.PaidMinor)
	}
	if e.expenses() != 0 {
		t.Error("a transaction was created in the wrong currency")
	}
	// the same key answers the same error without asking Finance again
	calls := e.fin.Calls("GetAccount")
	_, err = e.pay(e.member, b.Id, 100_000, viaAccount(usd), withKey(k))
	e.wantReason(err, ReasonCurrencyMismatch, "retry of the failed key")
	if e.fin.Calls("GetAccount") != calls {
		t.Error("a retry of a failed operation asked Finance again")
	}
	// an account that cannot be written
	ro := e.account(vnd, false)
	_, err = e.pay(e.member, b.Id, 100_000, viaAccount(ro))
	e.wantReason(err, ReasonFinanceRejected, "a read-only account")
}

func TestCategoryValidation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	create := func(dir, cat string) error {
		_, err := e.st.CreateBill(ctx, e.member, &billingv1.CreateBillRequest{WorkspaceId: e.ws, IdempotencyKey: key(), Direction: dir, Name: "x",
			Currency: vnd, AmountMinor: 100, DueOn: today, FinanceCategoryId: cat})
		return err
	}
	e.ok(create(DirectionPayable, e.cats["electricity"]))
	e.ok(create(DirectionReceivable, e.cats["salary"]))
	e.ok(create(DirectionPayable, ""))
	e.wantReason(create(DirectionPayable, e.cats["salary"]), ReasonCategoryKind, "an income category on a payable")
	e.wantReason(create(DirectionReceivable, e.cats["electricity"]), ReasonCategoryKind, "an expense category on a receivable")
	e.wantReason(create(DirectionPayable, e.cats["old"]), ReasonCategoryArchived, "an archived category")
	e.wantReason(create(DirectionPayable, e.cats["transfer_fee"]), ReasonCategoryProtected, "a protected category")
	e.wantReason(create(DirectionPayable, key()), ReasonCategoryNotFound, "an unknown category")
	// the update checks a changed category only
	b := e.bill(e.member, 100, inCategory(e.cats["electricity"]))
	_, err := e.st.UpdateBill(ctx, e.member, &billingv1.UpdateBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: b.Version, FinanceCategoryId: e.cats["old"]})
	e.wantReason(err, ReasonCategoryArchived, "update to an archived category")
	// templates too
	_, err = e.st.CreateTemplate(ctx, e.member, e.templateReq(func(r *billingv1.CreateTemplateRequest) { r.FinanceCategoryId = e.cats["salary"] }))
	e.wantReason(err, ReasonCategoryKind, "template category kind")
}

func TestSkipCancelAndTransfer(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 1_000_000)
	// skip and un-skip
	r, err := e.st.SkipBill(ctx, e.member, &billingv1.SkipBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: b.Version})
	e.ok(err)
	if r.Bill.Status != status.Skipped || r.Bill.Lifecycle != "skipped" {
		t.Errorf("skip: %+v", r.Bill)
	}
	_, err = e.pay(e.member, b.Id, 1000)
	e.wantReason(err, ReasonBillNotActive, "pay a skipped bill")
	_, err = e.adjust(e.member, r.Bill, fixedDiscount(1000), "x")
	e.wantReason(err, ReasonBillNotActive, "adjust a skipped bill")
	if ov, _ := e.st.GetOverview(ctx, e.member, &billingv1.GetOverviewRequest{WorkspaceId: e.ws}); len(ov.Payable) != 0 {
		t.Errorf("a skipped bill counts in the overview: %+v", ov.Payable)
	}
	r, err = e.st.SkipBill(ctx, e.member, &billingv1.SkipBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: r.Bill.Version, Undo: true})
	e.ok(err)
	if r.Bill.Lifecycle != "active" {
		t.Errorf("undo: %+v", r.Bill)
	}
	// a stale version is refused
	_, err = e.st.SkipBill(ctx, e.member, &billingv1.SkipBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: b.Version})
	e.wantReason(err, ReasonStale, "stale skip")

	// a valid payment blocks skip and cancel; voiding it unblocks
	p := e.mustPay(e.member, b.Id, 400_000)
	cur := e.get(e.member, b.Id)
	_, err = e.st.SkipBill(ctx, e.member, &billingv1.SkipBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: cur.Version})
	e.wantReason(err, ReasonBillHasPayments, "skip with a payment")
	_, err = e.st.CancelBill(ctx, e.member, &billingv1.CancelBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: cur.Version, Reason: "mistake"})
	e.wantReason(err, ReasonBillHasPayments, "cancel with a payment")
	_, err = e.st.VoidPayment(ctx, e.member, &billingv1.VoidPaymentRequest{WorkspaceId: e.ws, PaymentId: p.Payment.Id})
	e.ok(err)
	cur = e.get(e.member, b.Id)
	_, err = e.st.CancelBill(ctx, e.member, &billingv1.CancelBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: cur.Version})
	e.wantReason(err, ReasonInvalidField, "cancel without a reason")
	c, err := e.st.CancelBill(ctx, e.member, &billingv1.CancelBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: cur.Version, Reason: "duplicate"})
	e.ok(err)
	if c.Bill.Status != status.Cancelled || c.Bill.CancelReason != "duplicate" {
		t.Errorf("cancel: %+v", c.Bill)
	}
	_, err = e.st.SkipBill(ctx, e.member, &billingv1.SkipBillRequest{WorkspaceId: e.ws, BillId: b.Id, ExpectedVersion: c.Bill.Version, Undo: true})
	e.wantReason(err, ReasonBillNotActive, "a cancelled bill is not un-skipped")
	_, err = e.pay(e.member, b.Id, 100)
	e.wantReason(err, ReasonBillNotActive, "pay a cancelled bill")

	// an operation in flight blocks skip and cancel
	d := e.bill(e.member, 500_000)
	e.fin.Fail = func(call string) error {
		if call == "CreateTransaction" {
			return financeclient.Unavailable()
		}
		return nil
	}
	k := key()
	_, err = e.pay(e.member, d.Id, 100_000, viaAccount(e.acct), withKey(k))
	e.wantReason(err, ReasonFinanceUnavailable, "finance does not answer")
	cur = e.get(e.member, d.Id)
	_, err = e.st.SkipBill(ctx, e.member, &billingv1.SkipBillRequest{WorkspaceId: e.ws, BillId: d.Id, ExpectedVersion: cur.Version})
	e.wantReason(err, ReasonOperationInFlight, "skip with an operation in flight")
	_, err = e.st.CancelBill(ctx, e.member, &billingv1.CancelBillRequest{WorkspaceId: e.ws, BillId: d.Id, ExpectedVersion: cur.Version, Reason: "x"})
	e.wantReason(err, ReasonOperationInFlight, "cancel with an operation in flight")

	// transfer: shared only, by the owner or an admin, to a member
	t1 := e.bill(e.member, 1000)
	_, err = e.st.TransferBillOwner(ctx, e.other, &billingv1.TransferBillOwnerRequest{WorkspaceId: e.ws, BillId: t1.Id, ExpectedVersion: t1.Version, NewOwnerId: e.other.UserID})
	e.wantReason(err, ReasonOwnerOnly, "a member hands over a bill of another")
	_, err = e.st.TransferBillOwner(ctx, e.member, &billingv1.TransferBillOwnerRequest{WorkspaceId: e.ws, BillId: t1.Id, ExpectedVersion: t1.Version, NewOwnerId: e.user("nomember")})
	e.wantReason(err, ReasonNotMember, "to a non member")
	tr, err := e.st.TransferBillOwner(ctx, e.admin, &billingv1.TransferBillOwnerRequest{WorkspaceId: e.ws, BillId: t1.Id, ExpectedVersion: t1.Version, NewOwnerId: e.other.UserID})
	e.ok(err)
	if tr.Bill.OwnerId != e.other.UserID {
		t.Errorf("transfer: %+v", tr.Bill)
	}
	pb := e.bill(e.member, 1000, personal())
	_, err = e.st.TransferBillOwner(ctx, e.member, &billingv1.TransferBillOwnerRequest{WorkspaceId: e.ws, BillId: pb.Id, ExpectedVersion: pb.Version, NewOwnerId: e.other.UserID})
	e.wantReason(err, ReasonPersonalNotTransferable, "a personal bill")
}

func TestTabsAreTheSQLTwinOfTheStatusFunction(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	mk := func(due string, amount int64) *billingv1.Bill { return e.bill(e.member, amount, withDue(due)) }
	upcoming := mk("2026-11-20", 1000)
	dueToday := mk(today, 1000)
	overdue := mk("2026-11-01", 1000)
	partial := mk("2026-11-01", 1000)
	e.mustPay(e.member, partial.Id, 400)
	settled := mk("2026-10-01", 1000)
	e.mustPay(e.member, settled.Id, 1000)
	discounted := mk("2026-10-20", 1000)
	e.mustPay(e.member, discounted.Id, 800, discountFixed(200))
	skipped := mk("2026-11-02", 1000)
	_, err := e.st.SkipBill(ctx, e.member, &billingv1.SkipBillRequest{WorkspaceId: e.ws, BillId: skipped.Id, ExpectedVersion: skipped.Version})
	e.ok(err)
	cancelled := mk("2026-11-30", 1000)
	_, err = e.st.CancelBill(ctx, e.member, &billingv1.CancelBillRequest{WorkspaceId: e.ws, BillId: cancelled.Id, ExpectedVersion: cancelled.Version, Reason: "x"})
	e.ok(err)

	all := e.list(e.member, "all")
	if len(all) != 8 {
		t.Fatalf("%d bills, want 8", len(all))
	}
	want := map[string]string{upcoming.Id: status.Upcoming, dueToday.Id: status.DueToday, overdue.Id: status.Overdue, partial.Id: status.PartiallyPaid,
		settled.Id: status.Settled, discounted.Id: status.Settled, skipped.Id: status.Skipped, cancelled.Id: status.Cancelled}
	for _, b := range all {
		if b.Status != want[b.Id] {
			t.Errorf("bill %s due %s: status %s, want %s", b.Id, b.DueOn, b.Status, want[b.Id])
		}
		if got := status.Derive(b.Lifecycle, b.AmountMinor, b.PaidMinor, b.DueOn, today); got != b.Status {
			t.Errorf("the API status %s differs from Derive %s", b.Status, got)
		}
	}
	for _, tab := range status.Tabs {
		got := map[string]bool{}
		for _, b := range e.list(e.member, tab) {
			got[b.Id] = true
		}
		for _, b := range all {
			if in := status.InTab(tab, b.Lifecycle, b.AmountMinor, b.PaidMinor, b.DueOn, today); in != got[b.Id] {
				t.Errorf("tab %s, bill due %s status %s: SQL %v, InTab %v", tab, b.DueOn, b.Status, got[b.Id], in)
			}
		}
	}
	// the discount case: amount 800 = paid 800, settled, in Paid and not in Unpaid
	if !has(e.list(e.member, "paid"), discounted.Id) || has(e.list(e.member, "unpaid"), discounted.Id) {
		t.Error("a bill settled by a payment discount must be in Paid and not in Unpaid")
	}
	if _, err := e.st.ListBills(ctx, e.member, &billingv1.ListBillsRequest{WorkspaceId: e.ws, Tab: "nope"}); reasonOf(err) != ReasonInvalidFilter {
		t.Errorf("an unknown tab: %v", err)
	}
	// search, month, sort and paging
	r, err := e.st.ListBills(ctx, e.member, &billingv1.ListBillsRequest{WorkspaceId: e.ws, Month: "2026-11", Sort: "amount", Descending: 1, PageSize: 3})
	e.ok(err)
	if len(r.Bills) != 3 || r.NextPageToken == "" {
		t.Fatalf("page: %d bills, token %q", len(r.Bills), r.NextPageToken)
	}
	r2, err := e.st.ListBills(ctx, e.member, &billingv1.ListBillsRequest{WorkspaceId: e.ws, Month: "2026-11", Sort: "amount", Descending: 1, PageSize: 3, PageToken: r.NextPageToken})
	e.ok(err)
	if len(r2.Bills) != 3 { // November: upcoming, today, overdue, partial, skipped, cancelled
		t.Errorf("second page: %d", len(r2.Bills))
	}
	found, err := e.st.ListBills(ctx, e.member, &billingv1.ListBillsRequest{WorkspaceId: e.ws, Query: "elec"})
	e.ok(err)
	if len(found.Bills) != 8 {
		t.Errorf("search: %d", len(found.Bills))
	}
}

func TestCountOwnedBills(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.bill(e.member, 1000)         // counts
	paid := e.bill(e.member, 1000) // settled: does not count
	e.mustPay(e.member, paid.Id, 1000)
	e.bill(e.member, 1000, personal()) // personal: does not count
	e.bill(e.other, 1000)              // someone else's
	sk := e.bill(e.member, 1000)       // skipped: does not count
	_, err := e.st.SkipBill(ctx, e.member, &billingv1.SkipBillRequest{WorkspaceId: e.ws, BillId: sk.Id, ExpectedVersion: sk.Version})
	e.ok(err)
	ca := e.bill(e.member, 1000) // cancelled: does not count
	_, err = e.st.CancelBill(ctx, e.member, &billingv1.CancelBillRequest{WorkspaceId: e.ws, BillId: ca.Id, ExpectedVersion: ca.Version, Reason: "x"})
	e.ok(err)
	tpl, err := e.st.CreateTemplate(ctx, e.member, e.templateReq(nil))
	e.ok(err)
	_, err = e.st.CreateTemplate(ctx, e.member, e.templateReq(func(r *billingv1.CreateTemplateRequest) { r.Visibility = VisibilityPersonal }))
	e.ok(err)
	generated := e.count(`SELECT count(*) FROM billing_bills WHERE template_id = $1::uuid AND paid_minor < amount_minor`, tpl.Template.Id)

	n, err := e.st.CountOwnedBills(ctx, e.ws, e.member.UserID)
	e.ok(err)
	if n.SharedBills != int64(1+generated) || n.SharedTemplates != 1 {
		t.Errorf("count: %+v, want %d bills and 1 template", n, 1+generated)
	}
	// an ended template stops counting
	_, err = e.st.EndTemplate(ctx, e.member, &billingv1.EndTemplateRequest{WorkspaceId: e.ws, TemplateId: tpl.Template.Id, ExpectedVersion: tpl.Template.Version})
	e.ok(err)
	n, _ = e.st.CountOwnedBills(ctx, e.ws, e.member.UserID)
	if n.SharedTemplates != 0 {
		t.Errorf("an ended template counts: %+v", n)
	}
	n, _ = e.st.CountOwnedBills(ctx, e.ws, e.owner.UserID)
	if n.SharedBills != 0 || n.SharedTemplates != 0 {
		t.Errorf("the owner owns nothing: %+v", n)
	}
}

func TestSettingsSeedFromFinance(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	got, err := e.st.GetSettings(ctx, e.owner, &billingv1.GetSettingsRequest{WorkspaceId: e.ws})
	e.ok(err)
	if got.Settings.Timezone != DefaultTimezone {
		t.Errorf("default %q", got.Settings.Timezone)
	}
	// a workspace with a Finance time zone starts from it
	ws2 := e.family(e.owner.UserID)
	if _, err := e.pool.Exec(ctx, `INSERT INTO finance_settings (workspace_id, timezone) VALUES ($1, 'Asia/Tokyo')`, ws2); err != nil {
		t.Skipf("finance_settings has no timezone: %v", err)
	}
	a2 := Actor{WorkspaceID: ws2, UserID: e.owner.UserID, Role: "owner", Kind: "family"}
	got, err = e.st.GetSettings(ctx, a2, &billingv1.GetSettingsRequest{WorkspaceId: ws2})
	e.ok(err)
	if got.Settings.Timezone != "Asia/Tokyo" {
		t.Errorf("seeded %q, want Asia/Tokyo", got.Settings.Timezone)
	}
	_, err = e.st.UpdateSettings(ctx, a2, &billingv1.UpdateSettingsRequest{WorkspaceId: ws2, Timezone: "Mars/Olympus"})
	e.wantReason(err, ReasonInvalidTimezone, "unknown zone")
	_, err = e.st.UpdateSettings(ctx, a2, &billingv1.UpdateSettingsRequest{WorkspaceId: ws2, Timezone: "Europe/Paris"})
	e.ok(err)
	got, _ = e.st.GetSettings(ctx, a2, &billingv1.GetSettingsRequest{WorkspaceId: ws2})
	if got.Settings.Timezone != "Europe/Paris" {
		t.Errorf("updated %q", got.Settings.Timezone)
	}
	// "today" follows the zone: 20:00 UTC on 15 November is already 16 November in Tokyo
	e.now = e.now.Add(15 * time.Hour)
	_, err = e.st.UpdateSettings(ctx, a2, &billingv1.UpdateSettingsRequest{WorkspaceId: ws2, Timezone: "Asia/Tokyo"})
	e.ok(err)
	d, err := e.st.TodayOf(ctx, ws2)
	e.ok(err)
	if fmtDate(d) != "2026-11-16" {
		t.Errorf("today in Tokyo at 20:00 UTC: %s", fmtDate(d))
	}
}

func TestNotificationSwitchesDefaultOnAndOnlyAManagerChangesThem(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	get := func(a Actor) *billingv1.Settings {
		r, err := e.st.GetSettings(ctx, a, &billingv1.GetSettingsRequest{WorkspaceId: e.ws})
		e.ok(err)
		return r.Settings
	}
	n := get(e.member).Notifications
	if !n.Due || !n.Assignment || !n.Review {
		t.Errorf("defaults %+v", n)
	}
	off := &billingv1.NotificationSettings{Due: true, Assignment: false, Review: false}
	// a member may not change them; an admin and the owner may
	_, err := e.st.UpdateSettings(ctx, e.member, &billingv1.UpdateSettingsRequest{WorkspaceId: e.ws, Notifications: off})
	e.wantReason(err, ReasonManagerOnly, "a member changes the switches")
	if n := get(e.member).Notifications; !n.Assignment {
		t.Error("a refused change was applied")
	}
	r, err := e.st.UpdateSettings(ctx, e.admin, &billingv1.UpdateSettingsRequest{WorkspaceId: e.ws, Notifications: off})
	e.ok(err)
	if r.Settings.Notifications.Assignment || r.Settings.Notifications.Review || !r.Settings.Notifications.Due {
		t.Errorf("response %+v", r.Settings.Notifications)
	}
	// a request with only switches leaves the time zone alone, one with only a time zone leaves the switches alone
	tz := get(e.owner).Timezone
	if tz == "" {
		t.Fatal("no time zone")
	}
	_, err = e.st.UpdateSettings(ctx, e.member, &billingv1.UpdateSettingsRequest{WorkspaceId: e.ws, Timezone: "Asia/Tokyo"})
	e.ok(err) // the time zone is still for any writer
	got := get(e.owner)
	if got.Timezone != "Asia/Tokyo" || got.Notifications.Assignment || got.Notifications.Review || !got.Notifications.Due {
		t.Errorf("after the time zone: %+v %+v", got, got.Notifications)
	}
	_, err = e.st.UpdateSettings(ctx, e.owner, &billingv1.UpdateSettingsRequest{WorkspaceId: e.ws, Notifications: &billingv1.NotificationSettings{Due: false, Assignment: true, Review: true}})
	e.ok(err)
	got = get(e.owner)
	if got.Timezone != "Asia/Tokyo" || got.Notifications.Due || !got.Notifications.Assignment {
		t.Errorf("after the switches: %+v %+v", got, got.Notifications)
	}
	// neither a time zone nor switches: still the error of the time zone
	_, err = e.st.UpdateSettings(ctx, e.owner, &billingv1.UpdateSettingsRequest{WorkspaceId: e.ws})
	e.wantReason(err, ReasonInvalidTimezone, "an empty update")
	// the notifier reads the same switches
	s, err := e.st.NotifySettings(ctx, e.ws)
	e.ok(err)
	if s.Due || !s.Assignment || !s.Review {
		t.Errorf("NotifySettings %+v", s)
	}
}

// The list puts what is still to be paid first, the oldest due date on top; the settled bills follow by the date they were paid, the latest on top.
func TestListBillsUnpaidFirst(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	old := e.bill(e.owner, 1000, withDue("2026-09-01"))
	paidOld := e.bill(e.owner, 2000, withDue("2026-07-01"))
	paidNew := e.bill(e.owner, 2500, withDue("2026-08-01"))
	newer := e.bill(e.owner, 3000, withDue("2026-12-01"))
	// paid in the opposite order of the due dates: the done bills follow the date of the payment, not the due date
	for b, on := range map[*billingv1.Bill]string{paidOld: "2026-11-12", paidNew: "2026-10-05"} {
		req := e.payReq(e.owner, b.Id, b.AmountMinor)
		req.PaidOn = on
		if _, err := e.st.RecordPayment(ctx, e.owner, req); err != nil {
			t.Fatal(err)
		}
	}
	names := func(desc int32) []string {
		r, err := e.st.ListBills(ctx, e.owner, &billingv1.ListBillsRequest{WorkspaceId: e.ws, Descending: desc})
		e.ok(err)
		var out []string
		for _, b := range r.Bills {
			out = append(out, b.Id)
		}
		return out
	}
	same := func(got []string, want ...string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}
	if got := names(0); !same(got, old.Id, newer.Id, paidOld.Id, paidNew.Id) {
		t.Fatalf("default: %v", got)
	}
	if r, err := e.st.ListBills(ctx, e.owner, &billingv1.ListBillsRequest{WorkspaceId: e.ws}); err != nil || r.Bills[0].LastPaidOn != "" || r.Bills[2].LastPaidOn != "2026-11-12" || r.Bills[3].LastPaidOn != "2026-10-05" {
		t.Fatalf("last_paid_on: %v %v", r, err)
	}
	// the toggle turns both parts around; the unpaid ones stay above the done ones
	if got := names(1); !same(got, newer.Id, old.Id, paidNew.Id, paidOld.Id) {
		t.Fatalf("descending: %v", got)
	}
}
