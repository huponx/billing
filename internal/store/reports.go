package store

import (
	"context"
	"fmt"
	"sort"
	"time"

	billingv1 "github.com/huponx/protogen/go/billing/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// visible is the SQL condition (alias b, $1 the workspace, $2 the caller) of the bills the caller may see.
const visible = `b.workspace_id = $1 AND (b.visibility = 'shared' OR b.owner_id = $2::uuid)`

// sideTotals reads the totals of the active bills due in [from, to) of the caller, payable and receivable apart and each
// per currency. The amounts are the net obligation (after every adjustment); skipped and cancelled bills are left out.
func (s *Store) sideTotals(ctx context.Context, a Actor, from, to, today string) (payable, receivable []*billingv1.SideTotals, err error) {
	rows, err := s.pool.Query(ctx, `SELECT b.direction, b.currency, COALESCE(SUM(b.amount_minor), 0), COALESCE(SUM(LEAST(b.paid_minor, b.amount_minor)), 0),
			COALESCE(SUM(GREATEST(b.amount_minor - b.paid_minor, 0)), 0),
			COALESCE(SUM(CASE WHEN b.due_on < $5::date THEN GREATEST(b.amount_minor - b.paid_minor, 0) ELSE 0 END), 0), count(*)
		FROM billing_bills b WHERE `+visible+` AND b.lifecycle = 'active' AND b.due_on >= $3::date AND b.due_on < $4::date
		GROUP BY b.direction, b.currency ORDER BY b.direction, b.currency`, a.WorkspaceID, a.UserID, from, to, today)
	if err != nil {
		return nil, nil, wrapDB(err)
	}
	defer rows.Close()
	for rows.Next() {
		var dir string
		t := &billingv1.SideTotals{}
		if err := rows.Scan(&dir, &t.Currency, &t.TotalMinor, &t.PaidMinor, &t.RemainingMinor, &t.OverdueMinor, &t.BillCount); err != nil {
			return nil, nil, wrapDB(err)
		}
		if dir == DirectionReceivable {
			receivable = append(receivable, t)
		} else {
			payable = append(payable, t)
		}
	}
	return payable, receivable, wrapDB(rows.Err())
}

func (s *Store) monthOrToday(ctx context.Context, a Actor, month string) (string, time.Time, time.Time, string, error) {
	today, err := s.todayOf(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return "", time.Time{}, time.Time{}, "", err
	}
	if month == "" {
		month = today.Format("2006-01")
	}
	from, to, err := monthBounds(month)
	return month, from, to, fmtDate(today), err
}

// GetOverview is the totals of a month (payable and receivable apart, per currency, on the net amounts, of the bills the
// caller may see), the bills that ask for action next and what needs attention.
func (s *Store) GetOverview(ctx context.Context, a Actor, req *billingv1.GetOverviewRequest) (*billingv1.GetOverviewResponse, error) {
	month, from, to, today, err := s.monthOrToday(ctx, a, req.GetMonth())
	if err != nil {
		return nil, err
	}
	out := &billingv1.GetOverviewResponse{Month: month, Today: today}
	if out.Payable, out.Receivable, err = s.sideTotals(ctx, a, fmtDate(from), fmtDate(to), today); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+billCols+` FROM billing_bills b WHERE `+visible+` AND b.lifecycle = 'active' AND b.paid_minor < b.amount_minor
		ORDER BY b.due_on, b.id LIMIT 10`, a.WorkspaceID, a.UserID)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	for rows.Next() {
		b, err := scanBill(rows)
		if err != nil {
			return nil, wrapDB(err)
		}
		out.Upcoming = append(out.Upcoming, b.proto(a, today))
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	rows.Close()
	if err := fillItemCounts(ctx, s.pool, out.Upcoming); err != nil {
		return nil, err
	}
	err = s.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM billing_payments p JOIN billing_bills b ON b.id = p.bill_id WHERE `+visible+` AND p.review_reason IS NOT NULL)
		+ (SELECT count(*) FROM billing_payment_operations o JOIN billing_bills b ON b.id = o.bill_id WHERE `+visible+` AND o.status = 'RECONCILIATION_REQUIRED')`,
		a.WorkspaceID, a.UserID).Scan(&out.NeedsAttentionCount)
	return out, wrapDB(err)
}

// ListActivity lists the latest audit rows of the bills (and templates) the caller may see.
func (s *Store) ListActivity(ctx context.Context, a Actor, req *billingv1.ListActivityRequest) (*billingv1.ListActivityResponse, error) {
	limit := int(req.GetLimit())
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	rows, err := s.pool.Query(ctx, `SELECT a.id, COALESCE(a.bill_id::text, ''), COALESCE(b.name, t.name, ''), COALESCE(a.actor_id::text, ''), a.action, a.created_at, a.detail::text
		FROM billing_audit a
		LEFT JOIN billing_bills b ON b.id = a.bill_id
		LEFT JOIN billing_templates t ON t.id = a.template_id AND a.bill_id IS NULL
		WHERE a.workspace_id = $1 AND (
			(b.id IS NOT NULL AND (b.visibility = 'shared' OR b.owner_id = $2::uuid))
			OR (t.id IS NOT NULL AND (t.visibility = 'shared' OR t.owner_id = $2::uuid)))
		ORDER BY a.id DESC LIMIT $3`, a.WorkspaceID, a.UserID, limit)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	out := &billingv1.ListActivityResponse{}
	for rows.Next() {
		var id int64
		var at time.Time
		it := &billingv1.ActivityItem{}
		if err := rows.Scan(&id, &it.BillId, &it.BillName, &it.ActorId, &it.Action, &at, &it.DetailJson); err != nil {
			return nil, wrapDB(err)
		}
		it.Id, it.At = fmt.Sprint(id), timestamppb.New(at)
		out.Items = append(out.Items, it)
	}
	return out, wrapDB(rows.Err())
}

// GetReport is the report of a month: paid against unpaid, by category, recurring against one-time, the trend of the
// last months, by member, and the discounts, each per direction and currency (nothing adds across currencies).
func (s *Store) GetReport(ctx context.Context, a Actor, req *billingv1.GetReportRequest) (*billingv1.GetReportResponse, error) {
	month, from, to, today, err := s.monthOrToday(ctx, a, req.GetMonth())
	if err != nil {
		return nil, err
	}
	trend := int(req.GetTrendMonths())
	if trend <= 0 {
		trend = 6
	}
	if trend > 24 {
		trend = 24
	}
	out := &billingv1.GetReportResponse{Month: month}
	f, t := fmtDate(from), fmtDate(to)
	if out.Payable, out.Receivable, err = s.sideTotals(ctx, a, f, t, today); err != nil {
		return nil, err
	}
	// by category: a bill with items is split by its items (the amount and what is paid spread by their weights, so the
	// adjustments are spread too and the total stays that of sideTotals); one without keeps its own category
	if out.ByCategory, err = s.categoryTotals(ctx, a, f, t); err != nil {
		return nil, err
	}
	// recurring against one-time
	rows, err := s.pool.Query(ctx, `SELECT CASE WHEN b.period_on IS NOT NULL THEN 'recurring' ELSE 'one_time' END, b.direction, b.currency, SUM(b.amount_minor)
		FROM billing_bills b WHERE `+visible+` AND b.lifecycle = 'active' AND b.due_on >= $3::date AND b.due_on < $4::date
		GROUP BY 1, 2, 3 ORDER BY 2, 3, 1`, a.WorkspaceID, a.UserID, f, t)
	if err != nil {
		return nil, wrapDB(err)
	}
	for rows.Next() {
		k := &billingv1.KindTotal{}
		if err := rows.Scan(&k.Kind, &k.Direction, &k.Currency, &k.TotalMinor); err != nil {
			rows.Close()
			return nil, wrapDB(err)
		}
		out.ByKind = append(out.ByKind, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	// trend: the months up to and including this one
	start := from.AddDate(0, -(trend - 1), 0)
	rows, err = s.pool.Query(ctx, `SELECT to_char(b.due_on, 'YYYY-MM'), b.direction, b.currency, SUM(b.amount_minor), SUM(LEAST(b.paid_minor, b.amount_minor))
		FROM billing_bills b WHERE `+visible+` AND b.lifecycle = 'active' AND b.due_on >= $3::date AND b.due_on < $4::date
		GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`, a.WorkspaceID, a.UserID, fmtDate(start), t)
	if err != nil {
		return nil, wrapDB(err)
	}
	for rows.Next() {
		p := &billingv1.TrendPoint{}
		if err := rows.Scan(&p.Month, &p.Direction, &p.Currency, &p.TotalMinor, &p.PaidMinor); err != nil {
			rows.Close()
			return nil, wrapDB(err)
		}
		out.Trend = append(out.Trend, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	// by member: who the bill is assigned to
	rows, err = s.pool.Query(ctx, `SELECT b.assignee_id::text, b.direction, b.currency, SUM(b.amount_minor), SUM(LEAST(b.paid_minor, b.amount_minor))
		FROM billing_bills b WHERE `+visible+` AND b.lifecycle = 'active' AND b.due_on >= $3::date AND b.due_on < $4::date
		GROUP BY 1, 2, 3 ORDER BY 2, 3, 4 DESC, 1`, a.WorkspaceID, a.UserID, f, t)
	if err != nil {
		return nil, wrapDB(err)
	}
	for rows.Next() {
		m := &billingv1.MemberTotal{}
		if err := rows.Scan(&m.UserId, &m.Direction, &m.Currency, &m.TotalMinor, &m.PaidMinor); err != nil {
			rows.Close()
			return nil, wrapDB(err)
		}
		out.ByMember = append(out.ByMember, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	// the discounts in force, from the adjustments (never mixed into what was spent)
	rows, err = s.pool.Query(ctx, `SELECT b.direction, b.currency, SUM(-x.delta_minor) FROM billing_adjustments x JOIN billing_bills b ON b.id = x.bill_id
		WHERE `+visible+` AND b.lifecycle = 'active' AND b.due_on >= $3::date AND b.due_on < $4::date
		AND x.adjustment_type IN ('discount_fixed', 'discount_percent') AND x.superseded_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM billing_adjustments r WHERE r.reverses_adjustment_id = x.id)
		GROUP BY 1, 2 ORDER BY 1, 2`, a.WorkspaceID, a.UserID, f, t)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	for rows.Next() {
		d := &billingv1.DiscountTotal{}
		if err := rows.Scan(&d.Direction, &d.Currency, &d.DiscountMinor); err != nil {
			return nil, wrapDB(err)
		}
		out.Discounts = append(out.Discounts, d)
	}
	return out, wrapDB(rows.Err())
}

// GetSettings returns the settings of the workspace (the time zone and the notification switches), seeding them on the
// first read.
func (s *Store) GetSettings(ctx context.Context, a Actor, _ *billingv1.GetSettingsRequest) (*billingv1.GetSettingsResponse, error) {
	tz, err := s.timezone(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	n, err := notifySettings(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	return &billingv1.GetSettingsResponse{Settings: &billingv1.Settings{Timezone: tz, Notifications: n}}, nil
}

// UpdateSettings changes the time zone of the workspace and, when the request has them, the notification switches (an
// owner or an admin only). The time zone is left as it is when the request has none but switches.
func (s *Store) UpdateSettings(ctx context.Context, a Actor, req *billingv1.UpdateSettingsRequest) (*billingv1.UpdateSettingsResponse, error) {
	sw := req.GetNotifications()
	tz := trim(req.GetTimezone())
	if sw != nil && !a.Manager() {
		return nil, denied(ReasonManagerOnly, "only an owner or an admin of the workspace changes the notifications")
	}
	if tz != "" || sw == nil {
		if tz == "" || tz == "Local" || len(tz) > 64 {
			return nil, invalidR(ReasonInvalidTimezone, "unknown time zone", "timezone", tz)
		}
		if _, err := time.LoadLocation(tz); err != nil {
			return nil, invalidR(ReasonInvalidTimezone, "unknown time zone", "timezone", tz)
		}
	}
	var out *billingv1.Settings
	err := s.tx(ctx, func(tx pgx.Tx) error {
		// the row exists before the update (the first read seeds the time zone from Finance)
		cur, err := s.timezone(ctx, tx, a.WorkspaceID)
		if err != nil {
			return err
		}
		zone := tz
		if zone == "" {
			zone = cur
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_workspace_settings SET timezone = $2, updated_at = now() WHERE workspace_id = $1::uuid`, a.WorkspaceID, zone); err != nil {
			return err
		}
		if sw != nil {
			if _, err := tx.Exec(ctx, `UPDATE billing_workspace_settings SET notify_due = $2, notify_assignment = $3, notify_review = $4, updated_at = now()
				WHERE workspace_id = $1::uuid`, a.WorkspaceID, sw.GetDue(), sw.GetAssignment(), sw.GetReview()); err != nil {
				return err
			}
		}
		n, err := notifySettings(ctx, tx, a.WorkspaceID)
		if err != nil {
			return err
		}
		out = &billingv1.Settings{Timezone: zone, Notifications: n}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &billingv1.UpdateSettingsResponse{Settings: out}, nil
}

