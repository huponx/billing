package store

import (
	"context"
	"errors"
	"time"

	billingv1 "github.com/huponx/protogen/go/billing/v1"
	"github.com/jackc/pgx/v5"
)

// This file is what the notifier (internal/notify) asks of the database: the switches of the workspace and the facts a
// notification talks about.

// NotifySettings reads the notification switches of the workspace (all on when the workspace has no settings yet).
func (s *Store) NotifySettings(ctx context.Context, workspaceID string) (*billingv1.NotificationSettings, error) {
	return notifySettings(ctx, s.pool, workspaceID)
}

func notifySettings(ctx context.Context, q querier, workspaceID string) (*billingv1.NotificationSettings, error) {
	n := &billingv1.NotificationSettings{Due: true, Assignment: true, Review: true}
	err := q.QueryRow(ctx, `SELECT notify_due, notify_assignment, notify_review FROM billing_workspace_settings WHERE workspace_id = $1::uuid`,
		workspaceID).Scan(&n.Due, &n.Assignment, &n.Review)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, wrapDB(err)
	}
	return n, nil
}

// BillNotice is what a notification about a bill (and one of its payments) says, and who may be told.
type BillNotice struct {
	WorkspaceID, WorkspaceName, BillID, Name, Direction, Currency, Visibility string
	OwnerID, AssigneeID                                                       string
	// PaymentAmount is the amount of the payment (or of the operation making it), 0 when there is none.
	PaymentAmount int64
	// CreatedBy is who made the payment or the operation, "" when there is none.
	CreatedBy string
}

// BillNotice reads the facts for a notification about a bill; paymentID may be empty.
func (s *Store) BillNotice(ctx context.Context, billID, paymentID string) (BillNotice, error) {
	var n BillNotice
	err := s.pool.QueryRow(ctx, `SELECT b.workspace_id::text, COALESCE(NULLIF(w.name, ''), 'Bill'), b.id::text, b.name, b.direction, b.currency, b.visibility,
			b.owner_id::text, b.assignee_id::text,
			COALESCE(p.amount_minor, o.amount_minor, 0), COALESCE(o.created_by::text, p.created_by::text, '')
		FROM billing_bills b JOIN workspace_workspaces w ON w.id = b.workspace_id
		LEFT JOIN billing_payments p ON p.id = NULLIF($2, '')::uuid AND p.bill_id = b.id
		LEFT JOIN billing_payment_operations o ON o.payment_id = NULLIF($2, '')::uuid AND o.bill_id = b.id
		WHERE b.id = $1::uuid`, billID, paymentID).
		Scan(&n.WorkspaceID, &n.WorkspaceName, &n.BillID, &n.Name, &n.Direction, &n.Currency, &n.Visibility, &n.OwnerID, &n.AssigneeID, &n.PaymentAmount, &n.CreatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return n, notFoundR(ReasonBillNotFound, "bill not found")
	}
	return n, wrapDB(err)
}

// Members keeps the users of the list who are members of the workspace, in the order given and without repeats.
func (s *Store) Members(ctx context.Context, workspaceID string, userIDs ...string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, id := range userIDs {
		if id == "" || seen[id] || checkUUID("user_id", id) != nil {
			continue
		}
		seen[id] = true
		ok, err := isMember(ctx, s.pool, workspaceID, id)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, id)
		}
	}
	return out, nil
}

// WorkspaceName is the name shown in a notification ("Bill" for a workspace without one).
func (s *Store) WorkspaceName(ctx context.Context, workspaceID string) (string, error) {
	var name string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(NULLIF(name, ''), 'Bill') FROM workspace_workspaces WHERE id = $1::uuid`, workspaceID).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "Bill", nil
	}
	return name, wrapDB(err)
}

// UserName is the display name of a user of identity ("" when unknown).
func (s *Store) UserName(ctx context.Context, userID string) (string, error) {
	var n string
	err := s.pool.QueryRow(ctx, `SELECT name FROM identity_users WHERE id = $1::uuid`, userID).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return n, wrapDB(err)
}

// PurgeAudit deletes the rows of the activity trail older than olderThan, a batch at a time so the table is not locked
// for long, and returns how many. The orphan-transaction rows stay: AuditOrphanOnce reads them to write each one once.
func (s *Store) PurgeAudit(ctx context.Context, olderThan time.Duration) (int64, error) {
	var total int64
	for {
		tag, err := s.pool.Exec(ctx, `DELETE FROM billing_audit WHERE id IN (
			SELECT id FROM billing_audit WHERE created_at < now() - make_interval(secs => $1) AND action <> $2 ORDER BY id LIMIT $3)`,
			olderThan.Seconds(), ActionFinanceOrphan, auditPurgeBatch)
		if err != nil {
			return total, wrapDB(err)
		}
		total += tag.RowsAffected()
		if tag.RowsAffected() < auditPurgeBatch {
			return total, nil
		}
	}
}

// auditPurgeBatch is how many rows one DELETE of PurgeAudit removes.
const auditPurgeBatch = 1000

// PurgeNotificationLog deletes the claims older than olderThan and returns how many; after that an old alert could be
// claimed again, so keep the retention longer than the longest period of an alert.
func (s *Store) PurgeNotificationLog(ctx context.Context, olderThan time.Duration) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM billing_notification_log WHERE sent_at < now() - make_interval(secs => $1)`, olderThan.Seconds())
	return tag.RowsAffected(), wrapDB(err)
}
