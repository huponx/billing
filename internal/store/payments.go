package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/financeclient"
	"github.com/huponx/gocommon/idempotency"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
)

// The states of a payment operation.
const (
	OpPending        = "PENDING"
	OpFinancePosted  = "FINANCE_POSTED"
	OpCompleted      = "COMPLETED"
	OpFailed         = "FAILED"
	OpReconciliation = "RECONCILIATION_REQUIRED"
)

// financeFail turns an error of a call to Finance into the error a client sees: a definite refusal is "finance
// rejected" (the reason of Finance in the params), an unknown outcome is "finance unavailable" (retry with the same key).
func financeFail(err error) error {
	if financeclient.Certain(err) {
		ae := apperror.From(err)
		return apperror.FailedPrecondition(ae.Message).WithReason(ReasonFinanceRejected, "finance_reason", ae.Reason, "message", ae.Message, "code", ae.CodeName())
	}
	return apperror.Unavailable("finance did not answer; retry with the same key").WithReason(ReasonFinanceUnavailable)
}

// failedErr is the error a FAILED operation answers with, now and on every retry of its key.
func failedErr(o opRow) error {
	switch o.ErrorReason {
	case ReasonCurrencyMismatch:
		return precond(ReasonCurrencyMismatch, o.Error)
	case ReasonOperationAbandoned:
		return precond(ReasonOperationAbandoned, o.Error)
	}
	return apperror.FailedPrecondition(o.Error).WithReason(ReasonFinanceRejected, "finance_reason", o.ErrorReason, "message", o.Error)
}

func recomputePaid(ctx context.Context, q querier, billID string) (int64, error) {
	var paid int64
	err := q.QueryRow(ctx, `UPDATE billing_bills SET paid_minor = COALESCE((SELECT SUM(amount_minor) FROM billing_payments WHERE bill_id = $1::uuid AND state = 'valid'), 0),
		version = version + 1, updated_at = now() WHERE id = $1::uuid RETURNING paid_minor`, billID).Scan(&paid)
	return paid, err
}

