package store

import (
	"context"
	"fmt"

	"github.com/huponx/gocommon/currency"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	"github.com/jackc/pgx/v5"
)

// The types of an adjustment.
const (
	AdjActualBilled     = "actual_billed"
	AdjDiscountPercent  = "discount_percent"
	AdjDiscountFixed    = "discount_fixed"
	AdjSurcharge        = "surcharge"
	AdjWaiver           = "waiver"
	AdjCorrection       = "correction"
	AdjReversal         = "reversal"
	OriginUser          = "user"
	OriginTemplateDef   = "template_default"
	OriginTemplateRep   = "template_reprice"
	OriginPayment       = "payment"
	OriginSystem        = "system"
	DiscountKindFixed   = "fixed"
	DiscountKindPercent = "percent"
)

// adjSpec describes an adjustment to apply: the new amount (the server computed it) and where it comes from.
type adjSpec struct {
	Type        string
	NewAmount   int64
	PercentBP   int64
	PaymentID   string
	ReversesID  string
	Origin      string
	Provisional bool
	Reason      string
	Key         string
	By          string
	// ExcludeOp is the operation whose reservation is being completed (its own hold does not count against it).
	ExcludeOp string
}

func isDiscountType(t string) bool { return t == AdjDiscountFixed || t == AdjDiscountPercent }

// reservedExcept is what the operations in flight hold on a bill, leaving one operation out.
func reservedExcept(ctx context.Context, q querier, billID, excludeOp string) (int64, error) {
	var n int64
	err := q.QueryRow(ctx, `SELECT COALESCE(SUM(amount_minor + discount_minor), 0) FROM billing_payment_operations
		WHERE bill_id = $1::uuid AND status IN `+openOps+` AND ($2 = '' OR id <> NULLIF($2, '')::uuid)`, billID, excludeOp).Scan(&n)
	return n, err
}

