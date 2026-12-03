package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/huponx/billing/internal/status"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/currency"
	"github.com/huponx/gocommon/pagination"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
)

const (
	DirectionPayable    = "payable"
	DirectionReceivable = "receivable"
	VisibilityShared    = "shared"
	VisibilityPersonal  = "personal"
)

// ---- categories ----

// checkCategory validates a Finance category for a bill or a template: it exists, is not archived, has the kind of the
// direction (expense for what is payable, income for what is receivable) and is not protected (transfer fee, loan
// interest...: the server of Finance needs those). It asks Finance as the user of the request. An empty id is no category.
func (s *Store) checkCategory(ctx context.Context, workspaceID, direction, id string) error {
	if id == "" {
		return nil
	}
	if err := checkUUID("finance_category_id", id); err != nil {
		return err
	}
	if s.fin == nil {
		return apperror.Unavailable("finance is not configured").WithReason(ReasonFinanceUnavailable)
	}
	cats, err := s.fin.ListCategories(ctx, workspaceID, true)
	if err != nil {
		return financeErr(err)
	}
	for _, c := range cats {
		if c.GetId() != id {
			continue
		}
		want := financev1.CategoryKind_CATEGORY_KIND_EXPENSE
		if direction == DirectionReceivable {
			want = financev1.CategoryKind_CATEGORY_KIND_INCOME
		}
		switch {
		case c.GetKind() != want:
			return invalidR(ReasonCategoryKind, "the category is not of the right kind for this bill", "direction", direction)
		case c.GetProtected():
			return precond(ReasonCategoryProtected, "the category is reserved by Finance")
		case c.GetArchived():
			return precond(ReasonCategoryArchived, "the category is archived")
		}
		return nil
	}
	return invalidR(ReasonCategoryNotFound, "the category does not exist")
}

// financeErr turns an error of Finance into the error a client sees: a definite refusal keeps its code and reason (the
// reason of Finance goes in the params), an unknown outcome is "finance unavailable".
func financeErr(err error) error {
	return financeFail(err)
}

// ---- reading ----

