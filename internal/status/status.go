// Package status derives what a bill shows (upcoming, overdue, settled...) from what is stored, and the filters of the
// list tabs. It is the only place that knows the rule: the API calls Derive, and the tabs are the SQL twins of InTab
// (a test of the store compares them on a matrix of bills).
//
// Dates are civil dates, "YYYY-MM-DD" strings, which compare in the same order as the dates they stand for. "today" is
// the date in the time zone of the workspace.
package status

import "fmt"

// The lifecycle of a bill is a stored decision of a user; everything else is derived.
const (
	LifecycleActive    = "active"
	LifecycleSkipped   = "skipped"
	LifecycleCancelled = "cancelled"
)

// The derived statuses.
const (
	Upcoming      = "upcoming"
	DueToday      = "due_today"
	Overdue       = "overdue"
	PartiallyPaid = "partially_paid"
	Settled       = "settled"
	Skipped       = "skipped"
	Cancelled     = "cancelled"
)

// The tabs of the bill list.
const (
	TabAll      = "all"
	TabUpcoming = "upcoming"
	TabDueToday = "due_today"
	TabOverdue  = "overdue"
	TabPaid     = "paid"
	TabUnpaid   = "unpaid"
)

// Tabs lists the tabs.
var Tabs = []string{TabAll, TabUpcoming, TabDueToday, TabOverdue, TabPaid, TabUnpaid}

// Derive is the status of a bill. amount is the obligation after every adjustment (the net amount) and paid the sum of
// the valid payments: a bill is settled when paid >= amount (a waiver that took the amount to zero is settled too), a
// bill that is not settled but has some payment is partially paid whatever its due date, and the other bills are
// overdue, due today or upcoming by their due date.
func Derive(lifecycle string, amount, paid int64, dueOn, today string) string {
	switch lifecycle {
	case LifecycleSkipped:
		return Skipped
	case LifecycleCancelled:
		return Cancelled
	}
	switch {
	case paid >= amount:
		return Settled
	case paid > 0:
		return PartiallyPaid
	case dueOn < today:
		return Overdue
	case dueOn == today:
		return DueToday
	}
	return Upcoming
}

// InTab reports whether a bill belongs to a tab. The tabs look at the money, not at the label: a partially paid bill
// that is past due is in Overdue (and in Unpaid), because what is left of it is late.
func InTab(tab, lifecycle string, amount, paid int64, dueOn, today string) bool {
	active := lifecycle == LifecycleActive
	open := active && paid < amount
	switch tab {
	case "", TabAll:
		return true
	case TabUpcoming:
		return open && dueOn > today
	case TabDueToday:
		return open && dueOn == today
	case TabOverdue:
		return open && dueOn < today
	case TabPaid:
		return active && paid >= amount
	case TabUnpaid:
		return open
	}
	return false
}

// Condition is the SQL twin of InTab for the table alias b (columns lifecycle, amount_minor, paid_minor, due_on);
// today is the placeholder of the date of today ("$3"), which the caller binds. An empty condition means no filter.
func Condition(tab, b, today string) (string, error) {
	open := b + ".lifecycle = 'active' AND " + b + ".paid_minor < " + b + ".amount_minor"
	switch tab {
	case "", TabAll:
		return "", nil
	case TabUpcoming:
		return open + " AND " + b + ".due_on > " + today + "::date", nil
	case TabDueToday:
		return open + " AND " + b + ".due_on = " + today + "::date", nil
	case TabOverdue:
		return open + " AND " + b + ".due_on < " + today + "::date", nil
	case TabPaid:
		return b + ".lifecycle = 'active' AND " + b + ".paid_minor >= " + b + ".amount_minor", nil
	case TabUnpaid:
		return open, nil
	}
	return "", fmt.Errorf("unknown tab %q", tab)
}
