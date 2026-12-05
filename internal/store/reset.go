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
	return s.clear(ctx, workspaceID, false)
}

// DeleteWorkspace removes everything billing keeps for a workspace that is being deleted: what ResetWorkspace deletes
// and the settings row. There is no cascade from the workspace any more (it lives in another database), so this is
// the only way these rows go. Idempotent.
func (s *Store) DeleteWorkspace(ctx context.Context, workspaceID string) error {
	return s.clear(ctx, workspaceID, true)
}

// The tables that hold rows per workspace (every billing table with a workspace_id column; a test compares this list
// with the schema). ResetWorkspace and DeleteWorkspace use it, and so does the sweep of orphans (WorkspaceIDs).
const (
	settingsTable = "billing_workspace_settings"
)

var (
	// deletedTables are deleted explicitly, children before parents. billing_audit holds a log of bills that are gone
	// by then.
	deletedTables = []string{
		"billing_adjustments",
		"billing_payments",
		"billing_payment_operations",
		"billing_bills",
		"billing_templates",
		"billing_audit",
		"billing_idempotency_keys",
		"billing_notification_log",
	}
	// cascadeTables go with their bill or template (foreign key within billing).
	cascadeTables = []string{"billing_bill_items", "billing_template_items"}
)

func (s *Store) clear(ctx context.Context, workspaceID string, remove bool) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		// The worker that generates the bills of a template locks the template; so does this: a generation in
		// flight commits first, and the bill it made is deleted below, or it finds the template gone.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM billing_templates WHERE workspace_id = $1::uuid FOR UPDATE`, workspaceID); err != nil {
			return err
		}
		// Children before parents; the items of bills and templates cascade.
		for _, t := range deletedTables {
			if _, err := tx.Exec(ctx, `DELETE FROM `+t+` WHERE workspace_id = $1::uuid`, workspaceID); err != nil {
				return err
			}
		}
		if remove {
			if _, err := tx.Exec(ctx, `DELETE FROM `+settingsTable+` WHERE workspace_id = $1::uuid`, workspaceID); err != nil {
				return err
			}
		}
		return nil
	})
}
