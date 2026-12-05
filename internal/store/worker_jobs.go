package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/workspaceclient"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
)

// This file is what the background worker (internal/worker) asks of the database. Every function takes `scope`: the
// workspaces to look at, nil for all of them (production); the tests of the worker scope it to their own workspace so
// they never touch the rows of another test running against the same database.

// Audit codes written by the worker.
const (
	ActionPaidRepaired        = "bill.paid_repaired"
	ActionOperationAutoClosed = "payment.operation_review"
	ActionOwnerLeft           = "owner.left_workspace"
)

// ---- period generation ----

// GenerateStats is what a run of GeneratePeriods did.
type GenerateStats struct {
	Templates int // active templates looked at
	Locked    int // skipped: another replica holds them
	Created   int // bills created
	Errors    int
	// Workspaces are the workspaces that got a new bill (each once, in the order met).
	Workspaces []string
}

// GeneratePeriods generates the periods of every active template (see GenerateForTemplate): each template in its own
// transaction, locked FOR UPDATE SKIP LOCKED so a template another replica is working on is left to it, and "today" is
// the civil date in the time zone of the workspace of the template. One failing template does not stop the others.
func (s *Store) GeneratePeriods(ctx context.Context, scope []string) (GenerateStats, error) {
	var st GenerateStats
	var errs []error
	todays := map[string]time.Time{}
	after := "00000000-0000-0000-0000-000000000000"
	const page = 500
	for {
		rows, err := s.pool.Query(ctx, `SELECT id::text, workspace_id::text FROM billing_templates
			WHERE status = 'active' AND id > $1::uuid AND ($2::uuid[] IS NULL OR workspace_id = ANY($2::uuid[])) ORDER BY id LIMIT $3`, after, scope, page)
		if err != nil {
			return st, wrapDB(err)
		}
		type ref struct{ id, ws string }
		var refs []ref
		for rows.Next() {
			var r ref
			if err := rows.Scan(&r.id, &r.ws); err != nil {
				rows.Close()
				return st, wrapDB(err)
			}
			refs = append(refs, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return st, wrapDB(err)
		}
		for _, r := range refs {
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			st.Templates++
			today, ok := todays[r.ws]
			if !ok {
				var err error
				if today, err = s.TodayOf(ctx, r.ws); err != nil {
					st.Errors++
					errs = append(errs, fmt.Errorf("template %s: %w", r.id, err))
					continue
				}
				todays[r.ws] = today
			}
			var n int
			var locked bool
			err := s.tx(ctx, func(tx pgx.Tx) error {
				var id string
				err := tx.QueryRow(ctx, `SELECT id::text FROM billing_templates WHERE id = $1::uuid AND status = 'active' FOR UPDATE SKIP LOCKED`, r.id).Scan(&id)
				if errors.Is(err, pgx.ErrNoRows) {
					locked = true // locked by another replica, or no longer active
					return nil
				}
				if err != nil {
					return err
				}
				n, err = s.GenerateForTemplate(ctx, tx, r.id, today)
				return err
			})
			switch {
			case err != nil:
				st.Errors++
				errs = append(errs, fmt.Errorf("template %s: %w", r.id, err))
			case locked:
				st.Locked++
			default:
				st.Created += n
				if n > 0 && !slices.Contains(st.Workspaces, r.ws) {
					st.Workspaces = append(st.Workspaces, r.ws)
				}
			}
		}
		if len(refs) < page {
			break
		}
		after = refs[len(refs)-1].id
	}
	return st, errors.Join(errs...)
}

// ---- notifications ----

// DueBill is a bill the notifier may talk about: open (active, not settled) and due around today.
type DueBill struct {
	ID, WorkspaceID, WorkspaceName, Name, Direction, Counterparty, Currency string
	Amount, Paid                                                            int64
	DueOn                                                                   time.Time
	// Recipients are the owner and, for a shared bill, the assignee: only those who are members of the workspace now.
	Recipients []string
}

// NotifyWorkspaces lists the workspaces that have an open bill due in a window around the date of `now` (wide enough
// for every time zone; the notifier narrows it down with the date of each workspace).
func (s *Store) NotifyWorkspaces(ctx context.Context, scope []string, now time.Time) ([]string, error) {
	day := now.UTC().Format(dateLayout)
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT workspace_id::text FROM billing_bills
		WHERE lifecycle = 'active' AND amount_minor > 0 AND paid_minor < amount_minor AND due_on BETWEEN $1::date - 9 AND $1::date + 5
		AND ($2::uuid[] IS NULL OR workspace_id = ANY($2::uuid[])) ORDER BY 1`, day, scope)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, wrapDB(err)
		}
		out = append(out, id)
	}
	return out, wrapDB(rows.Err())
}

// DueBills lists the open bills of a workspace due from 7 days before today to 3 days after, with who may be told.
// The name of the workspace and its members come from the workspace service; a workspace it does not know has no due
// bills here.
func (s *Store) DueBills(ctx context.Context, workspaceID string, today time.Time) ([]DueBill, error) {
	rows, err := s.pool.Query(ctx, `SELECT b.id::text, b.workspace_id::text, b.name, b.direction, b.counterparty, b.currency,
			b.amount_minor, b.paid_minor, b.due_on, b.owner_id::text, b.assignee_id::text, b.visibility
		FROM billing_bills b
		WHERE b.workspace_id = $1::uuid AND b.lifecycle = 'active' AND b.amount_minor > 0 AND b.paid_minor < b.amount_minor
		AND b.due_on BETWEEN $2::date - 7 AND $2::date + 3 ORDER BY b.due_on, b.id`, workspaceID, fmtDate(today))
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	type row struct {
		d                           DueBill
		owner, assignee, visibility string
	}
	var list []row
	for rows.Next() {
		var r row
		d := &r.d
		if err := rows.Scan(&d.ID, &d.WorkspaceID, &d.Name, &d.Direction, &d.Counterparty, &d.Currency, &d.Amount, &d.Paid, &d.DueOn, &r.owner, &r.assignee, &r.visibility); err != nil {
			return nil, wrapDB(err)
		}
		d.DueOn = time.Date(d.DueOn.Year(), d.DueOn.Month(), d.DueOn.Day(), 0, 0, 0, 0, time.UTC)
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	if len(list) == 0 {
		return nil, nil
	}
	if s.dir == nil {
		return nil, errors.New("billing store: the workspace directory is not set")
	}
	got, err := s.dir.BatchGet(ctx, []string{workspaceID})
	if err != nil {
		return nil, err
	}
	ws, ok := got[workspaceID]
	if !ok {
		return nil, nil
	}
	member := map[string]bool{}
	for _, m := range ws.Members {
		member[m.UserID] = true
	}
	name := workspaceLabel(ws.Name)
	out := make([]DueBill, 0, len(list))
	for _, r := range list {
		r.d.WorkspaceName = name
		if member[r.owner] {
			r.d.Recipients = append(r.d.Recipients, r.owner)
		}
		if r.visibility == "shared" && r.assignee != r.owner && member[r.assignee] {
			r.d.Recipients = append(r.d.Recipients, r.assignee)
		}
		slices.Sort(r.d.Recipients)
		out = append(out, r.d)
	}
	return out, nil
}

// ---- following Finance ----

// ReconcileTargetsIn is ReconcileTargets restricted to some workspaces (nil: all).
func (s *Store) ReconcileTargetsIn(ctx context.Context, scope []string, after string, limit int) ([]string, error) {
	if after == "" {
		after = "00000000-0000-0000-0000-000000000000"
	}
	rows, err := s.pool.Query(ctx, `SELECT id::text FROM (
			SELECT p.id FROM billing_payments p WHERE p.account_id IS NOT NULL AND (p.state = 'valid' OR p.review_reason IS NOT NULL)
				AND ($3::uuid[] IS NULL OR p.workspace_id = ANY($3::uuid[]))
			UNION SELECT o.payment_id FROM billing_payment_operations o WHERE o.status IN `+openOps+` AND o.account_id IS NOT NULL
				AND ($3::uuid[] IS NULL OR o.workspace_id = ANY($3::uuid[]))
		) t(id) WHERE id > $1::uuid ORDER BY id LIMIT $2`, after, limit, scope)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, wrapDB(err)
		}
		out = append(out, id)
	}
	return out, wrapDB(rows.Err())
}

// AuditOrphanOnce records an orphan transaction unless it was recorded before (the daily reconciliation meets the same
// orphan every day). It reports whether it wrote a row.
func (s *Store) AuditOrphanOnce(ctx context.Context, workspaceID, paymentID, transactionID string) (bool, error) {
	var seen bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing_audit WHERE action = $1 AND detail->>'payment_id' = $2)`, ActionFinanceOrphan, paymentID).Scan(&seen); err != nil {
		return false, wrapDB(err)
	}
	if seen {
		return false, nil
	}
	return true, s.AuditOrphan(ctx, workspaceID, paymentID, transactionID)
}

