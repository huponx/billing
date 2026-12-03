package status

import "testing"

func TestDerive(t *testing.T) {
	const today = "2026-11-15"
	tests := []struct {
		name      string
		lifecycle string
		amount    int64
		paid      int64
		due       string
		want      string
	}{
		{"upcoming", "active", 1000, 0, "2026-11-20", Upcoming},
		{"due today", "active", 1000, 0, today, DueToday},
		{"overdue the day after", "active", 1000, 0, "2026-11-14", Overdue},
		{"partially paid before the due date", "active", 1000, 600, "2026-11-20", PartiallyPaid},
		{"partially paid past the due date", "active", 1000, 600, "2026-10-01", PartiallyPaid},
		{"settled exactly", "active", 1000, 1000, "2026-10-01", Settled},
		{"settled by a discount that lowered the amount", "active", 800, 800, "2026-10-01", Settled},
		{"waived to zero", "active", 0, 0, "2026-10-01", Settled},
		{"skipped wins", "skipped", 1000, 0, "2026-10-01", Skipped},
		{"cancelled wins", "cancelled", 1000, 1000, "2026-10-01", Cancelled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Derive(tt.lifecycle, tt.amount, tt.paid, tt.due, today); got != tt.want {
				t.Errorf("Derive = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestInTab(t *testing.T) {
	const today = "2026-11-15"
	type bill struct {
		lifecycle string
		amount    int64
		paid      int64
		due       string
	}
	bills := map[string]bill{
		"upcoming":  {"active", 1000, 0, "2026-11-20"},
		"today":     {"active", 1000, 0, today},
		"overdue":   {"active", 1000, 0, "2026-11-01"},
		"partial":   {"active", 1000, 400, "2026-11-01"},
		"settled":   {"active", 800, 800, "2026-11-01"},
		"skipped":   {"skipped", 1000, 0, "2026-11-01"},
		"cancelled": {"cancelled", 1000, 0, "2026-11-20"},
	}
	want := map[string][]string{
		TabAll:      {"upcoming", "today", "overdue", "partial", "settled", "skipped", "cancelled"},
		TabUpcoming: {"upcoming"},
		TabDueToday: {"today"},
		TabOverdue:  {"overdue", "partial"},
		TabPaid:     {"settled"},
		TabUnpaid:   {"upcoming", "today", "overdue", "partial"},
	}
	for tab, names := range want {
		in := map[string]bool{}
		for _, n := range names {
			in[n] = true
		}
		for name, b := range bills {
			if got := InTab(tab, b.lifecycle, b.amount, b.paid, b.due, today); got != in[name] {
				t.Errorf("tab %s, bill %s: %v, want %v", tab, name, got, in[name])
			}
		}
	}
	if InTab("nope", "active", 1, 0, today, today) {
		t.Error("an unknown tab matches nothing")
	}
}

func TestCondition(t *testing.T) {
	for _, tab := range Tabs {
		if _, err := Condition(tab, "b", "$1"); err != nil {
			t.Errorf("%s: %v", tab, err)
		}
	}
	if _, err := Condition("nope", "b", "$1"); err == nil {
		t.Error("an unknown tab is an error")
	}
}
