package worker

import (
	"context"
	"testing"

	"go.uber.org/zap"
)

// The job removes the data of a workspace the workspace service no longer knows, and only that.
func TestSweepOrphansJob(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	e.bill(e.member, 1_000_000, "2026-11-25", nil)
	w, err := New(Deps{Store: e.st, Log: zap.NewNop()}, WithWorkspaces(e.ws))
	if err != nil {
		t.Fatal(err)
	}
	bills := func() int { return e.count(`SELECT count(*) FROM billing_bills WHERE workspace_id = $1::uuid`, e.ws) }
	if err := w.SweepOrphans(ctx); err != nil {
		t.Fatal(err)
	}
	if bills() != 1 {
		t.Fatal("a known workspace lost its bill")
	}
	e.dir.DeleteWorkspace(e.ws)
	if err := w.SweepOrphans(ctx); err != nil {
		t.Fatal(err)
	}
	if bills() != 0 {
		t.Error("the bill of a deleted workspace is still there")
	}
}