// RecordPayment records a payment as a short saga: reserve (a short transaction under the lock of the bill), call
// Finance outside any transaction, complete (a short transaction). The idempotency key of the request is the key of the
// operation: a retry resumes the operation where it stopped, and Finance, which sees the same key, replays the
// transaction it already made.
func (s *Store) RecordPayment(ctx context.Context, a Actor, req *billingv1.RecordPaymentRequest) (*billingv1.RecordPaymentResponse, error) {
	if k := req.GetIdempotencyKey(); k == "" {
		return nil, fieldErr("idempotency_key", "required")
	} else if err := checkUUID("idempotency_key", k); err != nil {
		return nil, err
	}
	if req.GetAmountMinor() <= 0 {
		return nil, fieldErr("amount_minor", "must be above zero")
	}
	if err := maxLen("method", req.GetMethod(), 50); err != nil {
		return nil, err
	}
	if err := maxLen("reference", req.GetReference(), 200); err != nil {
		return nil, err
	}
	if v := req.GetAccountId(); v != "" {
		if err := checkUUID("account_id", v); err != nil {
			return nil, err
		}
	}
	if d := req.GetDiscount(); d != nil && d.GetKind() != "" {
		if _, err := discountOf(d.GetKind(), d.GetValue(), 1_000_000); err != nil && !isZeroDiscount(err) {
			return nil, err
		}
	}
	paidOn := req.GetPaidOn()
	today, err := s.todayOf(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	if paidOn != "" {
		d, err := parseDate("paid_on", paidOn)
		if err != nil {
			return nil, err
		}
		if d.After(today) {
			return nil, fieldErr("paid_on", "must not be in the future")
		}
	}
	var (
		op      opRow
		existed bool
	)
	for attempt := 0; ; attempt++ {
		op, existed, err = s.reserve(ctx, a, req, fmtDate(today))
		if err == nil || attempt > 0 || !isConflict(err) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	return s.drive(ctx, a, op, existed)
}

func isZeroDiscount(err error) bool {
	var ae *apperror.Error
	return errors.As(err, &ae) && ae.Reason == ReasonDiscountZero
}

func sameRequest(o opRow, req *billingv1.RecordPaymentRequest) bool {
	kind, val := "", int64(0)
	if d := req.GetDiscount(); d != nil && d.GetKind() != "" {
		kind, val = d.GetKind(), d.GetValue()
	}
	return o.BillID == req.GetBillId() && o.Amount == req.GetAmountMinor() && o.AccountID == req.GetAccountId() &&
		o.DiscountKind == kind && o.DiscountValue == val && (req.GetPaidOn() == "" || o.PaidOn == req.GetPaidOn())
}

// reserve is step 1: under the lock of the bill, find the operation of the key or create it, holding amount + discount
// of the bill. A payment without an account has no step 2 and is completed in the same transaction.
func (s *Store) reserve(ctx context.Context, a Actor, req *billingv1.RecordPaymentRequest, today string) (opRow, bool, error) {
	var (
		out     opRow
		existed bool
	)
	err := s.tx(ctx, func(tx pgx.Tx) error {
		b, err := loadBill(ctx, tx, a, req.GetBillId(), true)
		if err != nil {
			return err
		}
		cur, err := scanOp(tx.QueryRow(ctx, `SELECT `+opCols+` FROM billing_payment_operations o
			WHERE o.workspace_id = $1 AND o.created_by = $2::uuid AND o.idempotency_key = $3::uuid`, a.WorkspaceID, a.UserID, req.GetIdempotencyKey()))
		switch {
		case err == nil:
			if !sameRequest(cur, req) {
				return idempotency.ErrKeyReused
			}
			out, existed = cur, true
			return nil
		case !errors.Is(err, pgx.ErrNoRows):
			return err
		}
		if err := requireWrite(a, b); err != nil {
			return err
		}
		if err := requireActive(b); err != nil {
			return err
		}
		remaining := b.Remaining()
		if remaining <= 0 {
			return precond(ReasonNothingToPay, "nothing is left to pay on this bill")
		}
		var kind string
		var value, discount int64
		if d := req.GetDiscount(); d != nil && d.GetKind() != "" {
			kind, value = d.GetKind(), d.GetValue()
			// a percent discount is a share of what is left before this payment
			if discount, err = discountOf(kind, value, remaining); err != nil {
				return err
			}
		}
		if req.GetAmountMinor()+discount > remaining {
			return precond(ReasonOverRemaining, "the payment and its discount exceed what is left to pay", "remaining_minor", fmt.Sprint(remaining))
		}
		paidOn := req.GetPaidOn()
		if paidOn == "" {
			paidOn = today
		}
		opID, payID := uuid.NewString(), uuid.NewString()
		finKey := uuid.NewSHA1(payNamespace, []byte(opID)).String()
		if _, err := tx.Exec(ctx, `INSERT INTO billing_payment_operations (id, workspace_id, bill_id, payment_id, amount_minor, paid_on, method, reference, account_id,
				discount_kind, discount_value, discount_minor, idempotency_key, finance_idempotency_key, status, created_by)
			VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5, $6::date, $7, $8, $9::uuid, $10, $11, $12, $13::uuid, $14::uuid, 'PENDING', $15::uuid)`,
			opID, a.WorkspaceID, b.ID, payID, req.GetAmountMinor(), paidOn, req.GetMethod(), req.GetReference(), nz(req.GetAccountId()),
			nz(kind), func() any {
				if kind == "" {
					return nil
				}
				return value
			}(), discount, req.GetIdempotencyKey(), finKey, a.UserID); err != nil {
			return err
		}
		if req.GetAccountId() == "" {
			if err := completeOperation(ctx, tx, opID, ""); err != nil {
				return err
			}
		}
		out, err = scanOp(tx.QueryRow(ctx, `SELECT `+opCols+` FROM billing_payment_operations o WHERE o.id = $1::uuid`, opID))
		return err
	})
	return out, existed, err
}

// drive takes an operation through the steps it has left.
func (s *Store) drive(ctx context.Context, a Actor, op opRow, replayed bool) (*billingv1.RecordPaymentResponse, error) {
	switch op.Status {
	case OpFailed:
		return nil, failedErr(op)
	case OpPending, OpReconciliation:
		var err error
		if op, err = s.callFinance(ctx, a, op); err != nil {
			return nil, err
		}
	}
	if op.Status == OpFinancePosted {
		err := s.tx(ctx, func(tx pgx.Tx) error { return completeOperation(ctx, tx, op.ID, op.TransactionID) })
		if err != nil {
			return nil, err
		}
		var err2 error
		if op, err2 = loadOp(ctx, s.pool, op.ID); err2 != nil {
			return nil, wrapDB(err2)
		}
	}
	if op.Status == OpFailed {
		return nil, failedErr(op)
	}
	resp := &billingv1.RecordPaymentResponse{Operation: op.proto(), Replayed: replayed}
	if op.Status == OpCompleted {
		p, err := loadPayment(ctx, s.pool, a.WorkspaceID, op.PaymentID, false)
		if err != nil {
			return nil, wrapDB(err)
		}
		resp.Payment = p.proto()
	}
	bill, err := s.billFor(ctx, a, op.BillID)
	if err != nil {
		return nil, err
	}
	resp.Bill = bill
	return resp, nil
}

func loadOp(ctx context.Context, q querier, id string) (opRow, error) {
	return scanOp(q.QueryRow(ctx, `SELECT `+opCols+` FROM billing_payment_operations o WHERE o.id = $1::uuid`, id))
}

// failOperation closes an operation that Finance refused for good, which releases what it held.
func (s *Store) failOperation(ctx context.Context, op opRow, reason, msg string) (opRow, error) {
	err := s.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE billing_payment_operations SET status = 'FAILED', error = $2, error_reason = $3, updated_at = now()
			WHERE id = $1::uuid AND status IN ('PENDING', 'RECONCILIATION_REQUIRED')`, op.ID, msg, reason)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_bills SET version = version + 1, updated_at = now() WHERE id = $1::uuid`, op.BillID); err != nil {
			return err
		}
		return audit(ctx, tx, op.WorkspaceID, op.CreatedBy, op.BillID, "", ActionOperationFailed, map[string]any{"payment_id": op.PaymentID, "reason": reason, "message": msg})
	})
	if err != nil {
		return op, err
	}
	return loadOp(ctx, s.pool, op.ID)
}

