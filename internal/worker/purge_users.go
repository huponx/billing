package worker

import (
	"context"
	"errors"

	"go.uber.org/zap"
)

// PurgeServiceName is the name billing marks deleted users purged under (IDENTITY_PURGE_SERVICES).
const PurgeServiceName = "billing"

const (
	purgeUsersPage  = 100
	purgeUserBatch  = 1000
	purgeBatchLimit = 50 // batches of one user per run, so one huge account cannot hold the loop
)

// PurgeUsers is the cleanup of deleted accounts: for each user identity lists as deleted and billing has not marked, it
// purges the personal rows (store.PurgeUserData, in batches) and marks the user purged. Safe on several replicas
// (every step is idempotent). Without an identity purger it does nothing.
func (w *Worker) PurgeUsers(ctx context.Context) error {
	if w.purger == nil {
		return nil
	}
	after := ""
	var errs []error
	for {
		users, err := w.purger.ListDeleted(ctx, PurgeServiceName, after, purgeUsersPage)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, u := range users {
			after = u.ID
			if err := w.purgeUser(ctx, u.ID); err != nil {
				w.log.Warn("purge of a deleted user failed", zap.String("user", u.ID), zap.Error(err))
				errs = append(errs, err)
			}
		}
		if len(users) < purgeUsersPage {
			return errors.Join(errs...)
		}
	}
}

func (w *Worker) purgeUser(ctx context.Context, userID string) error {
	for i := 0; i < purgeBatchLimit; i++ {
		done, err := w.st.PurgeUserData(ctx, userID, purgeUserBatch)
		if err != nil {
			return err
		}
		if done {
			return w.purger.MarkPurged(ctx, PurgeServiceName, userID, true)
		}
	}
	return nil // more next run
}