// applyAdjustment writes one adjustment and moves the amount of the bill (which the caller holds locked). It enforces
// the rules every adjustment shares: the new amount is not negative, only a waiver takes it to zero, and an amount that
// goes down never goes below what is paid plus what the operations in flight hold.
func applyAdjustment(ctx context.Context, tx pgx.Tx, workspaceID, billID string, sp adjSpec) (adjRow, error) {
	b, err := loadBillAny(ctx, tx, billID, true)
	if err != nil {
		return adjRow{}, err
	}
	old, newAmt := b.Amount, sp.NewAmount
	delta := newAmt - old
	switch {
	case newAmt < 0:
		return adjRow{}, fieldErr("new_amount_minor", "must not be negative")
	case newAmt == 0 && sp.Type != AdjWaiver:
		return adjRow{}, precond(ReasonAmountZero, "only a waiver takes the amount to zero")
	}
	if delta < 0 {
		reserved, err := reservedExcept(ctx, tx, billID, sp.ExcludeOp)
		if err != nil {
			return adjRow{}, err
		}
		if min := b.Paid + reserved; newAmt < min {
			return adjRow{}, precond(ReasonAmountBelowPaid, "the amount cannot go below what is paid or reserved", "min_minor", fmt.Sprint(min))
		}
	}
	var id string
	err = tx.QueryRow(ctx, `INSERT INTO billing_adjustments (workspace_id, bill_id, adjustment_type, payment_id, reverses_adjustment_id, old_amount_minor,
			new_amount_minor, delta_minor, origin, provisional, percent_bp, reason, idempotency_key, created_by, created_at)
		VALUES ($1, $2::uuid, $3, $4::uuid, $5::uuid, $6, $7, $8, $9, $10, $11, $12, $13::uuid, $14::uuid, clock_timestamp()) RETURNING id::text`,
		workspaceID, billID, sp.Type, nz(sp.PaymentID), nz(sp.ReversesID), old, newAmt, delta, sp.Origin, sp.Provisional,
		func() any {
			if sp.PercentBP == 0 {
				return nil
			}
			return sp.PercentBP
		}(), sp.Reason, nz(sp.Key), nz(sp.By)).Scan(&id)
	if err != nil {
		if isUniqueViolation(err) && sp.ReversesID != "" {
			return adjRow{}, precond(ReasonAlreadyReversed, "the adjustment is already reversed")
		}
		return adjRow{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE billing_bills SET amount_minor = $2, version = version + 1, updated_at = now() WHERE id = $1::uuid`, billID, newAmt); err != nil {
		return adjRow{}, err
	}
	return loadAdjustment(ctx, tx, workspaceID, id, false)
}

// reverseAdjustment adds the reversal that gives back exactly what an adjustment took (or added).
func reverseAdjustment(ctx context.Context, tx pgx.Tx, workspaceID string, adj adjRow, origin, reason, by, key string) (adjRow, error) {
	b, err := loadBillAny(ctx, tx, adj.BillID, true)
	if err != nil {
		return adjRow{}, err
	}
	return applyAdjustment(ctx, tx, workspaceID, adj.BillID, adjSpec{
		Type: AdjReversal, NewAmount: b.Amount - adj.Delta, ReversesID: adj.ID, PaymentID: adj.PaymentID, Origin: origin, Reason: reason, By: by, Key: key,
	})
}

// reverseOfPayment reverses the discount a payment carried, once; nothing when it had none or it is already reversed.
func reverseOfPayment(ctx context.Context, tx pgx.Tx, workspaceID, paymentID, reason, by string) error {
	rows, err := tx.Query(ctx, `SELECT `+adjCols+` FROM billing_adjustments a WHERE a.payment_id = $1::uuid AND a.adjustment_type IN ('discount_fixed', 'discount_percent')
		AND NOT EXISTS (SELECT 1 FROM billing_adjustments r WHERE r.reverses_adjustment_id = a.id) ORDER BY a.created_at`, paymentID)
	if err != nil {
		return err
	}
	var adjs []adjRow
	for rows.Next() {
		a, err := scanAdj(rows)
		if err != nil {
			rows.Close()
			return err
		}
		adjs = append(adjs, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range adjs {
		if _, err := reverseAdjustment(ctx, tx, workspaceID, a, OriginPayment, reason, by, ""); err != nil {
			return err
		}
	}
	return nil
}

// discountOf computes a discount: fixed is the value, a percent is the half-up share of the base.
func discountOf(kind string, value, base int64) (int64, error) {
	switch kind {
	case DiscountKindFixed:
		if value <= 0 {
			return 0, invalidR(ReasonDiscountInvalid, "a fixed discount must be above zero", "kind", kind)
		}
		return value, nil
	case DiscountKindPercent:
		if value < 1 || value > 9999 {
			return 0, invalidR(ReasonDiscountInvalid, "a percent discount is 1 to 9999 basis points", "kind", kind)
		}
		d := currency.PercentOf(base, value)
		if d <= 0 {
			return 0, precond(ReasonDiscountZero, "the discount rounds to nothing")
		}
		return d, nil
	}
	return 0, invalidR(ReasonDiscountInvalid, "the kind of discount is fixed or percent", "kind", kind)
}

// AdjustBill changes the obligation of a bill (actual billed amount, surcharge, waiver, correction or a bill-level
// discount), optionally replacing a bill-level discount or surcharge in the same transaction. The new amount is
// computed here from the parameters; the client only previews it.
func (s *Store) AdjustBill(ctx context.Context, a Actor, req *billingv1.AdjustBillRequest) (*billingv1.AdjustBillResponse, error) {
	reason := trim(req.GetReason())
	if reason == "" {
		return nil, fieldErr("reason", "required")
	}
	if err := maxLen("reason", reason, 500); err != nil {
		return nil, err
	}
	if req.GetChange() == nil {
		return nil, fieldErr("change", "required")
	}
	res, replayed, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "AdjustBill", req, true, func(tx pgx.Tx) (Result, error) {
		b, err := loadBill(ctx, tx, a, req.GetBillId(), true)
		if err != nil {
			return nil, err
		}
		if err := requireWrite(a, b); err != nil {
			return nil, err
		}
		if err := checkVersion(req.GetExpectedVersion(), b.Version); err != nil {
			return nil, err
		}
		if err := requireActive(b); err != nil {
			return nil, err
		}
		if id := req.GetReplacesAdjustmentId(); id != "" {
			old, err := loadAdjustment(ctx, tx, a.WorkspaceID, id, true)
			if err != nil || old.BillID != b.ID {
				return nil, notFoundR(ReasonAdjustmentNotFound, "adjustment not found")
			}
			if err := checkReversible(old); err != nil {
				return nil, err
			}
			if _, err := reverseAdjustment(ctx, tx, a.WorkspaceID, old, OriginUser, reason, a.UserID, ""); err != nil {
				return nil, err
			}
			if b, err = loadBillAny(ctx, tx, b.ID, true); err != nil {
				return nil, err
			}
		}
		sp := adjSpec{Origin: OriginUser, Reason: reason, Key: req.GetIdempotencyKey(), By: a.UserID}
		old := b.Amount
		switch c := req.GetChange().(type) {
		case *billingv1.AdjustBillRequest_SetAmount:
			sp.Type, sp.NewAmount = c.SetAmount.GetAdjustmentType(), c.SetAmount.GetNewAmountMinor()
			switch sp.Type {
			case AdjActualBilled, AdjCorrection:
				if sp.NewAmount == old {
					return nil, precond(ReasonAmountUnchanged, "the amount would not change")
				}
			case AdjSurcharge:
				if sp.NewAmount <= old {
					return nil, precond(ReasonAdjustmentDirection, "a surcharge must raise the amount", "type", sp.Type)
				}
			case AdjWaiver:
				if sp.NewAmount != 0 {
					return nil, fieldErr("new_amount_minor", "a waiver sets the amount to zero")
				}
				if old == 0 {
					return nil, precond(ReasonAmountUnchanged, "the amount would not change")
				}
			default:
				return nil, fieldErr("adjustment_type", "actual_billed, surcharge, waiver or correction")
			}
		case *billingv1.AdjustBillRequest_DiscountFixed:
			d, err := discountOf(DiscountKindFixed, c.DiscountFixed.GetAmountMinor(), old)
			if err != nil {
				return nil, err
			}
			sp.Type, sp.NewAmount = AdjDiscountFixed, old-d
		case *billingv1.AdjustBillRequest_DiscountPercent:
			bp := c.DiscountPercent.GetPercentBp()
			d, err := discountOf(DiscountKindPercent, bp, old)
			if err != nil {
				return nil, err
			}
			sp.Type, sp.NewAmount, sp.PercentBP = AdjDiscountPercent, old-d, bp
		default:
			return nil, fieldErr("change", "required")
		}
		if sp.Type == AdjDiscountFixed || sp.Type == AdjDiscountPercent {
			if sp.NewAmount <= 0 {
				return nil, precond(ReasonAmountZero, "a discount cannot take the amount to zero: use a waiver")
			}
		}
		if sp.Type == AdjActualBilled || sp.Type == AdjCorrection {
			if sp.NewAmount <= 0 {
				return nil, precond(ReasonAmountZero, "only a waiver takes the amount to zero")
			}
		}
		adj, err := applyAdjustment(ctx, tx, a.WorkspaceID, b.ID, sp)
		if err != nil {
			return nil, err
		}
		if sp.Type == AdjActualBilled {
			// the real invoice replaces the discount the template gave: it stays in the history, and is never re-priced
			if _, err := tx.Exec(ctx, `UPDATE billing_adjustments SET superseded_at = now() WHERE bill_id = $1::uuid AND provisional AND superseded_at IS NULL
				AND payment_id IS NULL AND adjustment_type IN ('discount_fixed', 'discount_percent') AND id <> $2::uuid`, b.ID, adj.ID); err != nil {
				return nil, err
			}
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, b.ID, "", ActionBillAdjusted, map[string]any{
			"adjustment_id": adj.ID, "type": adj.Type, "old_amount_minor": adj.Old, "new_amount_minor": adj.New, "reason": reason, "replaces": req.GetReplacesAdjustmentId(),
		}); err != nil {
			return nil, err
		}
		return Result{"bill_id": b.ID, "adjustment_id": adj.ID}, nil
	})
	if err != nil {
		return nil, err
	}
	bill, err := s.billFor(ctx, a, res["bill_id"])
	if err != nil {
		return nil, err
	}
	adj, err := loadAdjustment(ctx, s.pool, a.WorkspaceID, res["adjustment_id"], false)
	if err != nil {
		return nil, wrapDB(err)
	}
	return &billingv1.AdjustBillResponse{Bill: bill, Adjustment: adj.proto(), Replayed: replayed}, nil
}

// checkReversible: only a bill-level discount or surcharge that is not reversed and not replaced by an actual amount.
func checkReversible(adj adjRow) error {
	switch {
	case adj.PaymentID != "" || !(isDiscountType(adj.Type) || adj.Type == AdjSurcharge):
		return precond(ReasonAdjustmentNotReversible, "only a bill-level discount or surcharge can be reversed", "type", adj.Type)
	case adj.Reversed:
		return precond(ReasonAlreadyReversed, "the adjustment is already reversed")
	case adj.SupersededAt != nil:
		return precond(ReasonAdjustmentSuperseded, "an actual billed amount replaced it")
	}
	return nil
}

// ReverseAdjustment gives back what a bill-level discount or surcharge changed, once.
func (s *Store) ReverseAdjustment(ctx context.Context, a Actor, req *billingv1.ReverseAdjustmentRequest) (*billingv1.ReverseAdjustmentResponse, error) {
	reason := trim(req.GetReason())
	if reason == "" {
		return nil, fieldErr("reason", "required")
	}
	if err := maxLen("reason", reason, 500); err != nil {
		return nil, err
	}
	res, _, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "ReverseAdjustment", req, true, func(tx pgx.Tx) (Result, error) {
		adj, err := loadAdjustment(ctx, tx, a.WorkspaceID, req.GetAdjustmentId(), false)
		if err != nil {
			return nil, err
		}
		b, err := loadBill(ctx, tx, a, adj.BillID, true)
		if err != nil {
			return nil, notFoundR(ReasonAdjustmentNotFound, "adjustment not found")
		}
		if err := requireWrite(a, b); err != nil {
			return nil, err
		}
		if err := checkVersion(req.GetExpectedVersion(), b.Version); err != nil {
			return nil, err
		}
		if err := requireActive(b); err != nil {
			return nil, err
		}
		if adj, err = loadAdjustment(ctx, tx, a.WorkspaceID, adj.ID, true); err != nil {
			return nil, err
		}
		if err := checkReversible(adj); err != nil {
			return nil, err
		}
		rev, err := reverseAdjustment(ctx, tx, a.WorkspaceID, adj, OriginUser, reason, a.UserID, req.GetIdempotencyKey())
		if err != nil {
			return nil, err
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, b.ID, "", ActionAdjustmentReversed, map[string]any{
			"adjustment_id": adj.ID, "reversal_id": rev.ID, "reason": reason, "new_amount_minor": rev.New,
		}); err != nil {
			return nil, err
		}
		return Result{"bill_id": b.ID, "adjustment_id": rev.ID}, nil
	})
	if err != nil {
		return nil, err
	}
	bill, err := s.billFor(ctx, a, res["bill_id"])
	if err != nil {
		return nil, err
	}
	rev, err := loadAdjustment(ctx, s.pool, a.WorkspaceID, res["adjustment_id"], false)
	if err != nil {
		return nil, wrapDB(err)
	}
	return &billingv1.ReverseAdjustmentResponse{Bill: bill, Adjustment: rev.proto()}, nil
}

// ListAdjustments lists the adjustments of a bill the caller may see, oldest first.
func (s *Store) ListAdjustments(ctx context.Context, a Actor, req *billingv1.ListAdjustmentsRequest) (*billingv1.ListAdjustmentsResponse, error) {
	if _, err := loadBill(ctx, s.pool, a, req.GetBillId(), false); err != nil {
		return nil, err
	}
	out, err := listAdjustments(ctx, s.pool, req.GetBillId())
	return &billingv1.ListAdjustmentsResponse{Adjustments: out}, wrapDB(err)
}
