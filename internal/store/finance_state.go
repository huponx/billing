package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/huponx/gocommon/apperror"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
)

// FinanceKind says how Finance's word about a transaction reached us.
type FinanceKind string

// The kinds. An event is created, voided or restored; State is a snapshot read by the reconciliation, where the
// snapshot itself (nil when Finance has no transaction for the source) says what happened.
const (
	FinanceCreated  FinanceKind = "created"
	FinanceVoided   FinanceKind = "voided"
	FinanceRestored FinanceKind = "restored"
	FinanceState    FinanceKind = "state"
)

// Outcome is what ApplyFinanceState did.
type Outcome string

// The outcomes.
const (
	OutcomeNoop             Outcome = "noop"
	OutcomeOperationDone    Outcome = "operation_completed"
	OutcomeOperationReview  Outcome = "operation_review"
	OutcomeOperationAbandon Outcome = "operation_abandoned"
	OutcomeVoided           Outcome = "voided"
	OutcomeRestored         Outcome = "restored"
	OutcomeReview           Outcome = "review"
	OutcomeOrphan           Outcome = "orphan"
	reviewNone                      = ""
	reviewOver                      = "over_amount"
	reviewCurrency                  = "currency_mismatch"
	reviewAccount                   = "account_mismatch"
	reviewAmount                    = "amount_mismatch"
	reviewSource                    = "source_mismatch"
	reviewMissing                   = "transaction_missing"
	reviewDiscount                  = "discount_conflict"
)

// ApplyFinanceState brings a payment (or the operation that is making it) in line with what Finance says about the
// transaction of its source. It is the one function the events and the reconciliation both call, and it is idempotent:
// the same word applied twice changes nothing the second time.
//
//   - A transaction that appears (created, or active in a snapshot) completes the operation of its source (the worker
//     finishes a payment whose caller never came back), after checking the snapshot against the operation.
//   - A transaction that is voided voids the valid payment (void_reason finance_voided), reversing its discount.
//   - A transaction that is active again (restored, or active in a snapshot) is NOT trusted blindly: the payment is valid
//     again only when the transaction exists, belongs to the workspace, has the currency, account, amount, source and type
//     of the payment, and the bill can take it (the other valid payments plus this one stay within the bill after its
//     discount is applied again). Otherwise the payment stays voided with a review_reason for a person to decide.
//
// src must be a BILL_PAYMENT source (anything else is ignored); snap is nil when Finance has no such transaction.
func (s *Store) ApplyFinanceState(ctx context.Context, kind FinanceKind, src *financev1.TransactionSource, snap *financev1.TransactionSnapshot) (Outcome, error) {
	a, err := s.ApplyFinance(ctx, kind, src, snap)
	return a.Outcome, err
}

// Applied is what ApplyFinance did: the outcome and what it touched, so the worker can tell the devices and the people.
// The ids are empty when the outcome is OutcomeNoop (and WorkspaceID for an orphan unknown to billing).
type Applied struct {
	Outcome     Outcome
	WorkspaceID string
	BillID      string
	PaymentID   string // the source of the transaction: the payment, or the payment the operation is making
	OperationID string // set when an operation was involved
	ReviewWhy   string // the review reason of OutcomeReview and of an operation sent to review
	ActorID     string // who acted in Finance (a void)
}

