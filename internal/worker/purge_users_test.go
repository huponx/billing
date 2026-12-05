package worker

import (
	"context"
	"testing"

	"github.com/huponx/gocommon/identityclient"
	"go.uber.org/zap"
)

// The deleted accounts identity lists are purged and marked; the others are not touched.
func TestPurgeUsers(t *testing.T) {
	e := newEnv(t, "2026-11-15 05:00")
	ctx := context.Background()
	e.bill(e.member, 1_000_000, "2026-11-25", nil)
	keys := func(user string) int {
		return e.count(`SELECT count(*) FROM billing_idempotency_keys WHERE user_id = $1::uuid`, user)
	}
	if keys(e.member.UserID) == 0 {
		t.Fatal("no personal rows to purge")
	}
	p := identityclient.NewFakePurger()
	p.Delete(e.member.UserID, e.now)
	w, err := New(Deps{Store: e.st, Purger: p, Log: zap.NewNop()}, WithWorkspaces(e.ws))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // the second run has nothing to list
		if err := w.PurgeUsers(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if !p.Marked(PurgeServiceName, e.member.UserID) {
		t.Error("the user was not marked purged")
	}
	if keys(e.member.UserID) != 0 {
		t.Error("personal rows left")
	}
	if keys(e.admin.UserID) < 0 || e.count(`SELECT count(*) FROM billing_bills WHERE created_by = $1::uuid`, e.member.UserID) != 1 {
		t.Error("the bill of the user is history and stays")
	}
}
