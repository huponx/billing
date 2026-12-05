package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// ResetWorkspace deletes the bills, payments, adjustments and recurring templates of the workspace, with their logs.
// It is for a personal workspace that starts again (the workspace service decides that). The settings row (created on
// first use) and the cursors, which belong to no workspace, stay. One transaction, so a failure leaves the data as it
// was; running it again on an empty workspace changes nothing.
func (s *Store) ResetWorkspace(ctx context.Context, workspaceID string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		// The worker that generates the bills of a template locks the template; so does this: a generation in
		// flight commits first, and the bill it made is deleted below, or it finds the template gone.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM billing_templates WHERE workspace_id = $1::uuid FOR UPDATE`, workspaceID); err != nil {
			return err
		}
		// Children before parents; the items of bills and templates cascade.
		for _, q := range []string{
			`DELETE FROM billing_adjustments WHERE workspace_id = $1::uuid`,
			`DELETE FROM billing_payments WHERE workspace_id = $1::uuid`,
			`DELETE FROM billing_payment_operations WHERE workspace_id = $1::uuid`,
			`DELETE FROM billing_bills WHERE workspace_id = $1::uuid`,
			`DELETE FROM billing_templates WHERE workspace_id = $1::uuid`,
			// the log of a bill points at a bill that is gone
			`DELETE FROM billing_audit WHERE workspace_id = $1::uuid`,
			`DELETE FROM billing_idempotency_keys WHERE workspace_id = $1::uuid`,
			`DELETE FROM billing_notification_log WHERE workspace_id = $1::uuid`,
		} {
			if _, err := tx.Exec(ctx, q, workspaceID); err != nil {
				return err
			}
		}
		return nil
	})
}