// billFor is the message of a bill as the caller sees it now.
func (s *Store) billFor(ctx context.Context, a Actor, id string) (*billingv1.Bill, error) {
	b, err := loadBill(ctx, s.pool, a, id, false)
	if err != nil {
		return nil, err
	}
	today, err := s.todayOf(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	out := b.proto(a, fmtDate(today))
	items, err := listItems(ctx, s.pool, billItems, b.ID)
	if err != nil {
		return nil, wrapDB(err)
	}
	out.Items, out.ItemCount = itemsProto(items), int32(len(items))
	return out, nil
}

// fillItemCounts sets item_count on the bills of a list (the items themselves are for one bill only).
func fillItemCounts(ctx context.Context, q querier, bills []*billingv1.Bill) error {
	ids := make([]string, len(bills))
	for i, b := range bills {
		ids[i] = b.Id
	}
	counts, err := itemCounts(ctx, q, ids)
	if err != nil {
		return wrapDB(err)
	}
	for _, b := range bills {
		b.ItemCount = counts[b.Id]
	}
	return nil
}

// GetBill returns a bill with its payments, adjustments and operations.
func (s *Store) GetBill(ctx context.Context, a Actor, req *billingv1.GetBillRequest) (*billingv1.GetBillResponse, error) {
	bill, err := s.billFor(ctx, a, req.GetBillId())
	if err != nil {
		return nil, err
	}
	pays, err := listPayments(ctx, s.pool, bill.Id)
	if err != nil {
		return nil, wrapDB(err)
	}
	adjs, err := listAdjustments(ctx, s.pool, bill.Id)
	if err != nil {
		return nil, wrapDB(err)
	}
	ops, err := listOperations(ctx, s.pool, bill.Id)
	if err != nil {
		return nil, wrapDB(err)
	}
	return &billingv1.GetBillResponse{Bill: bill, Payments: pays, Adjustments: adjs, Operations: ops}, nil
}

// ListBills lists the bills the caller may see, filtered by tab, search, category, member, month, direction and template.
func (s *Store) ListBills(ctx context.Context, a Actor, req *billingv1.ListBillsRequest) (*billingv1.ListBillsResponse, error) {
	size, err := pagination.Size(req.GetPageSize())
	if err != nil {
		return nil, err
	}
	parts, err := pagination.Decode(req.GetPageToken(), 1)
	if err != nil {
		return nil, err
	}
	offset := 0
	if parts[0] != "" {
		if offset, err = strconv.Atoi(parts[0]); err != nil || offset < 0 {
			return nil, apperror.InvalidArgument("invalid page_token").WithReason(ReasonInvalidPageToken)
		}
	}
	today, err := s.todayOf(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	args := []any{a.WorkspaceID, a.UserID, fmtDate(today)}
	where := []string{`b.workspace_id = $1`, `(b.visibility = 'shared' OR b.owner_id = $2::uuid)`, `$3::date IS NOT NULL`}
	add := func(cond string, v any) {
		args = append(args, v)
		where = append(where, strings.ReplaceAll(cond, "?", fmt.Sprintf("$%d", len(args))))
	}
	cond, err := status.Condition(req.GetTab(), "b", "$3")
	if err != nil {
		return nil, invalidR(ReasonInvalidFilter, "unknown tab", "field", "tab", "value", req.GetTab())
	}
	if cond != "" {
		where = append(where, cond)
	}
	if q := trim(req.GetQuery()); q != "" {
		esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
		add(`(b.name ILIKE ? OR b.counterparty ILIKE ?)`, "%"+esc+"%")
	}
	if v := req.GetFinanceCategoryId(); v != "" {
		if err := checkUUID("finance_category_id", v); err != nil {
			return nil, err
		}
		add(`b.finance_category_id = ?::uuid`, v)
	}
	if v := req.GetMemberId(); v != "" {
		if err := checkUUID("member_id", v); err != nil {
			return nil, err
		}
		add(`(b.owner_id = ?::uuid OR b.assignee_id = ?::uuid)`, v)
	}
	if v := req.GetTemplateId(); v != "" {
		if err := checkUUID("template_id", v); err != nil {
			return nil, err
		}
		add(`b.template_id = ?::uuid`, v)
	}
	switch d := req.GetDirection(); d {
	case "":
	case DirectionPayable, DirectionReceivable:
		add(`b.direction = ?`, d)
	default:
		return nil, invalidR(ReasonInvalidFilter, "unknown direction", "field", "direction", "value", d)
	}
	if m := req.GetMonth(); m != "" {
		from, to, err := monthBounds(m)
		if err != nil {
			return nil, err
		}
		add(`b.due_on >= ?::date`, fmtDate(from))
		add(`b.due_on < ?::date`, fmtDate(to))
	}
	dir, opp := "ASC", "DESC"
	if req.GetDescending() == 1 {
		dir, opp = "DESC", "ASC"
	}
	var order string
	switch req.GetSort() {
	case "", "due_on":
		// what still has to be paid comes first (a settled, skipped or cancelled bill goes after it). The unpaid ones follow
		// `dir` by due date (by default the oldest on top); the done ones the opposite, by the date they were paid (by
		// default the latest on top: what was settled last is what you look for; a bill without a payment, skipped or
		// cancelled, uses its due date), so the toggle turns both around together
		order = unpaidFirst + ", " +
			"(CASE WHEN " + unpaidCond + " THEN b.due_on END) " + dir + ", (CASE WHEN " + unpaidCond + " THEN b.created_at END) " + dir + ", " +
			"(CASE WHEN NOT " + unpaidCond + " THEN COALESCE(NULLIF(" + lastPaidOn + ", '')::date, b.due_on) END) " + opp + ", (CASE WHEN NOT " + unpaidCond + " THEN b.created_at END) " + opp + ", b.id " + dir
	case "amount":
		order = "b.amount_minor " + dir + ", b.due_on " + dir + ", b.id " + dir
	default:
		return nil, invalidR(ReasonInvalidFilter, "unknown sort", "field", "sort", "value", req.GetSort())
	}
	args = append(args, size+1, offset)
	rows, err := s.pool.Query(ctx, `SELECT `+billCols+` FROM billing_bills b WHERE `+strings.Join(where, " AND ")+
		fmt.Sprintf(` ORDER BY %s LIMIT $%d OFFSET $%d`, order, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	out := &billingv1.ListBillsResponse{}
	for rows.Next() {
		b, err := scanBill(rows)
		if err != nil {
			return nil, wrapDB(err)
		}
		if len(out.Bills) == size {
			out.NextPageToken = pagination.Encode(strconv.Itoa(offset + size))
			break
		}
		out.Bills = append(out.Bills, b.proto(a, fmtDate(today)))
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	rows.Close()
	if err := fillItemCounts(ctx, s.pool, out.Bills); err != nil {
		return nil, err
	}
	return out, nil
}

// unpaidCond is a bill that is active and not fully paid; unpaidFirst sorts those before all the others.
const unpaidCond = `(b.lifecycle = 'active' AND b.paid_minor < b.amount_minor)`
const unpaidFirst = `(CASE WHEN ` + unpaidCond + ` THEN 0 ELSE 1 END)`

// ---- creating and changing ----

func validDirection(d string) error {
	if d != DirectionPayable && d != DirectionReceivable {
		return fieldErr("direction", "payable or receivable")
	}
	return nil
}

func validCurrency(c string) error {
	if !currency.Known(c) {
		return invalidR(ReasonUnknownCurrency, "unknown currency", "currency", c)
	}
	return nil
}

// validText checks the free text of a bill or a template.
func validText(name, note, counterparty string) error {
	if err := maxLen("name", name, 200); err != nil {
		return err
	}
	if err := maxLen("note", note, 1000); err != nil {
		return err
	}
	return maxLen("counterparty", counterparty, 200)
}

// CreateBill creates a one-time bill.
func (s *Store) CreateBill(ctx context.Context, a Actor, req *billingv1.CreateBillRequest) (*billingv1.CreateBillResponse, error) {
	name, note, cp := trim(req.GetName()), trim(req.GetNote()), trim(req.GetCounterparty())
	if name == "" {
		return nil, fieldErr("name", "required")
	}
	if err := validText(name, note, cp); err != nil {
		return nil, err
	}
	if err := validDirection(req.GetDirection()); err != nil {
		return nil, err
	}
	cur := strings.ToUpper(trim(req.GetCurrency()))
	if err := validCurrency(cur); err != nil {
		return nil, err
	}
	amount := req.GetAmountMinor()
	items, err := s.validateItems(ctx, a.WorkspaceID, req.GetDirection(), req.GetItems())
	if err != nil {
		return nil, err
	}
	if len(items) > 0 {
		// with items the amount is their total: a client that sends one too must agree
		if total := itemTotal(items); amount != 0 && amount != total {
			return nil, invalidR(ReasonItemsTotalMismatch, "the amount is not the total of the items")
		} else {
			amount = total
		}
	}
	if amount <= 0 {
		return nil, fieldErr("amount_minor", "must be above zero")
	}
	vis := req.GetVisibility()
	if vis == "" {
		vis = VisibilityShared
	}
	if vis != VisibilityShared && vis != VisibilityPersonal {
		return nil, fieldErr("visibility", "shared or personal")
	}
	assignee := req.GetAssigneeId()
	if assignee == "" {
		assignee = a.UserID
	}
	if vis == VisibilityPersonal && assignee != a.UserID {
		return nil, fieldErr("assignee_id", "a personal bill is assigned to its owner")
	}
	today, err := s.todayOf(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	issued := today
	if v := req.GetIssuedOn(); v != "" {
		if issued, err = parseDate("issued_on", v); err != nil {
			return nil, err
		}
	}
	if req.GetDueOn() == "" {
		return nil, fieldErr("due_on", "required")
	}
	due, err := parseDate("due_on", req.GetDueOn())
	if err != nil {
		return nil, err
	}
	if err := s.checkCategory(ctx, a.WorkspaceID, req.GetDirection(), req.GetFinanceCategoryId()); err != nil {
		return nil, err
	}
	res, replayed, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "CreateBill", req, true, func(tx pgx.Tx) (Result, error) {
		if assignee != a.UserID {
			if err := requireMember(ctx, tx, a.WorkspaceID, assignee); err != nil {
				return nil, err
			}
		}
		var id string
		if err := tx.QueryRow(ctx, `INSERT INTO billing_bills (workspace_id, direction, name, note, finance_category_id, counterparty, visibility, owner_id, assignee_id,
				currency, expected_minor, amount_minor, issued_on, due_on, created_by)
			VALUES ($1, $2, $3, $4, $5::uuid, $6, $7, $8::uuid, $9::uuid, $10, $11, $11, $12::date, $13::date, $8::uuid) RETURNING id::text`,
			a.WorkspaceID, req.GetDirection(), name, note, nz(req.GetFinanceCategoryId()), cp, vis, a.UserID, assignee, cur, amount,
			fmtDate(issued), fmtDate(due)).Scan(&id); err != nil {
			return nil, err
		}
		if err := insertItems(ctx, tx, billItems, a.WorkspaceID, id, items); err != nil {
			return nil, err
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, id, "", ActionBillCreated, map[string]any{"amount_minor": amount, "currency": cur, "items": len(items)}); err != nil {
			return nil, err
		}
		return Result{"bill_id": id}, nil
	})
	if err != nil {
		return nil, err
	}
	bill, err := s.billFor(ctx, a, res["bill_id"])
	if err != nil {
		return nil, err
	}
	return &billingv1.CreateBillResponse{Bill: bill, Replayed: replayed}, nil
}

// UpdateBill changes the name, note, category, counterparty, assignee, dates and (by the owner) the visibility. Never
// the amount (that is an adjustment), the direction or the currency. An empty name, assignee, date or visibility means
// unchanged; the note, the counterparty and the category are replaced by what is sent.
func (s *Store) UpdateBill(ctx context.Context, a Actor, req *billingv1.UpdateBillRequest) (*billingv1.UpdateBillResponse, error) {
	pre, err := loadBill(ctx, s.pool, a, req.GetBillId(), false)
	if err != nil {
		return nil, err
	}
	if req.GetFinanceCategoryId() != pre.CategoryID {
		if err := s.checkCategory(ctx, a.WorkspaceID, pre.Direction, req.GetFinanceCategoryId()); err != nil {
			return nil, err
		}
	}
	res, _, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "UpdateBill", req, false, func(tx pgx.Tx) (Result, error) {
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
		if b.Lifecycle == status.LifecycleCancelled {
			return nil, requireActive(b)
		}
		name, note, cp := b.Name, trim(req.GetNote()), trim(req.GetCounterparty())
		if v := trim(req.GetName()); v != "" {
			name = v
		}
		if err := validText(name, note, cp); err != nil {
			return nil, err
		}
		issued, due := b.IssuedOn, b.DueOn
		if v := req.GetIssuedOn(); v != "" {
			if _, err := parseDate("issued_on", v); err != nil {
				return nil, err
			}
			issued = v
		}
		if v := req.GetDueOn(); v != "" {
			if _, err := parseDate("due_on", v); err != nil {
				return nil, err
			}
			due = v
		}
		vis, assignee := b.Visibility, b.AssigneeID
		if v := req.GetAssigneeId(); v != "" {
			assignee = v
		}
		if v := req.GetVisibility(); v != "" && v != b.Visibility {
			if v != VisibilityShared && v != VisibilityPersonal {
				return nil, fieldErr("visibility", "shared or personal")
			}
			if b.OwnerID != a.UserID {
				return nil, denied(ReasonOwnerOnly, "only the owner changes the visibility")
			}
			if v == VisibilityPersonal {
				var others bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing_payments WHERE bill_id = $1::uuid AND created_by <> $2::uuid)`, b.ID, b.OwnerID).Scan(&others); err != nil {
					return nil, err
				}
				if others {
					return nil, precond(ReasonVisibilityChange, "someone else recorded a payment on it", "why", "payments_by_others")
				}
				assignee = b.OwnerID
			}
			vis = v
		}
		if vis == VisibilityPersonal && assignee != b.OwnerID {
			return nil, fieldErr("assignee_id", "a personal bill is assigned to its owner")
		}
		if assignee != b.AssigneeID {
			if err := requireMember(ctx, tx, a.WorkspaceID, assignee); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_bills SET name = $2, note = $3, finance_category_id = $4::uuid, counterparty = $5, assignee_id = $6::uuid,
				issued_on = $7::date, due_on = $8::date, visibility = $9, user_edited = user_edited OR source = 'integration', version = version + 1, updated_at = now() WHERE id = $1::uuid`,
			b.ID, name, note, nz(req.GetFinanceCategoryId()), cp, assignee, issued, due, vis); err != nil {
			return nil, err
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, b.ID, "", ActionBillUpdated, map[string]any{"visibility": vis, "due_on": due}); err != nil {
			return nil, err
		}
		return Result{"bill_id": b.ID}, nil
	})
	if err != nil {
		return nil, err
	}
	bill, err := s.billFor(ctx, a, res["bill_id"])
	return &billingv1.UpdateBillResponse{Bill: bill}, err
}

// UpdateBillItems replaces the line items of a bill while no money has moved: no valid payment and no operation in flight.
// The items are part of the amount the bill started with, so the amount follows their total through a correction (the
// adjustments already on the bill stay): the new amount is the current one plus the change of the total. A bill that had
// no items takes them only when they total its amount or when nobody adjusted it (then the correction sets the amount).
func (s *Store) UpdateBillItems(ctx context.Context, a Actor, req *billingv1.UpdateBillItemsRequest) (*billingv1.UpdateBillItemsResponse, error) {
	pre, err := loadBill(ctx, s.pool, a, req.GetBillId(), false)
	if err != nil {
		return nil, err
	}
	if len(req.GetItems()) == 0 {
		return nil, fieldErr("items", "required")
	}
	items, err := s.validateItems(ctx, a.WorkspaceID, pre.Direction, req.GetItems())
	if err != nil {
		return nil, err
	}
	res, _, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "UpdateBillItems", req, false, func(tx pgx.Tx) (Result, error) {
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
		if err := noMoneyMoving(ctx, tx, b.ID); err != nil {
			return nil, err
		}
		old, err := listItems(ctx, tx, billItems, b.ID)
		if err != nil {
			return nil, err
		}
		total := itemTotal(items)
		newAmount := b.Amount + total - itemTotal(old)
		if len(old) == 0 {
			newAmount = total
			if total != b.Amount {
				var adjusted bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing_adjustments WHERE bill_id = $1::uuid)`, b.ID).Scan(&adjusted); err != nil {
					return nil, err
				}
				if adjusted {
					return nil, invalidR(ReasonItemsTotalMismatch, "the bill was adjusted: the items must total its amount")
				}
			}
		}
		if !sameItems(old, items) {
			if err := deleteItems(ctx, tx, billItems, b.ID); err != nil {
				return nil, err
			}
			if err := insertItems(ctx, tx, billItems, a.WorkspaceID, b.ID, items); err != nil {
				return nil, err
			}
		}
		if newAmount != b.Amount {
			if _, err := applyAdjustment(ctx, tx, a.WorkspaceID, b.ID, adjSpec{Type: AdjCorrection, NewAmount: newAmount, Origin: OriginUser, Reason: "items_changed", By: a.UserID}); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_bills SET user_edited = user_edited OR source = 'integration', version = version + 1, updated_at = now() WHERE id = $1::uuid`, b.ID); err != nil {
			return nil, err
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, b.ID, "", ActionBillItemsUpdated, map[string]any{"items": len(items), "old_amount_minor": b.Amount, "amount_minor": newAmount}); err != nil {
			return nil, err
		}
		return Result{"bill_id": b.ID}, nil
	})
	if err != nil {
		return nil, err
	}
	bill, err := s.billFor(ctx, a, res["bill_id"])
	return &billingv1.UpdateBillItemsResponse{Bill: bill}, err
}

// openOperation reports whether an operation of the bill is in flight.
func openOperation(ctx context.Context, q querier, billID string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing_payment_operations WHERE bill_id = $1::uuid AND status IN `+openOps+`)`, billID).Scan(&ok)
	return ok, err
}

func validPayment(ctx context.Context, q querier, billID string) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing_payments WHERE bill_id = $1::uuid AND state = 'valid')`, billID).Scan(&ok)
	return ok, err
}

// noMoneyMoving refuses a bill that has a valid payment or an operation in flight (skip and cancel need neither).
func noMoneyMoving(ctx context.Context, q querier, billID string) error {
	if ok, err := validPayment(ctx, q, billID); err != nil {
		return err
	} else if ok {
		return precond(ReasonBillHasPayments, "the bill has a valid payment: void it first")
	}
	if ok, err := openOperation(ctx, q, billID); err != nil {
		return err
	} else if ok {
		return precond(ReasonOperationInFlight, "a payment is still being recorded")
	}
	return nil
}

// SkipBill skips a period (or takes the skip back): no valid payment and no operation in flight.
func (s *Store) SkipBill(ctx context.Context, a Actor, req *billingv1.SkipBillRequest) (*billingv1.SkipBillResponse, error) {
	res, _, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "SkipBill", req, false, func(tx pgx.Tx) (Result, error) {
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
		to, action := status.LifecycleSkipped, ActionBillSkipped
		if req.GetUndo() {
			to, action = status.LifecycleActive, ActionBillUnskipped
			if b.Lifecycle != status.LifecycleSkipped {
				return nil, precond(ReasonBillNotActive, "the bill is not skipped", "lifecycle", b.Lifecycle)
			}
		} else {
			if err := requireActive(b); err != nil {
				return nil, err
			}
			if err := noMoneyMoving(ctx, tx, b.ID); err != nil {
				return nil, err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_bills SET lifecycle = $2, version = version + 1, updated_at = now() WHERE id = $1::uuid`, b.ID, to); err != nil {
			return nil, err
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, b.ID, "", action, nil); err != nil {
			return nil, err
		}
		return Result{"bill_id": b.ID}, nil
	})
	if err != nil {
		return nil, err
	}
	bill, err := s.billFor(ctx, a, res["bill_id"])
	return &billingv1.SkipBillResponse{Bill: bill}, err
}

// CancelBill cancels a bill for good: no valid payment may remain and no operation may be in flight.
func (s *Store) CancelBill(ctx context.Context, a Actor, req *billingv1.CancelBillRequest) (*billingv1.CancelBillResponse, error) {
	reason := trim(req.GetReason())
	if reason == "" {
		return nil, fieldErr("reason", "required")
	}
	if err := maxLen("reason", reason, 500); err != nil {
		return nil, err
	}
	res, _, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "CancelBill", req, false, func(tx pgx.Tx) (Result, error) {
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
		if err := requireActiveOrSkipped(b); err != nil {
			return nil, err
		}
		if err := noMoneyMoving(ctx, tx, b.ID); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_bills SET lifecycle = 'cancelled', cancel_reason = $2, version = version + 1, updated_at = now() WHERE id = $1::uuid`, b.ID, reason); err != nil {
			return nil, err
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, b.ID, "", ActionBillCancelled, map[string]any{"reason": reason}); err != nil {
			return nil, err
		}
		return Result{"bill_id": b.ID}, nil
	})
	if err != nil {
		return nil, err
	}
	bill, err := s.billFor(ctx, a, res["bill_id"])
	return &billingv1.CancelBillResponse{Bill: bill}, err
}

func requireActiveOrSkipped(b billRow) error {
	if b.Lifecycle == status.LifecycleCancelled {
		return precond(ReasonBillNotActive, "the bill is cancelled", "lifecycle", b.Lifecycle)
	}
	return nil
}

// TransferBillOwner hands a shared bill to another member: its owner or an admin of the workspace does.
func (s *Store) TransferBillOwner(ctx context.Context, a Actor, req *billingv1.TransferBillOwnerRequest) (*billingv1.TransferBillOwnerResponse, error) {
	res, _, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "TransferBillOwner", req, false, func(tx pgx.Tx) (Result, error) {
		b, err := loadBill(ctx, tx, a, req.GetBillId(), true)
		if err != nil {
			return nil, err
		}
		if b.Visibility == VisibilityPersonal {
			return nil, precond(ReasonPersonalNotTransferable, "a personal bill has no one to hand it to")
		}
		if b.OwnerID != a.UserID && !a.Manager() {
			return nil, denied(ReasonOwnerOnly, "only the owner or an admin hands the bill over")
		}
		if err := checkVersion(req.GetExpectedVersion(), b.Version); err != nil {
			return nil, err
		}
		if err := requireMember(ctx, tx, a.WorkspaceID, req.GetNewOwnerId()); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_bills SET owner_id = $2::uuid, version = version + 1, updated_at = now() WHERE id = $1::uuid`, b.ID, req.GetNewOwnerId()); err != nil {
			return nil, err
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, b.ID, "", ActionBillTransferred, map[string]any{"from": b.OwnerID, "to": req.GetNewOwnerId()}); err != nil {
			return nil, err
		}
		return Result{"bill_id": b.ID}, nil
	})
	if err != nil {
		return nil, err
	}
	bill, err := s.billFor(ctx, a, res["bill_id"])
	return &billingv1.TransferBillOwnerResponse{Bill: bill}, err
}

// CountOwnedBills is what a member still owns that must be handed over before leaving the workspace: shared bills that
// are neither settled nor skipped nor cancelled, and shared templates that are active or paused. Personal ones do not
// block (they cannot be given to anyone without showing them).
func (s *Store) CountOwnedBills(ctx context.Context, workspaceID, userID string) (*billingv1.CountOwnedBillsResponse, error) {
	if err := checkUUID("user_id", userID); err != nil {
		return nil, err
	}
	out := &billingv1.CountOwnedBillsResponse{}
	err := s.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM billing_bills WHERE workspace_id = $1 AND owner_id = $2::uuid AND visibility = 'shared' AND lifecycle = 'active' AND paid_minor < amount_minor),
		(SELECT count(*) FROM billing_templates WHERE workspace_id = $1 AND owner_id = $2::uuid AND visibility = 'shared' AND status IN ('active', 'paused'))`,
		workspaceID, userID).Scan(&out.SharedBills, &out.SharedTemplates)
	return out, wrapDB(err)
}
