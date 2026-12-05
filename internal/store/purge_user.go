package store

import "context"

// The data of a deleted account (identity DeleteUser; there is no foreign key to identity_users any more, so nothing
// cascades). What billing does with each column that holds a user id:
//
//	billing_idempotency_keys.user_id   personal request keys: deleted
//	billing_audit.actor_id             the trail of a workspace: kept, the user is removed from it (NULL)
//	billing_bills / billing_templates  owner_id, assignee_id, created_by: kept as history (they are only ids; a shared
//	                                   bill of a user who left was handed over by TransferDepartedOwners, a personal one is
//	                                   seen by no one but stays in the books of its payments)
//	billing_payments, billing_payment_operations, billing_adjustments  created_by: kept (money history, ids only)
//
// PurgeUserData does one batch of it.

// PurgeUserData deletes or detaches the personal rows of a deleted user, at most batch rows of each kind, and reports
// whether nothing is left (call again until done).
func (s *Store) PurgeUserData(ctx context.Context, userID string, batch int) (done bool, err error) {
	var n int64
	tag, err := s.pool.Exec(ctx, `DELETE FROM billing_idempotency_keys WHERE ctid = ANY (ARRAY(
		SELECT ctid FROM billing_idempotency_keys WHERE user_id = $1::uuid LIMIT $2))`, userID, batch)
	if err != nil {
		return false, wrapDB(err)
	}
	n += tag.RowsAffected()
	tag, err = s.pool.Exec(ctx, `UPDATE billing_audit SET actor_id = NULL WHERE id = ANY (ARRAY(
		SELECT id FROM billing_audit WHERE actor_id = $1::uuid LIMIT $2))`, userID, batch)
	if err != nil {
		return false, wrapDB(err)
	}
	n += tag.RowsAffected()
	return n == 0, nil
}