// afterFinanceError settles an operation after a failed call: a definite refusal closes it as FAILED, an unknown outcome
// leaves it PENDING for the retry.
func (s *Store) afterFinanceError(ctx context.Context, op opRow, err error) error {
	if !financeclient.Certain(err) {
		return financeFail(err)
	}
	ae := apperror.From(err)
	reason := ae.Reason
	if reason == "" {
		reason = ae.CodeName()
	}
	if _, e := s.failOperation(ctx, op, reason, ae.Message); e != nil {
		return e
	}
	return financeFail(err)
}

// callFinance is step 2: ask Finance for the account and create the transaction. It holds no transaction and no lock.
func (s *Store) callFinance(ctx context.Context, a Actor, op opRow) (opRow, error) {
	if s.fin == nil {
		return op, apperror.Unavailable("finance is not configured").WithReason(ReasonFinanceUnavailable)
	}
	bill, err := loadBill(ctx, s.pool, a, op.BillID, false)
	if err != nil {
		return op, err
	}
	acc, err := s.fin.GetAccount(ctx, op.WorkspaceID, op.AccountID)
	if err != nil {
		return op, s.afterFinanceError(ctx, op, err)
	}
	if acc.GetCurrency() != bill.Currency {
		msg := "the account is in " + acc.GetCurrency() + " and the bill in " + bill.Currency
		if _, e := s.failOperation(ctx, op, ReasonCurrencyMismatch, msg); e != nil {
			return op, e
		}
		return op, precond(ReasonCurrencyMismatch, msg, "bill_currency", bill.Currency, "account_currency", acc.GetCurrency())
	}
	if !acc.GetCanWrite() || acc.GetArchived() {
		msg := "the account cannot be written to"
		if _, e := s.failOperation(ctx, op, "account_not_writable", msg); e != nil {
			return op, e
		}
		return op, apperror.FailedPrecondition(msg).WithReason(ReasonFinanceRejected, "finance_reason", "account_not_writable", "message", msg)
	}
	typ := financev1.TransactionType_TRANSACTION_TYPE_EXPENSE
	if bill.Direction == DirectionReceivable {
		typ = financev1.TransactionType_TRANSACTION_TYPE_INCOME
	}
	cat := bill.CategoryID
	if cat == "" {
		if cat, err = s.defaultCategory(ctx, op.WorkspaceID, bill.Direction); err != nil {
			return op, s.afterFinanceError(ctx, op, err)
		}
	}
	req := &financev1.CreateTransactionRequest{
		WorkspaceId: op.WorkspaceID, IdempotencyKey: op.FinanceKey, Type: typ, AccountId: op.AccountID, AmountMinor: op.Amount, OccurredOn: op.PaidOn,
		Note:   bill.Name,
		Source: &financev1.TransactionSource{Type: SourceBillPayment, Id: op.PaymentID},
	}
	items, err := listItems(ctx, s.pool, billItems, bill.ID)
	if err != nil {
		return op, err
	}
	if len(items) > 0 {
		if req.Splits, err = itemSplits(op.Amount, items, cat); err != nil {
			return op, err
		}
	} else if cat != "" {
		req.Splits = []*financev1.Split{{CategoryId: cat}}
	}
	tr, err := s.fin.CreateTransaction(ctx, req)
	if err != nil {
		return op, s.afterFinanceError(ctx, op, err)
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE billing_payment_operations SET status = 'FINANCE_POSTED', finance_transaction_id = $2::uuid, error = '', updated_at = now()
			WHERE id = $1::uuid AND status IN ('PENDING', 'RECONCILIATION_REQUIRED')`, op.ID, tr.GetId())
		return err
	})
	if err != nil {
		return op, err
	}
	return loadOp(ctx, s.pool, op.ID)
}

// itemSplits spreads a payment over the categories of the items of the bill, in proportion to their amounts (largest
// remainder, so the splits add up to the payment). Items of one category are one split (Finance wants each category once),
// an item with no category goes under the one of the bill or the default, and a share of zero is left out. The items
// are locked once money moves, so a retry with the same key gives the same splits.
func itemSplits(amount int64, items []itemRow, fallback string) ([]*financev1.Split, error) {
	ws := make([]int64, len(items))
	for i, it := range items {
		ws[i] = it.Amount
	}
	shares := allocate(amount, ws)
	var order []string
	by := map[string]int64{}
	for i, it := range items {
		cat := it.CategoryID
		if cat == "" {
			cat = fallback
		}
		if _, ok := by[cat]; !ok {
			order = append(order, cat)
		}
		by[cat] += shares[i]
	}
	// an item with no category and nothing to put it under (Finance has no default) joins the largest split that has one
	if rest := by[""]; rest > 0 && len(order) > 1 {
		big := ""
		for _, cat := range order {
			if cat != "" && (big == "" || by[cat] > by[big]) {
				big = cat
			}
		}
		if big != "" {
			by[big] += rest
			delete(by, "")
		}
	}
	var out []*financev1.Split
	for _, cat := range order {
		if n, ok := by[cat]; ok && n > 0 {
			out = append(out, &financev1.Split{CategoryId: cat, AmountMinor: n})
		}
	}
	if len(out) == 1 && out[0].CategoryId == "" {
		return nil, nil // Finance decides
	}
	return out, nil
}

// defaultCategory is the category a payment without one is filed under at Finance: the system "other" (expense) or
// "other_income" (income). Empty when Finance has none: Finance then decides.
func (s *Store) defaultCategory(ctx context.Context, workspaceID, direction string) (string, error) {
	key, kind := "other", financev1.CategoryKind_CATEGORY_KIND_EXPENSE
	if direction == DirectionReceivable {
		key, kind = "other_income", financev1.CategoryKind_CATEGORY_KIND_INCOME
	}
	cats, err := s.fin.ListCategories(ctx, workspaceID, false)
	if err != nil {
		return "", err
	}
	for _, c := range cats {
		if c.GetSystemKey() == key && c.GetKind() == kind {
			return c.GetId(), nil
		}
	}
	return "", nil
}

// completeOperation is step 3, in the transaction of the caller: it takes the lock of the bill, inserts the payment,
// recomputes paid_minor by SUM, adds the discount of the payment as an adjustment (so a payment Finance refused leaves
// no adjustment to undo) and closes the operation. It is idempotent: a completed operation is left alone.
func completeOperation(ctx context.Context, tx pgx.Tx, opID, transactionID string) error {
	var billID string
	if err := tx.QueryRow(ctx, `SELECT bill_id::text FROM billing_payment_operations WHERE id = $1::uuid`, opID).Scan(&billID); err != nil {
		return err
	}
	if _, err := loadBillAny(ctx, tx, billID, true); err != nil {
		return err
	}
	o, err := scanOp(tx.QueryRow(ctx, `SELECT `+opCols+` FROM billing_payment_operations o WHERE o.id = $1::uuid FOR UPDATE OF o`, opID))
	if err != nil {
		return err
	}
	switch o.Status {
	case OpCompleted:
		return nil
	case OpFailed:
		return failedErr(o)
	}
	if transactionID == "" {
		transactionID = o.TransactionID
	}
	if _, err := tx.Exec(ctx, `INSERT INTO billing_payments (id, workspace_id, bill_id, operation_id, amount_minor, discount_minor, paid_on, method, reference, account_id,
			finance_transaction_id, created_by)
		VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5, $6, $7::date, $8, $9, $10::uuid, $11::uuid, $12::uuid)`,
		o.PaymentID, o.WorkspaceID, o.BillID, o.ID, o.Amount, o.DiscountMinor, o.PaidOn, o.Method, o.Reference, nz(o.AccountID), nz(transactionID), o.CreatedBy); err != nil {
		return err
	}
	if _, err := recomputePaid(ctx, tx, o.BillID); err != nil {
		return err
	}
	if o.DiscountMinor > 0 {
		cur, err := loadBillAny(ctx, tx, o.BillID, false)
		if err != nil {
			return err
		}
		typ := AdjDiscountFixed
		var bp int64
		if o.DiscountKind == DiscountKindPercent {
			typ, bp = AdjDiscountPercent, o.DiscountValue
		}
		if _, err := applyAdjustment(ctx, tx, o.WorkspaceID, o.BillID, adjSpec{
			Type: typ, NewAmount: cur.Amount - o.DiscountMinor, PercentBP: bp, PaymentID: o.PaymentID, Origin: OriginPayment, Reason: "payment_discount",
			By: o.CreatedBy, ExcludeOp: o.ID,
		}); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE billing_payment_operations SET status = 'COMPLETED', finance_transaction_id = COALESCE($2::uuid, finance_transaction_id),
		error = '', error_reason = '', updated_at = now() WHERE id = $1::uuid`, o.ID, nz(transactionID)); err != nil {
		return err
	}
	return audit(ctx, tx, o.WorkspaceID, o.CreatedBy, o.BillID, "", ActionPaymentRecorded, map[string]any{
		"payment_id": o.PaymentID, "amount_minor": o.Amount, "discount_minor": o.DiscountMinor, "account_id": o.AccountID,
	})
}

