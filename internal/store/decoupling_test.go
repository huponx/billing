package store

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/huponx/gocommon/workspaceclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
)

// Billing reads no table of another service: members and names come from the workspace service (the FakeDirectory here).

func (e *tenv) workspaceTables() []string {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT table_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name LIKE 'billing\_%' AND column_name = 'workspace_id' ORDER BY 1`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func TestDeleteWorkspaceLeavesNoRowAndSparesOthers(t *testing.T) {
	e := newEnv(t)
	e2 := newEnv(t)
	ctx := context.Background()
	e.fill(e.owner)
	e2.fill(e2.owner)
	for _, en := range []*tenv{e, e2} { // the settings row is made on first use
		if _, err := en.st.Timezone(ctx, en.ws); err != nil {
			t.Fatal(err)
		}
	}
	tables := e.workspaceTables()
	for _, want := range []string{"billing_bills", "billing_templates", "billing_workspace_settings", "billing_audit", "billing_notification_log"} {
		if !slices.Contains(tables, want) {
			t.Fatalf("information_schema does not list %s: %v", want, tables)
		}
	}
	kept := map[string]int{}
	for _, tb := range tables {
		kept[tb] = e2.count(`SELECT count(*) FROM `+tb+` WHERE workspace_id = $1`, e2.ws)
	}
	if kept["billing_workspace_settings"] != 1 {
		t.Fatalf("no settings row to spare: %v", kept)
	}
	for i := 0; i < 2; i++ { // idempotent
		e.ok(e.st.DeleteWorkspace(ctx, e.ws))
	}
	for _, tb := range tables {
		if n := e.count(`SELECT count(*) FROM `+tb+` WHERE workspace_id = $1`, e.ws); n != 0 {
			t.Errorf("%s: %d rows left", tb, n)
		}
		if n := e2.count(`SELECT count(*) FROM `+tb+` WHERE workspace_id = $1`, e2.ws); n != kept[tb] {
			t.Errorf("%s of the other workspace: %d rows, want %d", tb, n, kept[tb])
		}
	}
	if n := e.count(`SELECT count(*) FROM billing_bill_items i JOIN billing_bills b ON b.id = i.bill_id WHERE b.workspace_id = $1`, e.ws); n != 0 {
		t.Errorf("items left: %d", n)
	}
}

func TestDueBillsRecipientsComeFromTheDirectory(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.dir.AddWorkspace(e.ws, workspaceclient.Family, "Casa")
	shared := e.bill(e.member, 100_000, withDue("2026-11-16"), assignedTo(e.admin.UserID))
	mine := e.bill(e.member, 100_000, withDue("2026-11-17"), personal())
	today, _ := time.Parse("2006-01-02", "2026-11-15")

	got, err := e.st.DueBills(ctx, e.ws, today)
	e.ok(err)
	by := map[string]DueBill{}
	for _, d := range got {
		by[d.ID] = d
	}
	want := []string{e.admin.UserID, e.member.UserID}
	slices.Sort(want)
	if d := by[shared.Id]; d.WorkspaceName != "Casa" || !slices.Equal(d.Recipients, want) {
		t.Errorf("shared bill: %+v, want name Casa and recipients %v", d, want)
	}
	if d := by[mine.Id]; !slices.Equal(d.Recipients, []string{e.member.UserID}) {
		t.Errorf("personal bill: %+v", d)
	}
	// a member who left is not told; a workspace without a name is called "Bill"
	e.dir.RemoveMember(e.ws, e.admin.UserID)
	e.dir.AddWorkspace(e.ws, workspaceclient.Family, "")
	got, err = e.st.DueBills(ctx, e.ws, today)
	e.ok(err)
	for _, d := range got {
		if d.ID == shared.Id && (d.WorkspaceName != "Bill" || !slices.Equal(d.Recipients, []string{e.member.UserID})) {
			t.Errorf("after the admin left: %+v", d)
		}
	}
	// a workspace the directory does not know has nothing to say
	e.dir.DeleteWorkspace(e.ws)
	got, err = e.st.DueBills(ctx, e.ws, today)
	e.ok(err)
	if len(got) != 0 {
		t.Errorf("unknown workspace: %d bills", len(got))
	}
}

func TestTransferDepartedOwnersUsesTheDirectory(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	scope := []string{e.ws}
	b := e.bill(e.member, 100_000, assignedTo(e.admin.UserID))
	stays := e.bill(e.admin, 100_000, assignedTo(e.admin.UserID))
	e.createTemplate(e.member, nil)
	e.createTemplate(e.member, func(r *billingv1.CreateTemplateRequest) { r.Visibility = VisibilityPersonal })
	owners := func(table, id string) string {
		var o, a string
		if err := e.pool.QueryRow(ctx, `SELECT owner_id::text, assignee_id::text FROM `+table+` WHERE id = $1::uuid`, id).Scan(&o, &a); err != nil {
			t.Fatal(err)
		}
		return o + " " + a
	}

	// nobody left: nothing moves
	r, err := e.st.TransferDepartedOwners(ctx, scope)
	e.ok(err)
	if r.Bills+r.Templates+r.PausedTemplates != 0 {
		t.Fatalf("nothing to do: %+v", r)
	}

	// the directory does not know the workspace: its bills are left alone even though nobody is a member
	e.dir.RemoveMember(e.ws, e.member.UserID)
	e.dir.DeleteWorkspace(e.ws)
	r, err = e.st.TransferDepartedOwners(ctx, scope)
	e.ok(err)
	if r.Bills+r.Templates+r.PausedTemplates != 0 {
		t.Fatalf("an unknown workspace changed: %+v", r)
	}

	// the workspace is back without the member: the bill and the templates go to the owner
	e.dir.AddWorkspace(e.ws, workspaceclient.Family, "Home")
	e.dir.SetMember(e.ws, e.owner.UserID, workspaceclient.Owner)
	e.dir.SetMember(e.ws, e.admin.UserID, workspaceclient.Admin)
	r, err = e.st.TransferDepartedOwners(ctx, scope)
	e.ok(err)
	if r.Bills < 1 || r.Templates != 1 || r.PausedTemplates != 1 {
		t.Fatalf("hand-over: %+v", r)
	}
	if got := owners("billing_bills", b.Id); got != e.owner.UserID+" "+e.admin.UserID {
		t.Errorf("bill owner/assignee %s", got)
	}
	if got := owners("billing_bills", stays.Id); got != e.admin.UserID+" "+e.admin.UserID {
		t.Errorf("a bill of a member who stayed moved: %s", got)
	}
	// idempotent
	r, err = e.st.TransferDepartedOwners(ctx, scope)
	e.ok(err)
	if r.Bills+r.Templates+r.PausedTemplates != 0 {
		t.Errorf("second run: %+v", r)
	}
	if !slices.Contains(r.Workspaces, e.ws) && len(r.Workspaces) != 0 {
		t.Errorf("workspaces %v", r.Workspaces)
	}
}

func TestPurgeUserData(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.bill(e.member, 100_000)
	e.mustPay(e.member, b.Id, 1_000)
	byUser := func(table, col string) int {
		return e.count(`SELECT count(*) FROM `+table+` WHERE `+col+` = $1::uuid AND workspace_id = $2`, e.member.UserID, e.ws)
	}
	if byUser("billing_idempotency_keys", "user_id") == 0 || byUser("billing_audit", "actor_id") == 0 {
		t.Fatal("no personal rows to purge")
	}
	for i := 0; i < 5; i++ {
		done, err := e.st.PurgeUserData(ctx, e.member.UserID, 1)
		e.ok(err)
		if done {
			break
		}
	}
	if done, err := e.st.PurgeUserData(ctx, e.member.UserID, 100); err != nil || !done {
		t.Fatalf("done=%v err=%v", done, err)
	}
	if n := byUser("billing_idempotency_keys", "user_id") + byUser("billing_audit", "actor_id"); n != 0 {
		t.Errorf("%d personal rows left", n)
	}
	// the money history stays
	if n := byUser("billing_bills", "created_by") + byUser("billing_payments", "created_by"); n != 2 {
		t.Errorf("history rows: %d, want 2", n)
	}
}
