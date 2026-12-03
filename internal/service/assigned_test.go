package service

import (
	"testing"

	"github.com/google/uuid"
	"github.com/huponx/billing/internal/notify"
	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/workspaceclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
)

// A bill or recurring bill given to a member tells that member (not the one who did it), unless the switch is off.
func TestAssignmentNotifications(t *testing.T) {
	e := newEnv(t)
	fs := &fakeSender{got: make(chan notifyclient.Request, 16)}
	n, err := notify.New(e.st, fs, nil, notify.WithOrigin("https://bill.example.test"))
	e.ok(err)
	e.svc = New(e.st, e.fake, WithNotifier(n))
	owner, octx := e.user("owner")
	ws := e.family(owner)
	member, mctx := e.user("member")
	e.join(ws, member, workspaceclient.Member)

	r, err := e.svc.CreateBill(octx, createBill(ws, 1_000_000))
	e.ok(err)
	bill := r.Bill
	fs.none(t) // creating notifies no one

	// the owner hands the bill over: the member hears, the owner does not
	tr, err := e.svc.TransferBillOwner(octx, &billingv1.TransferBillOwnerRequest{WorkspaceId: ws, BillId: bill.Id, ExpectedVersion: bill.Version, NewOwnerId: member})
	e.ok(err)
	got := fs.expect(t)
	if got.EventType != notify.TypeAssigned || len(got.UserIDs) != 1 || got.UserIDs[0] != member {
		t.Fatalf("transfer: %+v", got)
	}
	if got.Data["bill"] != "Water" || got.Data["amount"] != "1,000,000 VND" || got.Data["direction"] != "payable" || got.Data["actor"] != "owner" ||
		got.Data["link"] != "https://bill.example.test/w/"+ws+"/bills/"+bill.Id || got.Data["workspace"] != "Home" {
		t.Errorf("data %v", got.Data)
	}
	bill = tr.Bill

	// the transfer changed the owner only (the assignee is still the old owner): the old owner now gives the assignment to
	// the member, then the member gives it back; saving the same assignee again says nothing
	ur, err := e.svc.UpdateBill(octx, &billingv1.UpdateBillRequest{WorkspaceId: ws, BillId: bill.Id, ExpectedVersion: bill.Version, IdempotencyKey: uuid.NewString(), AssigneeId: member})
	e.ok(err)
	if got := fs.expect(t); got.EventType != notify.TypeAssigned || got.UserIDs[0] != member || got.Data["actor"] != "owner" {
		t.Fatalf("assignee to the member: %+v", got)
	}
	bill = ur.Bill
	ur, err = e.svc.UpdateBill(mctx, &billingv1.UpdateBillRequest{WorkspaceId: ws, BillId: bill.Id, ExpectedVersion: bill.Version, IdempotencyKey: uuid.NewString(), AssigneeId: owner})
	e.ok(err)
	if got := fs.expect(t); got.EventType != notify.TypeAssigned || got.UserIDs[0] != owner {
		t.Fatalf("assignee: %+v", got)
	}
	bill = ur.Bill
	ur, err = e.svc.UpdateBill(mctx, &billingv1.UpdateBillRequest{WorkspaceId: ws, BillId: bill.Id, ExpectedVersion: bill.Version, IdempotencyKey: uuid.NewString(), AssigneeId: owner, Name: "Water 2"})
	e.ok(err)
	fs.none(t)
	bill = ur.Bill

	// a bill given to oneself tells no one
	ur, err = e.svc.UpdateBill(mctx, &billingv1.UpdateBillRequest{WorkspaceId: ws, BillId: bill.Id, ExpectedVersion: bill.Version, IdempotencyKey: uuid.NewString(), AssigneeId: member})
	e.ok(err)
	fs.none(t)

	// a recurring bill: handing it over and changing its assignee tell the new holder the same way
	cr, err := e.svc.CreateTemplate(octx, &billingv1.CreateTemplateRequest{WorkspaceId: ws, IdempotencyKey: uuid.NewString(), Direction: "payable", Name: "Rent", Currency: "VND",
		AmountMinor: 5_000_000, StartOn: "2030-01-01", Recurrence: &billingv1.Recurrence{Unit: "month", Every: 1, DayOfMonth: 1}})
	e.ok(err)
	fs.none(t)
	tpl := cr.Template
	tt, err := e.svc.TransferTemplateOwner(octx, &billingv1.TransferTemplateOwnerRequest{WorkspaceId: ws, TemplateId: tpl.Id, ExpectedVersion: tpl.Version, NewOwnerId: member})
	e.ok(err)
	if got := fs.expect(t); got.EventType != notify.TypeAssigned || got.UserIDs[0] != member || got.Data["bill"] != "Rent" || got.Data["link"] != "https://bill.example.test/w/"+ws+"/recurring" {
		t.Fatalf("template transfer: %+v", got)
	}
	ut, err := e.svc.UpdateTemplate(octx, &billingv1.UpdateTemplateRequest{WorkspaceId: ws, TemplateId: tpl.Id, ExpectedVersion: tt.Template.Version, IdempotencyKey: uuid.NewString(), AssigneeId: member})
	e.ok(err)
	if got := fs.expect(t); got.UserIDs[0] != member {
		t.Fatalf("template assignee: %+v", got)
	}
	_, err = e.svc.UpdateTemplate(mctx, &billingv1.UpdateTemplateRequest{WorkspaceId: ws, TemplateId: tpl.Id, ExpectedVersion: ut.Template.Version, IdempotencyKey: uuid.NewString(), AssigneeId: owner})
	e.ok(err)
	if got := fs.expect(t); got.UserIDs[0] != owner {
		t.Fatalf("template assignee back: %+v", got)
	}

	// switch off: nothing is sent
	_, err = e.svc.UpdateSettings(octx, &billingv1.UpdateSettingsRequest{WorkspaceId: ws, Notifications: &billingv1.NotificationSettings{Due: true, Assignment: false, Review: true}})
	e.ok(err)
	b2, err := e.svc.CreateBill(octx, createBill(ws, 1000))
	e.ok(err)
	_, err = e.svc.TransferBillOwner(octx, &billingv1.TransferBillOwnerRequest{WorkspaceId: ws, BillId: b2.Bill.Id, ExpectedVersion: b2.Bill.Version, NewOwnerId: member})
	e.ok(err)
	fs.none(t)
}