// voidPaymentTx voids a valid payment inside the transaction of the caller: it reverses the discount the payment
// carried, recomputes paid_minor and clears any review. It reports whether the payment was valid.
func voidPaymentTx(ctx context.Context, tx pgx.Tx, paymentID, voidReason, by, action string, detail map[string]any) (bool, error) {
	var billID string
	if err := tx.QueryRow(ctx, `SELECT bill_id::text FROM billing_payments WHERE id = $1::uuid`, paymentID).Scan(&billID); err != nil {
		return false, err
	}
	if _, err := loadBillAny(ctx, tx, billID, true); err != nil {
		return false, err
	}
	p, err := scanPayment(tx.QueryRow(ctx, `SELECT `+paymentCols+` FROM billing_payments p WHERE p.id = $1::uuid FOR UPDATE OF p`, paymentID))
	if err != nil {
		return false, err
	}
	if p.State != "valid" {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE billing_payments SET state = 'voided', void_reason = $2, review_reason = NULL, updated_at = now() WHERE id = $1::uuid`, paymentID, voidReason); err != nil {
		return false, err
	}
	if err := reverseOfPayment(ctx, tx, p.WorkspaceID, paymentID, "payment_voided", by); err != nil {
		return false, err
	}
	if _, err := recomputePaid(ctx, tx, billID); err != nil {
		return false, err
	}
	if detail == nil {
		detail = map[string]any{}
	}
	detail["payment_id"], detail["amount_minor"], detail["discount_minor"] = paymentID, p.Amount, p.Discount
	return true, audit(ctx, tx, p.WorkspaceID, by, billID, "", action, detail)
}

// VoidPayment voids a payment: the transaction at Finance first (outside any transaction; Finance voids idempotently, so
// a retry is safe), then one short transaction that voids the payment, reverses its discount and recomputes paid_minor.
func (s *Store) VoidPayment(ctx context.Context, a Actor, req *billingv1.VoidPaymentRequest) (*billingv1.VoidPaymentResponse, error) {
	reason := trim(req.GetReason())
	if err := maxLen("reason", reason, 500); err != nil {
		return nil, err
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
	if p.State == "valid" && p.TransactionID != "" {
		if s.fin == nil {
			return nil, apperror.Unavailable("finance is not configured").WithReason(ReasonFinanceUnavailable)
		}
		if _, err := s.fin.DeleteTransaction(ctx, a.WorkspaceID, p.TransactionID); err != nil && apperror.From(err).Code != codes.NotFound /* already gone */ {
			return nil, financeFail(err)
		}
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		_, err := voidPaymentTx(ctx, tx, p.ID, "user", a.UserID, ActionPaymentVoided, map[string]any{"reason": reason})
		return err
	})
	if err != nil {
		return nil, err
	}
	np, err := loadPayment(ctx, s.pool, a.WorkspaceID, p.ID, false)
	if err != nil {
		return nil, wrapDB(err)
	}
	bill, err := s.billFor(ctx, a, p.BillID)
	return &billingv1.VoidPaymentResponse{Payment: np.proto(), Bill: bill}, err
}

// ListPayments lists the payments of a bill the caller may see.
func (s *Store) ListPayments(ctx context.Context, a Actor, req *billingv1.ListPaymentsRequest) (*billingv1.ListPaymentsResponse, error) {
	if _, err := loadBill(ctx, s.pool, a, req.GetBillId(), false); err != nil {
		return nil, err
	}
	out, err := listPayments(ctx, s.pool, req.GetBillId())
	return &billingv1.ListPaymentsResponse{Payments: out}, wrapDB(err)
}

// ListPaymentOperations lists operations, by default the ones that need attention (RECONCILIATION_REQUIRED and FAILED).
func (s *Store) ListPaymentOperations(ctx context.Context, a Actor, req *billingv1.ListPaymentOperationsRequest) (*billingv1.ListPaymentOperationsResponse, error) {
	statuses := []string{OpReconciliation, OpFailed}
	if v := req.GetStatus(); v != "" {
		switch v {
		case OpPending, OpFinancePosted, OpCompleted, OpFailed, OpReconciliation:
			statuses = []string{v}
		default:
			return nil, invalidR(ReasonInvalidFilter, "unknown status", "field", "status", "value", v)
		}
	}
	if v := req.GetBillId(); v != "" {
		if err := checkUUID("bill_id", v); err != nil {
			return nil, err
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT `+opCols+` FROM billing_payment_operations o JOIN billing_bills b ON b.id = o.bill_id
		WHERE o.workspace_id = $1 AND (b.visibility = 'shared' OR b.owner_id = $2::uuid) AND o.status = ANY($3) AND ($4 = '' OR o.bill_id = NULLIF($4, '')::uuid)
		ORDER BY o.created_at DESC, o.id LIMIT 200`, a.WorkspaceID, a.UserID, statuses, req.GetBillId())
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	out := &billingv1.ListPaymentOperationsResponse{}
	for rows.Next() {
		o, err := scanOp(rows)
		if err != nil {
			return nil, wrapDB(err)
		}
		out.Operations = append(out.Operations, o.proto())
	}
	return out, wrapDB(rows.Err())
}