// CompleteFinancePosted finishes step 3 of the operations Finance already recorded (FINANCE_POSTED) whose caller never
// came back: no call to Finance is needed. An operation that cannot be completed for a business reason (the bill moved
// on) goes to RECONCILIATION_REQUIRED for a person; a database error is returned and retried at the next run.
// PostedResult is what CompleteFinancePosted did.
type PostedResult struct {
	Done       int              // operations completed
	Workspaces []string         // the workspaces of the completed ones (each once)
	Review     []StaleOperation // operations that went to RECONCILIATION_REQUIRED: a person must decide
}

func (s *Store) CompleteFinancePosted(ctx context.Context, scope []string) (PostedResult, error) {
	var res PostedResult
	rows, err := s.pool.Query(ctx, `SELECT id::text FROM billing_payment_operations WHERE status = 'FINANCE_POSTED'
		AND ($1::uuid[] IS NULL OR workspace_id = ANY($1::uuid[])) ORDER BY updated_at, id LIMIT 200`, scope)
	if err != nil {
		return res, wrapDB(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return res, wrapDB(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, wrapDB(err)
	}
	var errs []error
	for _, id := range ids {
		var ws, bill string
		err := s.tx(ctx, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT workspace_id::text, bill_id::text FROM billing_payment_operations WHERE id = $1::uuid`, id).Scan(&ws, &bill); err != nil {
				return err
			}
			return completeOperation(ctx, tx, id, "")
		})
		if err == nil {
			res.Done++
			if !slices.Contains(res.Workspaces, ws) {
				res.Workspaces = append(res.Workspaces, ws)
			}
			continue
		}
		var ae *apperror.Error
		if errors.As(err, &ae) && (ae.Code == codes.FailedPrecondition || ae.Code == codes.InvalidArgument) {
			msg := ae.Message
			var review *StaleOperation
			if e := s.tx(ctx, func(tx pgx.Tx) error {
				var ws, bill, pay, by string
				if err := tx.QueryRow(ctx, `UPDATE billing_payment_operations SET status = 'RECONCILIATION_REQUIRED', error = $2, error_reason = $3, updated_at = now()
					WHERE id = $1::uuid AND status = 'FINANCE_POSTED' RETURNING workspace_id::text, bill_id::text, payment_id::text, created_by::text`, id, msg, ae.Reason).Scan(&ws, &bill, &pay, &by); err != nil {
					if errors.Is(err, pgx.ErrNoRows) {
						return nil
					}
					return err
				}
				review = &StaleOperation{WorkspaceID: ws, BillID: bill, PaymentID: pay, OperationID: id, CreatedBy: by}
				return audit(ctx, tx, ws, "", bill, "", ActionOperationAutoClosed, map[string]any{"operation_id": id, "reason": ae.Reason, "message": msg})
			}); e != nil {
				errs = append(errs, e)
			} else if review != nil {
				res.Review = append(res.Review, *review)
			}
			continue
		}
		errs = append(errs, fmt.Errorf("operation %s: %w", id, err))
	}
	return res, errors.Join(errs...)
}

// RepairPaid brings paid_minor back to the SUM of the valid payments where it drifted (it is only a cache), one bill at
// a time under its lock, with an audit row. It returns the number of bills it repaired.
func (s *Store) RepairPaid(ctx context.Context, scope []string) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT b.id::text FROM billing_bills b WHERE ($1::uuid[] IS NULL OR b.workspace_id = ANY($1::uuid[]))
		AND b.paid_minor <> COALESCE((SELECT SUM(p.amount_minor) FROM billing_payments p WHERE p.bill_id = b.id AND p.state = 'valid'), 0) ORDER BY b.id LIMIT 500`, scope)
	if err != nil {
		return 0, wrapDB(err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, wrapDB(err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, wrapDB(err)
	}
	fixed := 0
	var errs []error
	for _, id := range ids {
		err := s.tx(ctx, func(tx pgx.Tx) error {
			var ws string
			var cached, sum int64
			if err := tx.QueryRow(ctx, `SELECT workspace_id::text, paid_minor FROM billing_bills WHERE id = $1::uuid FOR UPDATE`, id).Scan(&ws, &cached); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor), 0) FROM billing_payments WHERE bill_id = $1::uuid AND state = 'valid'`, id).Scan(&sum); err != nil {
				return err
			}
			if cached == sum {
				return nil
			}
			if _, err := recomputePaid(ctx, tx, id); err != nil {
				return err
			}
			fixed++
			return audit(ctx, tx, ws, "", id, "", ActionPaidRepaired, map[string]any{"cached_minor": cached, "sum_minor": sum})
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("bill %s: %w", id, err))
		}
	}
	return fixed, errors.Join(errs...)
}

// ---- members who left ----

// OwnerHandOver is what TransferDepartedOwners did.
type OwnerHandOver struct {
	Bills, Templates, PausedTemplates int
	// Handed lists what changed hands (and what only got a new assignee), for the realtime event and the notification.
	Handed []Handed
	// Workspaces are the workspaces where a bill, a template or a pause changed (each once).
	Workspaces []string
}

// Handed is a bill or template the hand-over gave to a new owner or assignee.
type Handed struct {
	WorkspaceID, ID       string
	Bill                  bool // false: a template
	Owner, Assignee       string
	OldOwner, OldAssignee string
	// What a notification says about it.
	Name, Direction, Currency string
	Amount, Version           int64
}

const handOverBatch = 200

// directoryBatch is how many workspaces TransferDepartedOwners asks the workspace service about in one call.
const directoryBatch = 100

// membership is what the SQL of the hand-over gets instead of a join with workspace_members: pairs (workspace, user)
// of members and (workspace, user) of owners, as parallel arrays.
type membership struct{ wsIDs, userIDs, ownerWS, ownerIDs []string }

func newMembership(entries map[string]workspaceclient.Entry) membership {
	var m membership
	for id, e := range entries {
		for _, mem := range e.Members {
			m.wsIDs = append(m.wsIDs, id)
			m.userIDs = append(m.userIDs, mem.UserID)
			if mem.Role == workspaceclient.Owner {
				m.ownerWS = append(m.ownerWS, id)
				m.ownerIDs = append(m.ownerIDs, mem.UserID)
			}
		}
	}
	return m
}

// forWorkspaceBatches calls fn for every batch of at most directoryBatch workspaces of the scope that have a row of
// `table` matching cond (the keyset is the workspace id), with their members as the workspace service reports them
// now. A workspace the service does not know is left out: nothing is changed in it.
func (s *Store) forWorkspaceBatches(ctx context.Context, table, cond string, scope []string, fn func(ids []string, m membership) (stop bool, err error)) error {
	if s.dir == nil {
		return errors.New("billing store: the workspace directory is not set")
	}
	after := "00000000-0000-0000-0000-000000000000"
	for {
		rows, err := s.pool.Query(ctx, fmt.Sprintf(`SELECT DISTINCT workspace_id::text FROM %s WHERE %s AND workspace_id > $1::uuid
			AND ($2::uuid[] IS NULL OR workspace_id = ANY($2::uuid[])) ORDER BY 1 LIMIT $3`, table, cond), after, scope, directoryBatch)
		if err != nil {
			return wrapDB(err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return wrapDB(err)
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return wrapDB(err)
		}
		if len(ids) == 0 {
			return nil
		}
		after = ids[len(ids)-1]
		entries, err := s.dir.BatchGet(ctx, ids)
		if err != nil {
			return err
		}
		known := ids[:0:0]
		for _, id := range ids {
			if _, ok := entries[id]; ok {
				known = append(known, id)
			}
		}
		if len(known) > 0 {
			if stop, err := fn(known, newMembership(entries)); err != nil || stop {
				return err
			}
		}
		if len(ids) < directoryBatch {
			return nil
		}
	}
}

// TransferDepartedOwners is the fallback of the guard of the workspace service (which refuses a leave while the member
// owns shared work, and fails open): a shared bill or template whose owner is no longer a member goes to the owner of
// the workspace, with an audit row; so does the assignee of a shared bill or template who is no longer a member (they
// could not act on it). A personal template of a member who left is paused (their personal bills stay, seen by no one).
// Who is a member comes from the workspace service, a batch of workspaces at a time, and goes into the statements as
// arrays; a bill whose workspace the service does not know is left alone.
func (s *Store) TransferDepartedOwners(ctx context.Context, scope []string) (OwnerHandOver, error) {
	var out OwnerHandOver
	for _, kind := range []struct {
		table, action string
		count         *int
		bill          bool
	}{
		{"billing_bills", ActionBillTransferred, &out.Bills, true},
		{"billing_templates", ActionTemplateTransferred, &out.Templates, false},
	} {
		err := s.forWorkspaceBatches(ctx, kind.table, `visibility = 'shared'`, scope, func(ids []string, ms membership) (bool, error) {
			for {
				var handed []Handed
				err := s.tx(ctx, func(tx pgx.Tx) error {
					handed = nil
					var err error
					handed, err = s.handOver(ctx, tx, kind.table, kind.action, kind.bill, ids, ms)
					return err
				})
				if err != nil {
					return true, err
				}
				out.Handed = append(out.Handed, handed...)
				*kind.count += len(handed)
				if len(handed) < handOverBatch {
					return false, nil
				}
			}
		})
		if err != nil {
			return out, err
		}
	}
	// the personal templates of members who left are paused
	var pausedWS []string
	err := s.forWorkspaceBatches(ctx, "billing_templates", `visibility = 'personal' AND status = 'active'`, scope, func(ids []string, ms membership) (bool, error) {
		var paused []pausedTemplate
		err := s.tx(ctx, func(tx pgx.Tx) error {
			var err error
			paused, err = s.pauseDeparted(ctx, tx, ids, ms)
			return err
		})
		for _, p := range paused {
			pausedWS = append(pausedWS, p.ws)
		}
		out.PausedTemplates += len(paused)
		return err != nil, err
	})
	if err != nil {
		return out, err
	}
	for _, h := range out.Handed {
		if !slices.Contains(out.Workspaces, h.WorkspaceID) {
			out.Workspaces = append(out.Workspaces, h.WorkspaceID)
		}
	}
	for _, ws := range pausedWS {
		if !slices.Contains(out.Workspaces, ws) {
			out.Workspaces = append(out.Workspaces, ws)
		}
	}
	return out, nil
}

// handOver moves one batch (at most handOverBatch rows) of shared rows of the workspaces to the owner of their
// workspace, in the transaction tx.
func (s *Store) handOver(ctx context.Context, tx pgx.Tx, table, action string, bill bool, wsIDs []string, ms membership) ([]Handed, error) {
	rows, err := tx.Query(ctx, fmt.Sprintf(`WITH members AS (SELECT ws, uid FROM unnest($3::uuid[], $4::uuid[]) AS m(ws, uid)),
			owners AS (SELECT ws, uid FROM unnest($5::uuid[], $6::uuid[]) AS o(ws, uid)),
			cand AS (
				SELECT b.id, b.workspace_id, b.owner_id AS old_owner, b.assignee_id AS old_assignee,
					CASE WHEN EXISTS (SELECT 1 FROM members m WHERE m.ws = b.workspace_id AND m.uid = b.owner_id) THEN b.owner_id ELSE wo.uid END AS new_owner
				FROM %[1]s b JOIN owners wo ON wo.ws = b.workspace_id
				WHERE b.visibility = 'shared' AND b.workspace_id = ANY($1::uuid[])
					AND (NOT EXISTS (SELECT 1 FROM members m WHERE m.ws = b.workspace_id AND m.uid = b.owner_id)
						OR NOT EXISTS (SELECT 1 FROM members m WHERE m.ws = b.workspace_id AND m.uid = b.assignee_id))
				ORDER BY b.id LIMIT $2 FOR UPDATE OF b SKIP LOCKED)
			UPDATE %[1]s b SET owner_id = c.new_owner,
				assignee_id = CASE WHEN EXISTS (SELECT 1 FROM members m WHERE m.ws = b.workspace_id AND m.uid = b.assignee_id) THEN b.assignee_id ELSE c.new_owner END,
				version = b.version + 1, updated_at = now()
			FROM cand c WHERE b.id = c.id
			RETURNING b.id::text, b.workspace_id::text, c.old_owner::text, c.old_assignee::text, b.owner_id::text, b.assignee_id::text,
				b.name, b.direction, b.currency, b.amount_minor, b.version`, table), wsIDs, handOverBatch, ms.wsIDs, ms.userIDs, ms.ownerWS, ms.ownerIDs)
	if err != nil {
		return nil, err
	}
	type moved struct {
		id, ws, oldOwner, oldAssignee, owner, assignee, name, direction, currency string
		amount, version                                                           int64
	}
	var list []moved
	for rows.Next() {
		var m moved
		if err := rows.Scan(&m.id, &m.ws, &m.oldOwner, &m.oldAssignee, &m.owner, &m.assignee, &m.name, &m.direction, &m.currency, &m.amount, &m.version); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var handed []Handed
	for _, m := range list {
		act := action
		if m.oldOwner == m.owner {
			act = ActionBillUpdated // only the assignee was gone
			if !bill {
				act = ActionTemplateUpdated
			}
		}
		detail := map[string]any{"from": m.oldOwner, "to": m.owner, "assignee_from": m.oldAssignee, "assignee_to": m.assignee, "reason": ActionOwnerLeft}
		billID, tmpl := "", ""
		if bill {
			billID = m.id
		} else {
			tmpl = m.id
		}
		if err := audit(ctx, tx, m.ws, "", billID, tmpl, act, detail); err != nil {
			return nil, err
		}
		handed = append(handed, Handed{WorkspaceID: m.ws, ID: m.id, Bill: bill, Owner: m.owner, Assignee: m.assignee, OldOwner: m.oldOwner, OldAssignee: m.oldAssignee,
			Name: m.name, Direction: m.direction, Currency: m.currency, Amount: m.amount, Version: m.version})
	}
	return handed, nil
}

type pausedTemplate struct{ id, ws, owner string }

// pauseDeparted pauses the active personal templates of the workspaces whose owner is not a member any more.
func (s *Store) pauseDeparted(ctx context.Context, tx pgx.Tx, wsIDs []string, ms membership) ([]pausedTemplate, error) {
	rows, err := tx.Query(ctx, `WITH members AS (SELECT ws, uid FROM unnest($2::uuid[], $3::uuid[]) AS m(ws, uid))
		UPDATE billing_templates t SET status = 'paused', version = version + 1, updated_at = now()
		WHERE t.visibility = 'personal' AND t.status = 'active' AND t.workspace_id = ANY($1::uuid[])
		AND NOT EXISTS (SELECT 1 FROM members m WHERE m.ws = t.workspace_id AND m.uid = t.owner_id)
		RETURNING t.id::text, t.workspace_id::text, t.owner_id::text`, wsIDs, ms.wsIDs, ms.userIDs)
	if err != nil {
		return nil, err
	}
	var list []pausedTemplate
	for rows.Next() {
		var p pausedTemplate
		if err := rows.Scan(&p.id, &p.ws, &p.owner); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, p := range list {
		if err := audit(ctx, tx, p.ws, "", "", p.id, ActionTemplatePaused, map[string]any{"owner": p.owner, "reason": ActionOwnerLeft}); err != nil {
			return nil, err
		}
	}
	return list, nil
}