// ApplyFinance is ApplyFinanceState with what it touched.
func (s *Store) ApplyFinance(ctx context.Context, kind FinanceKind, src *financev1.TransactionSource, snap *financev1.TransactionSnapshot) (Applied, error) {
	if src == nil || src.GetType() != SourceBillPayment || checkUUID("source_id", src.GetId()) != nil {
		return Applied{Outcome: OutcomeNoop}, nil
	}
	// what Finance says, in three words
	const (
		active   = "active"
		inactive = "inactive"
		missing  = "missing"
	)
	word := active
	switch {
	case kind == FinanceVoided:
		word = inactive
	case snap == nil && kind == FinanceState:
		word = missing
	case snap == nil:
		return Applied{Outcome: OutcomeNoop}, nil
	case kind == FinanceState && !snap.GetActive():
		word = inactive
	}
	out := OutcomeNoop
	var ap Applied
	err := s.tx(ctx, func(tx pgx.Tx) error {
		out = OutcomeNoop
		ap = Applied{}
		var billID, opID string
		var havePay bool
		err := tx.QueryRow(ctx, `SELECT bill_id::text FROM billing_payments WHERE id = $1::uuid`, src.GetId()).Scan(&billID)
		switch {
		case err == nil:
			havePay = true
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		err = tx.QueryRow(ctx, `SELECT id::text, bill_id::text FROM billing_payment_operations WHERE payment_id = $1::uuid`, src.GetId()).Scan(&opID, &billID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if billID == "" {
			if snap != nil && word == active {
				out = OutcomeOrphan // Finance has money for a payment this service never heard of
				ap.WorkspaceID = snap.GetWorkspaceId()
			}
			return nil
		}
		bill, err := loadBillAny(ctx, tx, billID, true)
		if err != nil {
			return err
		}
		ap = Applied{WorkspaceID: bill.WorkspaceID, BillID: bill.ID, PaymentID: src.GetId(), OperationID: opID, ActorID: snap.GetActorId()}
		var pay paymentRow
		if havePay {
			if pay, err = scanPayment(tx.QueryRow(ctx, `SELECT `+paymentCols+` FROM billing_payments p WHERE p.id = $1::uuid FOR UPDATE OF p`, src.GetId())); err != nil {
				return err
			}
		}
		var op opRow
		haveOp := false
		if opID != "" {
			if op, err = scanOp(tx.QueryRow(ctx, `SELECT `+opCols+` FROM billing_payment_operations o WHERE o.id = $1::uuid FOR UPDATE OF o`, opID)); err != nil {
				return err
			}
			haveOp = true
		}
		inFlight := haveOp && (op.Status == OpPending || op.Status == OpFinancePosted || op.Status == OpReconciliation)

		switch {
		case !havePay && word == active:
			if !inFlight {
				if haveOp && op.Status != OpCompleted {
					out = OutcomeOrphan // we gave the operation up (FAILED) and Finance has the money anyway
				}
				return nil
			}
			if why := validateSnapshot(snap, bill, op.Amount, op.AccountID, ""); why != reviewNone || !snap.GetActive() {
				if why == reviewNone {
					why = reviewSource
				}
				if op.Status != OpReconciliation || op.ErrorReason != why {
					if _, err := tx.Exec(ctx, `UPDATE billing_payment_operations SET status = 'RECONCILIATION_REQUIRED', error = $2, error_reason = $2, updated_at = now() WHERE id = $1::uuid`, op.ID, why); err != nil {
						return err
					}
					if err := audit(ctx, tx, op.WorkspaceID, "", bill.ID, "", ActionOperationReconcile, map[string]any{"payment_id": op.PaymentID, "review_reason": why}); err != nil {
						return err
					}
				}
				out = OutcomeOperationReview
				ap.ReviewWhy = why
				return nil
			}
			if err := completeOperation(ctx, tx, op.ID, snap.GetTransactionId()); err != nil {
				return err
			}
			out = OutcomeOperationDone

		case !havePay && word == inactive:
			if inFlight {
				if _, err := tx.Exec(ctx, `UPDATE billing_payment_operations SET status = 'FAILED', error = 'Finance voided the transaction before the payment was recorded',
					error_reason = $2, updated_at = now() WHERE id = $1::uuid`, op.ID, ReasonOperationAbandoned); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE billing_bills SET version = version + 1, updated_at = now() WHERE id = $1::uuid`, bill.ID); err != nil {
					return err
				}
				if err := audit(ctx, tx, op.WorkspaceID, "", bill.ID, "", ActionOperationAbandoned, map[string]any{"payment_id": op.PaymentID}); err != nil {
					return err
				}
				out = OutcomeOperationAbandon
			}

		case havePay && word == inactive:
			if pay.State == "valid" {
				if _, err := voidPaymentTx(ctx, tx, pay.ID, "finance_voided", snap.GetActorId(), ActionPaymentFinanceVoid, nil); err != nil {
					return err
				}
				out = OutcomeVoided
			} else if pay.ReviewReason != "" {
				// Finance voided it again: nothing is left to decide
				if _, err := tx.Exec(ctx, `UPDATE billing_payments SET review_reason = NULL, updated_at = now() WHERE id = $1::uuid`, pay.ID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE billing_bills SET version = version + 1, updated_at = now() WHERE id = $1::uuid`, bill.ID); err != nil {
					return err
				}
			}

		case havePay && word == missing:
			switch {
			case pay.State == "valid" && pay.ReviewReason != reviewMissing:
				if err := setReview(ctx, tx, pay, bill.ID, reviewMissing); err != nil {
					return err
				}
				out = OutcomeReview
				ap.ReviewWhy = reviewMissing
			case pay.State == "voided" && pay.ReviewReason != "":
				if _, err := tx.Exec(ctx, `UPDATE billing_payments SET review_reason = NULL, updated_at = now() WHERE id = $1::uuid`, pay.ID); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `UPDATE billing_bills SET version = version + 1, updated_at = now() WHERE id = $1::uuid`, bill.ID); err != nil {
					return err
				}
			}

		case havePay && word == active && kind == FinanceCreated:
			// the payment exists: this is the history of its transaction (a replay of old events), not news

		case havePay && word == active:
			why := validateSnapshot(snap, bill, pay.Amount, pay.AccountID, pay.TransactionID)
			if pay.State == "valid" {
				// consistent already; a review the snapshot now clears (a transaction that came back) is closed
				if pay.ReviewReason != "" && why == reviewNone {
					if _, err := tx.Exec(ctx, `UPDATE billing_payments SET review_reason = NULL, updated_at = now() WHERE id = $1::uuid`, pay.ID); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, `UPDATE billing_bills SET version = version + 1, updated_at = now() WHERE id = $1::uuid`, bill.ID); err != nil {
						return err
					}
				}
				return nil
			}
			if why == reviewNone {
				why, err = restoreCheck(ctx, tx, bill, pay)
				if err != nil {
					return err
				}
			}
			if why != reviewNone {
				if pay.ReviewReason != why {
					if err := setReview(ctx, tx, pay, bill.ID, why); err != nil {
						return err
					}
				}
				out = OutcomeReview
				ap.ReviewWhy = why
				return nil
			}
			if err := restorePayment(ctx, tx, bill, pay, snap.GetTransactionId(), snap.GetActorId()); err != nil {
				return err
			}
			out = OutcomeRestored
		}
		return nil
	})
	ap.Outcome = out
	return ap, err
}