// StaleOperation is a payment operation that needs a person: what the notification to its creator talks about.
type StaleOperation struct {
	WorkspaceID, BillID, PaymentID, OperationID, CreatedBy string
}

// MarkStaleOperations moves the operations that stayed PENDING for longer than StaleOperationAfter without a Finance
// event to RECONCILIATION_REQUIRED (the UI shows them; the user retries with the same key). The reservation stays. It
// returns the operations it moved.
func (s *Store) MarkStaleOperations(ctx context.Context) ([]StaleOperation, error) {
	var items []StaleOperation
	err := s.tx(ctx, func(tx pgx.Tx) error {
		items = nil
		rows, err := tx.Query(ctx, `UPDATE billing_payment_operations SET status = 'RECONCILIATION_REQUIRED', updated_at = now()
			WHERE status = 'PENDING' AND account_id IS NOT NULL AND updated_at < now() - make_interval(secs => $1)
			RETURNING workspace_id::text, bill_id::text, payment_id::text, id::text, created_by::text`, StaleOperationAfter.Seconds())
		if err != nil {
			return err
		}
		for rows.Next() {
			var it StaleOperation
			if err := rows.Scan(&it.WorkspaceID, &it.BillID, &it.PaymentID, &it.OperationID, &it.CreatedBy); err != nil {
				rows.Close()
				return err
			}
			items = append(items, it)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, it := range items {
			if err := audit(ctx, tx, it.WorkspaceID, "", it.BillID, "", ActionOperationReconcile, map[string]any{"payment_id": it.PaymentID}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// isConflict reports the error of a write that met the same row another write just made.
func isConflict(err error) bool {
	var ae *apperror.Error
	return errors.As(err, &ae) && ae.Reason == ReasonConflict
}
