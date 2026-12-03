package worker

import (
	"context"
	"errors"
	"fmt"

	"github.com/huponx/billing/internal/live"
	"github.com/huponx/billing/internal/store"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
	"go.uber.org/zap"
)

const (
	// integrationConsumer is the name billing reads the change log of the integration service under.
	integrationConsumer = "bill"
	kindInvoice         = "invoice"
	opUpsert            = "upsert"

	lockIntegrationPoll      int64 = 7_449_001_003
	lockIntegrationReconcile int64 = 7_449_001_004
)

// PollIntegration reads the changes of the integration service after the cursor and imports the invoices as bills. Only one
// replica polls at a time.
func (w *Worker) PollIntegration(ctx context.Context) error {
	if w.integ == nil {
		return nil
	}
	return w.exclusive(ctx, lockIntegrationPoll, "integration_poll", w.pollIntegration)
}

// lostCursor says whether the cursor cannot be trusted and where it must go: below what the service still keeps (changes
// were purged: continue from the oldest available) or above what it has (its database was reset: start from its maximum).
//
// LIMIT: integration offers no listing of all the records of a consumer, so billing cannot re-read what it missed; the
// changes that left the log are lost until the provider is synced again (a sync emits a change for every current record).
// This is what "reconciliation" means here, as opposed to the full reconciliation of Finance.
func lostCursor(cursor int64, resp *integrationv1.ListChangesResponse) (int64, bool) {
	switch {
	case cursor > resp.GetMaxAvailableId():
		return resp.GetMaxAvailableId(), true
	case cursor < resp.GetMinAvailableId()-1:
		return resp.GetMinAvailableId() - 1, true
	}
	return cursor, false
}

func (w *Worker) pollIntegration(ctx context.Context) error {
	cursor, err := w.st.IntegrationCursor(ctx)
	if err != nil {
		return err
	}
	for {
		resp, err := w.integ.ListChanges(ctx, integrationConsumer, cursor, eventPage)
		if err != nil {
			return err
		}
		if to, lost := lostCursor(cursor, resp); lost {
			w.log.Warn("integration cursor lost: continuing from what is available", zap.Int64("cursor", cursor), zap.Int64("to", to),
				zap.Int64("min_available_id", resp.GetMinAvailableId()), zap.Int64("max_available_id", resp.GetMaxAvailableId()))
			if err := w.st.SetIntegrationCursor(ctx, to); err != nil {
				return err
			}
			cursor = to
			continue
		}
		changes := resp.GetChanges()
		recs, err := w.invoiceRecords(ctx, changes)
		if err != nil {
			return err
		}
		pending := false // the cursor is ahead of what was written (changes that import nothing)
		for _, ch := range changes {
			rec := recs[ch.GetRecordId()]
			if ch.GetKind() != kindInvoice || ch.GetOp() != opUpsert || rec == nil {
				cursor, pending = ch.GetId(), true
				continue
			}
			if err := w.importInvoice(ctx, ch, rec); err != nil {
				return err
			}
			cursor, pending = ch.GetId(), false
		}
		if pending {
			if err := w.st.SetIntegrationCursor(ctx, cursor); err != nil {
				return err
			}
		}
		if len(changes) < eventPage {
			return nil
		}
	}
}

// invoiceRecords fetches the records of the invoice upserts of a page in one call.
func (w *Worker) invoiceRecords(ctx context.Context, changes []*integrationv1.Change) (map[string]*integrationv1.Record, error) {
	var ids []string
	seen := map[string]bool{}
	for _, ch := range changes {
		if ch.GetKind() == kindInvoice && ch.GetOp() == opUpsert && !seen[ch.GetRecordId()] {
			seen[ch.GetRecordId()] = true
			ids = append(ids, ch.GetRecordId())
		}
	}
	out := map[string]*integrationv1.Record{}
	if len(ids) == 0 {
		return out, nil
	}
	recs, err := w.integ.GetRecords(ctx, integrationConsumer, ids)
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		out[r.GetId()] = r
	}
	return out, nil
}

// importInvoice applies one change and moves the cursor to it, in one transaction. A record that is not a usable invoice is
// skipped (the cursor moves on); a failure of the database is retried and the change skipped after a few attempts.
func (w *Worker) importInvoice(ctx context.Context, ch *integrationv1.Change, rec *integrationv1.Record) error {
	inv, err := store.ParseInvoice(ch, rec)
	if err != nil {
		w.log.Warn("integration record skipped", zap.Int64("change", ch.GetId()), zap.String("record", ch.GetRecordId()), zap.Error(err))
		return w.st.SetIntegrationCursor(ctx, ch.GetId())
	}
	res, err := w.st.ApplyIntegration(ctx, &inv, ch.GetId())
	if err != nil {
		w.ifails[ch.GetId()]++
		if w.ifails[ch.GetId()] >= poisonAttempts {
			w.log.Error("integration change skipped after repeated failures", zap.Int64("change", ch.GetId()), zap.Error(err))
			delete(w.ifails, ch.GetId())
			return w.st.SetIntegrationCursor(ctx, ch.GetId())
		}
		return fmt.Errorf("integration change %d: %w", ch.GetId(), err)
	}
	delete(w.ifails, ch.GetId())
	if res.Changed() {
		w.log.Info("bill imported", zap.Int64("change", ch.GetId()), zap.String("bill", res.BillID), zap.Bool("created", res.Created))
		live.Publish(ctx, w.bus, res.WorkspaceID, live.EntityBills)
	}
	return nil
}

// ReconcileIntegration is the daily safety net: it moves a cursor that is lost (see lostCursor) even when no poll noticed.
func (w *Worker) ReconcileIntegration(ctx context.Context) error {
	if w.integ == nil {
		return nil
	}
	return w.exclusive(ctx, lockIntegrationReconcile, "integration_reconcile", func(ctx context.Context) error {
		cursor, err := w.st.IntegrationCursor(ctx)
		if err != nil {
			return err
		}
		resp, err := w.integ.ListChanges(ctx, integrationConsumer, cursor, 1)
		if err != nil {
			return err
		}
		to, lost := lostCursor(cursor, resp)
		if !lost {
			return nil
		}
		w.log.Warn("integration cursor lost: reconciled", zap.Int64("cursor", cursor), zap.Int64("to", to))
		return errors.Join(w.st.SetIntegrationCursor(ctx, to))
	})
}
