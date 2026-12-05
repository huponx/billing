package store

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/huponx/gocommon/workspaceclient"
)

// The list the sweep walks must cover every table with a workspace_id column: a table added later without being put
// in it would keep the rows of deleted workspaces for ever.
func TestWorkspaceTablesCoverTheSchema(t *testing.T) {
	e := newEnv(t)
	want := e.workspaceTables()
	got := workspaceTablesAll()
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Fatalf("tables with a workspace_id column %v, the store lists %v", want, got)
	}
}

func TestWorkspaceIDsFindsAWorkspaceByAnyTable(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	scope := []string{e.ws}
	ids := func() []string {
		out, err := e.st.WorkspaceIDs(ctx, "", 100, scope)
		e.ok(err)
		return out
	}
	if len(ids()) != 0 {
		t.Fatalf("a workspace without rows is listed: %v", ids())
	}
	// only a settings row
	if _, err := e.st.Timezone(ctx, e.ws); err != nil {
		t.Fatal(err)
	}
	if got := ids(); !slices.Equal(got, scope) {
		t.Fatalf("settings only: %v", got)
	}
	// only bills (and their items, audit, ...): the settings row goes, the rest stays
	e.fill(e.owner)
	if _, err := e.pool.Exec(ctx, `DELETE FROM billing_workspace_settings WHERE workspace_id = $1`, e.ws); err != nil {
		t.Fatal(err)
	}
	if got := ids(); !slices.Equal(got, scope) {
		t.Fatalf("bills only: %v", got)
	}
	e.ok(e.st.DeleteWorkspace(ctx, e.ws))
	if len(ids()) != 0 {
		t.Fatalf("a deleted workspace is listed: %v", ids())
	}
}

func TestWorkspaceIDsPagesByKey(t *testing.T) {
	a, b := newEnv(t), newEnv(t)
	ctx := context.Background()
	for _, en := range []*tenv{a, b} {
		if _, err := en.st.Timezone(ctx, en.ws); err != nil {
			t.Fatal(err)
		}
	}
	scope := []string{a.ws, b.ws}
	first, second := scope[0], scope[1]
	if first > second {
		first, second = second, first
	}
	page1, err := a.st.WorkspaceIDs(ctx, "", 1, scope)
	a.ok(err)
	page2, err := a.st.WorkspaceIDs(ctx, page1[0], 1, scope)
	a.ok(err)
	page3, err := a.st.WorkspaceIDs(ctx, page2[0], 1, scope)
	a.ok(err)
	if !slices.Equal(page1, []string{first}) || !slices.Equal(page2, []string{second}) || len(page3) != 0 {
		t.Fatalf("pages %v %v %v", page1, page2, page3)
	}
}

func TestSweepOrphansRemovesWhatTheWorkspaceServiceDoesNotKnow(t *testing.T) {
	gone, kept := newEnv(t), newEnv(t)
	ctx := context.Background()
	for _, en := range []*tenv{gone, kept} {
		en.fill(en.owner)
		if _, err := en.st.Timezone(ctx, en.ws); err != nil {
			t.Fatal(err)
		}
	}
	// gone's store reads workspaces from gone.dir: it knows its own workspace and the other one; then its workspace
	// is deleted by the workspace service (the row), while billing still holds data for it
	gone.dir.AddWorkspace(kept.ws, workspaceclient.Family, "Kept")
	gone.dir.DeleteWorkspace(gone.ws)
	scope := []string{gone.ws, kept.ws}
	tables := gone.workspaceTables()
	before := map[string]int{}
	for _, tb := range tables {
		before[tb] = kept.count(`SELECT count(*) FROM `+tb+` WHERE workspace_id = $1`, kept.ws)
	}

	res, err := gone.st.SweepOrphans(ctx, scope)
	gone.ok(err)
	if !slices.Equal(res.Removed, []string{gone.ws}) {
		t.Fatalf("removed %v, want only %s", res.Removed, gone.ws)
	}
	for _, tb := range tables {
		if n := gone.count(`SELECT count(*) FROM `+tb+` WHERE workspace_id = $1`, gone.ws); n != 0 {
			t.Errorf("%s: %d rows of the deleted workspace left", tb, n)
		}
		if n := kept.count(`SELECT count(*) FROM `+tb+` WHERE workspace_id = $1`, kept.ws); n != before[tb] {
			t.Errorf("%s of the known workspace: %d rows, want %d", tb, n, before[tb])
		}
	}
	// nothing more to do
	if res, err = gone.st.SweepOrphans(ctx, scope); err != nil || len(res.Removed) != 0 {
		t.Fatalf("second run: %+v %v", res, err)
	}
}

func TestSweepOrphansRemovesNothingWhenTheDirectoryFails(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.fill(e.owner)
	e.dir.DeleteWorkspace(e.ws)
	boom := errors.New("workspace service down")
	e.dir.Err = boom
	before := e.count(`SELECT count(*) FROM billing_bills WHERE workspace_id = $1`, e.ws)
	if before == 0 {
		t.Fatal("no bills to protect")
	}
	if _, err := e.st.SweepOrphans(ctx, []string{e.ws}); !errors.Is(err, boom) {
		t.Fatalf("err %v", err)
	}
	if n := e.count(`SELECT count(*) FROM billing_bills WHERE workspace_id = $1`, e.ws); n != before {
		t.Fatalf("%d bills, want %d", n, before)
	}
	// the service is back: now it is swept
	e.dir.Err = nil
	res, err := e.st.SweepOrphans(ctx, []string{e.ws})
	e.ok(err)
	if len(res.Removed) != 1 {
		t.Fatalf("removed %v", res.Removed)
	}
}