func setReview(ctx context.Context, tx pgx.Tx, p paymentRow, billID, why string) error {
	if _, err := tx.Exec(ctx, `UPDATE billing_payments SET review_reason = $2, updated_at = now() WHERE id = $1::uuid`, p.ID, why); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE billing_bills SET version = version + 1, updated_at = now() WHERE id = $1::uuid`, billID); err != nil {
		return err
	}
	return audit(ctx, tx, p.WorkspaceID, "", billID, "", ActionPaymentReview, map[string]any{"payment_id": p.ID, "review_reason": why})
}

// validateSnapshot compares what Finance says with what the payment (or its operation) is: the review reason of the
// first thing that differs, "" when everything agrees.
func validateSnapshot(snap *financev1.TransactionSnapshot, bill billRow, amount int64, accountID, transactionID string) string {
	switch {
	case snap == nil:
		return reviewMissing
	case snap.GetWorkspaceId() != "" && snap.GetWorkspaceId() != bill.WorkspaceID:
		return reviewSource
	case snap.GetCurrency() != bill.Currency:
		return reviewCurrency
	case accountID == "" || snap.GetAccountId() != accountID:
		return reviewAccount
	case snap.GetAmountMinor() != amount:
		return reviewAmount
	case transactionID != "" && snap.GetTransactionId() != transactionID:
		return reviewSource
	}
	want := financev1.TransactionType_TRANSACTION_TYPE_EXPENSE
	if bill.Direction == DirectionReceivable {
		want = financev1.TransactionType_TRANSACTION_TYPE_INCOME
	}
	if snap.GetType() != want {
		return reviewSource
	}
	return reviewNone
}

// restoreCheck decides whether the bill can take a voided payment back: the other valid payments, what the operations
// in flight hold and this payment stay within the amount of the bill, and so does the amount once the discount of the
// payment is applied again.
func restoreCheck(ctx context.Context, tx pgx.Tx, bill billRow, p paymentRow) (string, error) {
	var others int64
	if err := tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor), 0) FROM billing_payments WHERE bill_id = $1::uuid AND state = 'valid' AND id <> $2::uuid`, bill.ID, p.ID).Scan(&others); err != nil {
		return "", err
	}
	reserved, err := reservedExcept(ctx, tx, bill.ID, "")
	if err != nil {
		return "", err
	}
	need := others + reserved + p.Amount
	if bill.Lifecycle != "active" || need > bill.Amount {
		return reviewOver, nil
	}
	if p.Discount > 0 && (bill.Amount-p.Discount <= 0 || bill.Amount-p.Discount < need) {
		return reviewDiscount, nil
	}
	return reviewNone, nil
}

