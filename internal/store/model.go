package store

import (
	"context"
	"time"

	"github.com/huponx/billing/internal/status"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// billRow is a bill with what is derived from its neighbours in the same query.
type billRow struct {
	ID, WorkspaceID, TemplateID, PeriodOn           string
	Direction, Name, Note, CategoryID, Counterparty string
	Visibility, OwnerID, AssigneeID, Currency       string
	Expected, Amount, Paid                          int64
	IssuedOn, DueOn, Lifecycle, CancelReason        string
	Version                                         int64
	LastPaidOn                                      string
	Source, SourceLabel, DefaultAccountID           string
	CreatedAt                                       time.Time
	Reserved, Discount                              int64
	Waived                                          bool
	Attention                                       int64
}

// billCols is the select list of a bill with the alias b: the amount held by the operations in flight, the discount in
// force (not reversed, not superseded), whether a waiver took it to zero, and what waits for a decision.
const billCols = `b.id::text, b.workspace_id::text, COALESCE(b.template_id::text, ''), COALESCE(b.period_on::text, ''), b.direction, b.name, b.note,
	COALESCE(b.finance_category_id::text, ''), b.counterparty, b.visibility, b.owner_id::text, b.assignee_id::text, b.currency,
	b.expected_minor, b.amount_minor, b.paid_minor, b.issued_on::text, b.due_on::text, b.lifecycle, b.cancel_reason, b.version, b.created_at,
	COALESCE((SELECT SUM(o.amount_minor + o.discount_minor) FROM billing_payment_operations o WHERE o.bill_id = b.id AND o.status IN ` + openOps + `), 0),
	COALESCE((SELECT SUM(-a.delta_minor) FROM billing_adjustments a WHERE a.bill_id = b.id AND a.adjustment_type IN ('discount_fixed', 'discount_percent')
		AND a.superseded_at IS NULL AND NOT EXISTS (SELECT 1 FROM billing_adjustments r WHERE r.reverses_adjustment_id = a.id)), 0),
	b.amount_minor = 0 AND EXISTS (SELECT 1 FROM billing_adjustments w WHERE w.bill_id = b.id AND w.adjustment_type = 'waiver'),
	(SELECT count(*) FROM billing_payments p WHERE p.bill_id = b.id AND p.review_reason IS NOT NULL)
		+ (SELECT count(*) FROM billing_payment_operations o WHERE o.bill_id = b.id AND o.status = 'RECONCILIATION_REQUIRED'),
	` + lastPaidOn + `, b.source, b.source_label, COALESCE(b.default_account_id::text, '')`

// lastPaidOn is the date of the latest valid payment of the bill (” when none): the list of the done bills is grouped by it.
const lastPaidOn = `COALESCE((SELECT max(p.paid_on)::text FROM billing_payments p WHERE p.bill_id = b.id AND p.state = 'valid'), '')`

func scanBill(r pgx.Row) (billRow, error) {
	var b billRow
	err := r.Scan(&b.ID, &b.WorkspaceID, &b.TemplateID, &b.PeriodOn, &b.Direction, &b.Name, &b.Note, &b.CategoryID, &b.Counterparty,
		&b.Visibility, &b.OwnerID, &b.AssigneeID, &b.Currency, &b.Expected, &b.Amount, &b.Paid, &b.IssuedOn, &b.DueOn, &b.Lifecycle,
		&b.CancelReason, &b.Version, &b.CreatedAt, &b.Reserved, &b.Discount, &b.Waived, &b.Attention, &b.LastPaidOn, &b.Source, &b.SourceLabel, &b.DefaultAccountID)
	return b, err
}

// visibleTo: a personal bill is seen by its owner only (not even the owner of the workspace), a shared one by every member.
func (b billRow) visibleTo(a Actor) bool { return b.Visibility == "shared" || b.OwnerID == a.UserID }

// writableBy: the owner and the assignee of a shared bill and the owner and the admins of the workspace change it; a
// personal bill only its owner.
func (b billRow) writableBy(a Actor) bool {
	if b.Visibility == "personal" {
		return b.OwnerID == a.UserID
	}
	return b.OwnerID == a.UserID || b.AssigneeID == a.UserID || a.Manager()
}

// Remaining is what is left to pay once what the operations in flight hold is taken out.
func (b billRow) Remaining() int64 {
	if r := b.Amount - b.Paid - b.Reserved; r > 0 {
		return r
	}
	return 0
}

func (b billRow) proto(a Actor, today string) *billingv1.Bill {
	return &billingv1.Bill{
		Id: b.ID, TemplateId: b.TemplateID, PeriodOn: b.PeriodOn, Direction: b.Direction, Name: b.Name, Note: b.Note,
		FinanceCategoryId: b.CategoryID, Counterparty: b.Counterparty, Visibility: b.Visibility, OwnerId: b.OwnerID, AssigneeId: b.AssigneeID,
		Currency: b.Currency, ExpectedMinor: b.Expected, AmountMinor: b.Amount, PaidMinor: b.Paid, RemainingMinor: b.Remaining(),
		IssuedOn: b.IssuedOn, DueOn: b.DueOn, Lifecycle: b.Lifecycle, Status: status.Derive(b.Lifecycle, b.Amount, b.Paid, b.DueOn, today),
		Waived: b.Waived, DiscountMinor: b.Discount, NeedsAttentionCount: b.Attention, Version: b.Version,
		CreatedAt: timestamppb.New(b.CreatedAt), CancelReason: b.CancelReason, CanWrite: b.writableBy(a), LastPaidOn: b.LastPaidOn, Source: b.Source, SourceLabel: b.SourceLabel, DefaultAccountId: b.DefaultAccountID,
	}
}

// loadBill reads a bill of the workspace; lock takes the row for update. A bill the caller may not see is not found.
func loadBill(ctx context.Context, q querier, a Actor, id string, lock bool) (billRow, error) {
	if err := checkUUID("bill_id", id); err != nil {
		return billRow{}, notFoundR(ReasonBillNotFound, "bill not found")
	}
	sql := `SELECT ` + billCols + ` FROM billing_bills b WHERE b.id = $1::uuid AND b.workspace_id = $2`
	if lock {
		sql += ` FOR UPDATE OF b`
	}
	b, err := scanBill(q.QueryRow(ctx, sql, id, a.WorkspaceID))
	if err == pgx.ErrNoRows {
		return b, notFoundR(ReasonBillNotFound, "bill not found")
	}
	if err != nil {
		return b, err
	}
	if !b.visibleTo(a) {
		return b, notFoundR(ReasonBillNotFound, "bill not found")
	}
	return b, nil
}

// loadBillAny reads a bill without a caller (the worker and the reconciliation).
func loadBillAny(ctx context.Context, q querier, id string, lock bool) (billRow, error) {
	sql := `SELECT ` + billCols + ` FROM billing_bills b WHERE b.id = $1::uuid`
	if lock {
		sql += ` FOR UPDATE OF b`
	}
	b, err := scanBill(q.QueryRow(ctx, sql, id))
	if err == pgx.ErrNoRows {
		return b, notFoundR(ReasonBillNotFound, "bill not found")
	}
	return b, err
}

// requireWrite refuses a caller that may see the bill but not change it.
func requireWrite(a Actor, b billRow) error {
	if !b.writableBy(a) {
		return denied(ReasonNotAllowed, "you may not change this bill", "what", "bill")
	}
	return nil
}

// requireActive refuses a bill that is skipped or cancelled.
func requireActive(b billRow) error {
	if b.Lifecycle != status.LifecycleActive {
		return precond(ReasonBillNotActive, "the bill is "+b.Lifecycle, "lifecycle", b.Lifecycle)
	}
	return nil
}

// ---- payments ----

type paymentRow struct {
	ID, WorkspaceID, BillID, OperationID string
	Amount, Discount                     int64
	PaidOn, Method, Reference, AccountID string
	TransactionID, State, VoidReason     string
	ReviewReason, CreatedBy              string
	CreatedAt                            time.Time
}

const paymentCols = `p.id::text, p.workspace_id::text, p.bill_id::text, p.operation_id::text, p.amount_minor, p.discount_minor, p.paid_on::text, p.method, p.reference,
	COALESCE(p.account_id::text, ''), COALESCE(p.finance_transaction_id::text, ''), p.state, COALESCE(p.void_reason, ''), COALESCE(p.review_reason, ''),
	p.created_by::text, p.created_at`

func scanPayment(r pgx.Row) (paymentRow, error) {
	var p paymentRow
	err := r.Scan(&p.ID, &p.WorkspaceID, &p.BillID, &p.OperationID, &p.Amount, &p.Discount, &p.PaidOn, &p.Method, &p.Reference, &p.AccountID,
		&p.TransactionID, &p.State, &p.VoidReason, &p.ReviewReason, &p.CreatedBy, &p.CreatedAt)
	return p, err
}

func (p paymentRow) proto() *billingv1.Payment {
	return &billingv1.Payment{
		Id: p.ID, BillId: p.BillID, AmountMinor: p.Amount, PaidOn: p.PaidOn, Method: p.Method, Reference: p.Reference, AccountId: p.AccountID,
		FinanceTransactionId: p.TransactionID, State: p.State, VoidReason: p.VoidReason, ReviewReason: p.ReviewReason, OperationId: p.OperationID,
		CreatedBy: p.CreatedBy, CreatedAt: timestamppb.New(p.CreatedAt), DiscountMinor: p.Discount,
	}
}

func loadPayment(ctx context.Context, q querier, workspaceID, id string, lock bool) (paymentRow, error) {
	if checkUUID("payment_id", id) != nil {
		return paymentRow{}, notFoundR(ReasonPaymentNotFound, "payment not found")
	}
	sql := `SELECT ` + paymentCols + ` FROM billing_payments p WHERE p.id = $1::uuid AND p.workspace_id = $2`
	if lock {
		sql += ` FOR UPDATE OF p`
	}
	p, err := scanPayment(q.QueryRow(ctx, sql, id, workspaceID))
	if err == pgx.ErrNoRows {
		return p, notFoundR(ReasonPaymentNotFound, "payment not found")
	}
	return p, err
}

// ---- operations ----

type opRow struct {
	ID, WorkspaceID, BillID, PaymentID    string
	Amount                                int64
	PaidOn, Method, Reference, AccountID  string
	DiscountKind                          string
	DiscountValue, DiscountMinor          int64
	Key, FinanceKey, TransactionID        string
	Status, Error, ErrorReason, CreatedBy string
	CreatedAt, UpdatedAt                  time.Time
}

const opCols = `o.id::text, o.workspace_id::text, o.bill_id::text, o.payment_id::text, o.amount_minor, o.paid_on::text, o.method, o.reference,
	COALESCE(o.account_id::text, ''), COALESCE(o.discount_kind, ''), COALESCE(o.discount_value, 0), o.discount_minor, o.idempotency_key::text,
	o.finance_idempotency_key::text, COALESCE(o.finance_transaction_id::text, ''), o.status, o.error, o.error_reason, o.created_by::text, o.created_at, o.updated_at`

func scanOp(r pgx.Row) (opRow, error) {
	var o opRow
	err := r.Scan(&o.ID, &o.WorkspaceID, &o.BillID, &o.PaymentID, &o.Amount, &o.PaidOn, &o.Method, &o.Reference, &o.AccountID, &o.DiscountKind,
		&o.DiscountValue, &o.DiscountMinor, &o.Key, &o.FinanceKey, &o.TransactionID, &o.Status, &o.Error, &o.ErrorReason, &o.CreatedBy, &o.CreatedAt, &o.UpdatedAt)
	return o, err
}

func (o opRow) proto() *billingv1.PaymentOperation {
	out := &billingv1.PaymentOperation{
		Id: o.ID, BillId: o.BillID, PaymentId: o.PaymentID, AmountMinor: o.Amount, DiscountMinor: o.DiscountMinor, Status: o.Status,
		Error: o.Error, ErrorReason: o.ErrorReason, FinanceTransactionId: o.TransactionID, CreatedBy: o.CreatedBy,
		CreatedAt: timestamppb.New(o.CreatedAt), UpdatedAt: timestamppb.New(o.UpdatedAt),
	}
	if o.DiscountKind != "" {
		out.Discount = &billingv1.Discount{Kind: o.DiscountKind, Value: o.DiscountValue}
	}
	return out
}

// ---- adjustments ----

type adjRow struct {
	ID, BillID, Type, PaymentID, ReversesID string
	Old, New, Delta                         int64
	Origin                                  string
	Provisional                             bool
	SupersededAt                            *time.Time
	PercentBP                               int64
	Reason, CreatedBy                       string
	CreatedAt                               time.Time
	Reversed                                bool
}

const adjCols = `a.id::text, a.bill_id::text, a.adjustment_type, COALESCE(a.payment_id::text, ''), COALESCE(a.reverses_adjustment_id::text, ''),
	a.old_amount_minor, a.new_amount_minor, a.delta_minor, a.origin, a.provisional, a.superseded_at, COALESCE(a.percent_bp, 0), a.reason,
	COALESCE(a.created_by::text, ''), a.created_at, EXISTS (SELECT 1 FROM billing_adjustments r WHERE r.reverses_adjustment_id = a.id)`

func scanAdj(r pgx.Row) (adjRow, error) {
	var a adjRow
	err := r.Scan(&a.ID, &a.BillID, &a.Type, &a.PaymentID, &a.ReversesID, &a.Old, &a.New, &a.Delta, &a.Origin, &a.Provisional, &a.SupersededAt,
		&a.PercentBP, &a.Reason, &a.CreatedBy, &a.CreatedAt, &a.Reversed)
	return a, err
}

func (a adjRow) proto() *billingv1.Adjustment {
	out := &billingv1.Adjustment{
		Id: a.ID, BillId: a.BillID, AdjustmentType: a.Type, PaymentId: a.PaymentID, ReversesAdjustmentId: a.ReversesID, OldAmountMinor: a.Old,
		NewAmountMinor: a.New, DeltaMinor: a.Delta, Origin: a.Origin, Provisional: a.Provisional, PercentBp: a.PercentBP, Reason: a.Reason,
		CreatedBy: a.CreatedBy, CreatedAt: timestamppb.New(a.CreatedAt), Reversed: a.Reversed,
	}
	if a.SupersededAt != nil {
		out.SupersededAt = timestamppb.New(*a.SupersededAt)
	}
	return out
}

func loadAdjustment(ctx context.Context, q querier, workspaceID, id string, lock bool) (adjRow, error) {
	if checkUUID("adjustment_id", id) != nil {
		return adjRow{}, notFoundR(ReasonAdjustmentNotFound, "adjustment not found")
	}
	sql := `SELECT ` + adjCols + ` FROM billing_adjustments a WHERE a.id = $1::uuid AND a.workspace_id = $2`
	if lock {
		sql += ` FOR UPDATE OF a`
	}
	a, err := scanAdj(q.QueryRow(ctx, sql, id, workspaceID))
	if err == pgx.ErrNoRows {
		return a, notFoundR(ReasonAdjustmentNotFound, "adjustment not found")
	}
	return a, err
}

// ---- reading the pieces of a bill ----

func listPayments(ctx context.Context, q querier, billID string) ([]*billingv1.Payment, error) {
	rows, err := q.Query(ctx, `SELECT `+paymentCols+` FROM billing_payments p WHERE p.bill_id = $1::uuid ORDER BY p.created_at, p.id`, billID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*billingv1.Payment
	for rows.Next() {
		p, err := scanPayment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p.proto())
	}
	return out, rows.Err()
}

func listAdjustments(ctx context.Context, q querier, billID string) ([]*billingv1.Adjustment, error) {
	rows, err := q.Query(ctx, `SELECT `+adjCols+` FROM billing_adjustments a WHERE a.bill_id = $1::uuid ORDER BY a.created_at, a.id`, billID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*billingv1.Adjustment
	for rows.Next() {
		a, err := scanAdj(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a.proto())
	}
	return out, rows.Err()
}

func listOperations(ctx context.Context, q querier, billID string) ([]*billingv1.PaymentOperation, error) {
	rows, err := q.Query(ctx, `SELECT `+opCols+` FROM billing_payment_operations o WHERE o.bill_id = $1::uuid ORDER BY o.created_at, o.id`, billID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*billingv1.PaymentOperation
	for rows.Next() {
		o, err := scanOp(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o.proto())
	}
	return out, rows.Err()
}