// categoryTotals is the by-category part of a report: per category, direction and currency, what is billed and what is paid.
func (s *Store) categoryTotals(ctx context.Context, a Actor, from, to string) ([]*billingv1.CategoryTotal, error) {
	type key struct{ cat, dir, cur string }
	totals := map[key]*billingv1.CategoryTotal{}
	add := func(k key, total, paid int64) {
		c := totals[k]
		if c == nil {
			c = &billingv1.CategoryTotal{FinanceCategoryId: k.cat, Direction: k.dir, Currency: k.cur}
			totals[k] = c
		}
		c.TotalMinor += total
		c.PaidMinor += paid
	}
	// the bills with no item
	rows, err := s.pool.Query(ctx, `SELECT COALESCE(b.finance_category_id::text, ''), b.direction, b.currency, SUM(b.amount_minor), SUM(LEAST(b.paid_minor, b.amount_minor))
		FROM billing_bills b WHERE `+visible+` AND b.lifecycle = 'active' AND b.due_on >= $3::date AND b.due_on < $4::date
		AND NOT EXISTS (SELECT 1 FROM billing_bill_items i WHERE i.bill_id = b.id)
		GROUP BY 1, 2, 3`, a.WorkspaceID, a.UserID, from, to)
	if err != nil {
		return nil, wrapDB(err)
	}
	for rows.Next() {
		var k key
		var total, paid int64
		if err := rows.Scan(&k.cat, &k.dir, &k.cur, &total, &paid); err != nil {
			rows.Close()
			return nil, wrapDB(err)
		}
		add(k, total, paid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	// the bills with items, item by item
	rows, err = s.pool.Query(ctx, `SELECT b.id::text, b.direction, b.currency, b.amount_minor, LEAST(b.paid_minor, b.amount_minor),
			COALESCE(i.finance_category_id::text, COALESCE(b.finance_category_id::text, '')), i.amount_minor
		FROM billing_bills b JOIN billing_bill_items i ON i.bill_id = b.id
		WHERE `+visible+` AND b.lifecycle = 'active' AND b.due_on >= $3::date AND b.due_on < $4::date
		ORDER BY b.id, i.position`, a.WorkspaceID, a.UserID, from, to)
	if err != nil {
		return nil, wrapDB(err)
	}
	type line struct {
		cat string
		w   int64
	}
	var cur struct {
		id, dir, cur string
		amount, paid int64
		lines        []line
	}
	flush := func() {
		if cur.id == "" {
			return
		}
		ws := make([]int64, len(cur.lines))
		for i, l := range cur.lines {
			ws[i] = l.w
		}
		tot, paid := allocate(cur.amount, ws), allocate(cur.paid, ws)
		for i, l := range cur.lines {
			add(key{l.cat, cur.dir, cur.cur}, tot[i], paid[i])
		}
	}
	for rows.Next() {
		var id, dir, c, cat string
		var amount, paid, w int64
		if err := rows.Scan(&id, &dir, &c, &amount, &paid, &cat, &w); err != nil {
			rows.Close()
			return nil, wrapDB(err)
		}
		if id != cur.id {
			flush()
			cur.id, cur.dir, cur.cur, cur.amount, cur.paid, cur.lines = id, dir, c, amount, paid, nil
		}
		cur.lines = append(cur.lines, line{cat, w})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	flush()
	out := make([]*billingv1.CategoryTotal, 0, len(totals))
	for _, c := range totals {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		x, y := out[i], out[j]
		switch {
		case x.Direction != y.Direction:
			return x.Direction < y.Direction
		case x.Currency != y.Currency:
			return x.Currency < y.Currency
		case x.TotalMinor != y.TotalMinor:
			return x.TotalMinor > y.TotalMinor
		}
		return x.FinanceCategoryId < y.FinanceCategoryId
	})
	return out, nil
}