// restorePayment makes a voided payment valid again, applies its discount again as a new adjustment and recomputes paid_minor.
func restorePayment(ctx context.Context, tx pgx.Tx, bill billRow, p paymentRow, transactionID, actorID string) error {
	if _, err := tx.Exec(ctx, `UPDATE billing_payments SET state = 'valid', void_reason = NULL, review_reason = NULL,
		finance_transaction_id = COALESCE(finance_transaction_id, $2::uuid), updated_at = now() WHERE id = $1::uuid`, p.ID, nz(transactionID)); err != nil {
		return err
	}
	if _, err := recomputePaid(ctx, tx, bill.ID); err != nil {
		return err
	}
	if p.Discount > 0 {
		typ, bp := AdjDiscountFixed, int64(0)
		var origType string
		var origBP int64
		if err := tx.QueryRow(ctx, `SELECT adjustment_type, COALESCE(percent_bp, 0) FROM billing_adjustments WHERE payment_id = $1::uuid
			AND adjustment_type IN ('discount_fixed', 'discount_percent') ORDER BY created_at LIMIT 1`, p.ID).Scan(&origType, &origBP); err == nil {
			typ, bp = origType, origBP
		}
		cur, err := loadBillAny(ctx, tx, bill.ID, false)
		if err != nil {
			return err
		}
		if _, err := applyAdjustment(ctx, tx, p.WorkspaceID, bill.ID, adjSpec{
			Type: typ, NewAmount: cur.Amount - p.Discount, PercentBP: bp, PaymentID: p.ID, Origin: OriginPayment, Reason: "payment_restored", By: p.CreatedBy,
		}); err != nil {
			return err
		}
	}
	return audit(ctx, tx, p.WorkspaceID, actorID, bill.ID, "", ActionPaymentRestored, map[string]any{"payment_id": p.ID, "amount_minor": p.Amount})
}

// ResolvePayment settles a payment waiting for a decision. Accept asks Finance for the transaction now and runs the same
// checks again (the person may have raised the bill or voided another payment); reject voids the transaction at Finance
// (as the user) and closes the review.
func (s *Store) ResolvePayment(ctx context.Context, a Actor, req *billingv1.ResolvePaymentRequest) (*billingv1.ResolvePaymentResponse, error) {
	decision := req.GetDecision()
	if decision != "accept" && decision != "reject" {
		return nil, invalidR(ReasonInvalidDecision, "the decision is accept or reject")
	}
	p, err := loadPayment(ctx, s.pool, a.WorkspaceID, req.GetPaymentId(), false)
	if err != nil {
		return nil, err
	}
	b, err := loadBill(ctx, s.pool, a, p.BillID, false)
	if err != nil {
		return nil, notFoundR(ReasonPaymentNotFound, "payment not found")
	}
	if err := requireWrite(a, b); err != nil {
		return nil, err
	}
	if p.ReviewReason == "" {
		return nil, precond(ReasonPaymentNotInReview, "the payment waits for no decision")
	}
	if s.fin == nil {
		return nil, apperror.Unavailable("finance is not configured").WithReason(ReasonFinanceUnavailable)
	}
	if decision == "accept" {
		list, err := s.fin.ListTransactionsBySource(ctx, SourceBillPayment, []string{p.ID})
		if err != nil {
			return nil, financeFail(err)
		}
		var snap *financev1.TransactionSnapshot
		for _, t := range list {
			if t.GetSource().GetId() == p.ID {
				snap = t.GetSnapshot()
			}
		}
		if _, err := s.ApplyFinanceState(ctx, FinanceState, &financev1.TransactionSource{Type: SourceBillPayment, Id: p.ID}, snap); err != nil {
			return nil, err
		}
		np, err := loadPayment(ctx, s.pool, a.WorkspaceID, p.ID, false)
		if err != nil {
			return nil, wrapDB(err)
		}
		if np.State != "valid" || np.ReviewReason != "" {
			why := np.ReviewReason
			if why == "" {
				why = p.ReviewReason
			}
			return nil, precond(ReasonCannotRestore, "the payment cannot be taken back: "+why, "review_reason", why)
		}
		if err := s.tx(ctx, func(tx pgx.Tx) error {
			return audit(ctx, tx, a.WorkspaceID, a.UserID, p.BillID, "", ActionPaymentAccepted, map[string]any{"payment_id": p.ID})
		}); err != nil {
			return nil, err
		}
	} else {
		if p.TransactionID != "" {
			if _, err := s.fin.DeleteTransaction(ctx, a.WorkspaceID, p.TransactionID); err != nil && apperror.From(err).Code != codes.NotFound {
				return nil, financeFail(err)
			}
		}
		err := s.tx(ctx, func(tx pgx.Tx) error {
			if _, err := voidPaymentTx(ctx, tx, p.ID, "user", a.UserID, ActionPaymentRejected, map[string]any{"review_reason": p.ReviewReason}); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE billing_payments SET review_reason = NULL, updated_at = now() WHERE id = $1::uuid AND review_reason IS NOT NULL`, p.ID); err != nil {
				return err
			}
			return audit(ctx, tx, a.WorkspaceID, a.UserID, p.BillID, "", ActionPaymentRejected, map[string]any{"payment_id": p.ID, "review_reason": p.ReviewReason})
		})
		if err != nil {
			return nil, err
		}
	}
	np, err := loadPayment(ctx, s.pool, a.WorkspaceID, p.ID, false)
	if err != nil {
		return nil, wrapDB(err)
	}
	bill, err := s.billFor(ctx, a, p.BillID)
	return &billingv1.ResolvePaymentResponse{Payment: np.proto(), Bill: bill}, err
}

// ListReviews lists what needs attention: the payments waiting for a decision and the operations Finance may have posted
// that were never completed.
func (s *Store) ListReviews(ctx context.Context, a Actor, _ *billingv1.ListReviewsRequest) (*billingv1.ListReviewsResponse, error) {
	today, err := s.todayOf(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	out := &billingv1.ListReviewsResponse{}
	rows, err := s.pool.Query(ctx, `SELECT `+paymentCols+` FROM billing_payments p JOIN billing_bills b ON b.id = p.bill_id
		WHERE p.workspace_id = $1 AND p.review_reason IS NOT NULL AND (b.visibility = 'shared' OR b.owner_id = $2::uuid) ORDER BY p.updated_at DESC, p.id LIMIT 200`, a.WorkspaceID, a.UserID)
	if err != nil {
		return nil, wrapDB(err)
	}
	var pays []paymentRow
	for rows.Next() {
		p, err := scanPayment(rows)
		if err != nil {
			rows.Close()
			return nil, wrapDB(err)
		}
		pays = append(pays, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	for _, p := range pays {
		b, err := loadBill(ctx, s.pool, a, p.BillID, false)
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, &billingv1.ReviewItem{Bill: b.proto(a, fmtDate(today)), Payment: p.proto()})
	}
	orows, err := s.pool.Query(ctx, `SELECT `+opCols+` FROM billing_payment_operations o JOIN billing_bills b ON b.id = o.bill_id
		WHERE o.workspace_id = $1 AND o.status = 'RECONCILIATION_REQUIRED' AND (b.visibility = 'shared' OR b.owner_id = $2::uuid) ORDER BY o.updated_at DESC, o.id LIMIT 200`, a.WorkspaceID, a.UserID)
	if err != nil {
		return nil, wrapDB(err)
	}
	var ops []opRow
	for orows.Next() {
		o, err := scanOp(orows)
		if err != nil {
			orows.Close()
			return nil, wrapDB(err)
		}
		ops = append(ops, o)
	}
	orows.Close()
	if err := orows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	for _, o := range ops {
		b, err := loadBill(ctx, s.pool, a, o.BillID, false)
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, &billingv1.ReviewItem{Bill: b.proto(a, fmtDate(today)), Operation: o.proto()})
	}
	return out, nil
}

// ---- what the worker needs to follow Finance ----

// FinanceCursor is the id of the last Finance event applied.
func (s *Store) FinanceCursor(ctx context.Context) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT last_id FROM billing_finance_cursor WHERE id`).Scan(&n)
	return n, wrapDB(err)
}

// SetFinanceCursor records the last Finance event applied (it may go back: a reset Finance database restarts its ids).
func (s *Store) SetFinanceCursor(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE billing_finance_cursor SET last_id = $1, updated_at = now() WHERE id`, id)
	return wrapDB(err)
}

// ReconcileTargets pages through the payment ids a reconciliation must ask Finance about: the valid payments (and those
// waiting for a decision) that have a transaction and the operations still open, in id order after `after`.
func (s *Store) ReconcileTargets(ctx context.Context, after string, limit int) ([]string, error) {
	if after == "" {
		after = "00000000-0000-0000-0000-000000000000"
	}
	rows, err := s.pool.Query(ctx, `SELECT id::text FROM (
			SELECT p.id FROM billing_payments p WHERE p.account_id IS NOT NULL AND (p.state = 'valid' OR p.review_reason IS NOT NULL)
			UNION SELECT o.payment_id FROM billing_payment_operations o WHERE o.status IN `+openOps+` AND o.account_id IS NOT NULL
		) t(id) WHERE id > $1::uuid ORDER BY id LIMIT $2`, after, limit)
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

// HasPaymentOrOperation reports whether billing knows a payment id (a Finance transaction with this source and no such
// payment is an orphan the worker reports).
func (s *Store) HasPaymentOrOperation(ctx context.Context, paymentID string) (bool, error) {
	if checkUUID("payment_id", paymentID) != nil {
		return false, nil
	}
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing_payments WHERE id = $1::uuid) OR EXISTS (SELECT 1 FROM billing_payment_operations WHERE payment_id = $1::uuid)`, paymentID).Scan(&ok)
	return ok, wrapDB(err)
}

// AuditOrphan records a Finance transaction of a BILL_PAYMENT source that billing has no payment or operation for.
func (s *Store) AuditOrphan(ctx context.Context, workspaceID, paymentID, transactionID string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		return audit(ctx, tx, workspaceID, "", "", "", ActionFinanceOrphan, map[string]any{"payment_id": paymentID, "transaction_id": transactionID, "note": fmt.Sprint("no payment or operation")})
	})
}
