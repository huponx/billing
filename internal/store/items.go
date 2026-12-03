package store

import (
	"context"
	"fmt"
	"math"
	"math/bits"
	"sort"

	billingv1 "github.com/huponx/protogen/go/billing/v1"
)

// MaxItems is how many line items a bill or a template holds: as many as Finance allows splits in a transaction.
const MaxItems = 20

// The two tables that hold items, by their parent.
const (
	billItems     = "billing_bill_items"
	templateItems = "billing_template_items"
)

// itemRow is a line item as validated and stored.
type itemRow struct {
	ID, Name, CategoryID string
	Unit, Amount         int64
	Quantity             int32
}

func (i itemRow) proto() *billingv1.LineItem {
	return &billingv1.LineItem{Id: i.ID, Name: i.Name, UnitAmountMinor: i.Unit, Quantity: i.Quantity, AmountMinor: i.Amount, FinanceCategoryId: i.CategoryID}
}

func itemsProto(rows []itemRow) []*billingv1.LineItem {
	if len(rows) == 0 {
		return nil
	}
	out := make([]*billingv1.LineItem, len(rows))
	for i, r := range rows {
		out[i] = r.proto()
	}
	return out
}

func itemTotal(items []itemRow) int64 {
	var n int64
	for _, i := range items {
		n += i.Amount
	}
	return n
}

// validateItems checks the items of a request and computes their amounts (unit x quantity, no overflow): a name, a unit
// above zero, a quantity of 1..1000 (0 means 1) and a category of the right kind for the direction. The total must fit
// an int64 too. It asks Finance about each category once.
func (s *Store) validateItems(ctx context.Context, workspaceID, direction string, in []*billingv1.LineItem) ([]itemRow, error) {
	if len(in) > MaxItems {
		return nil, invalidR(ReasonTooManyItems, fmt.Sprintf("at most %d items", MaxItems))
	}
	out := make([]itemRow, 0, len(in))
	checked := map[string]bool{}
	var total int64
	for _, it := range in {
		name := trim(it.GetName())
		if name == "" {
			return nil, invalidR(ReasonItemInvalid, "item name: required", "field", "name", "rule", "required")
		}
		if len([]rune(name)) > 200 {
			return nil, invalidR(ReasonItemInvalid, "item name: too long", "field", "name", "rule", "at most 200 characters")
		}
		unit := it.GetUnitAmountMinor()
		if unit <= 0 {
			return nil, invalidR(ReasonItemInvalid, "item unit amount: must be above zero", "field", "unit_amount_minor", "rule", "must be above zero")
		}
		q := it.GetQuantity()
		if q == 0 {
			q = 1
		}
		if q < 1 || q > 1000 {
			return nil, invalidR(ReasonItemInvalid, "item quantity: 1 to 1000", "field", "quantity", "rule", "between 1 and 1000")
		}
		if unit > math.MaxInt64/int64(q) {
			return nil, invalidR(ReasonItemInvalid, "item amount: too large", "field", "unit_amount_minor", "rule", "too large")
		}
		amount := unit * int64(q)
		if total > math.MaxInt64-amount {
			return nil, invalidR(ReasonItemInvalid, "items total: too large", "field", "unit_amount_minor", "rule", "too large")
		}
		total += amount
		if cat := it.GetFinanceCategoryId(); cat != "" && !checked[cat] {
			if err := s.checkCategory(ctx, workspaceID, direction, cat); err != nil {
				return nil, err
			}
			checked[cat] = true
		}
		out = append(out, itemRow{Name: name, Unit: unit, Quantity: q, Amount: amount, CategoryID: it.GetFinanceCategoryId()})
	}
	return out, nil
}

// insertItems writes the items of a parent (a bill or a template) in their order.
func insertItems(ctx context.Context, q querier, table, workspaceID, parentID string, items []itemRow) error {
	col := "bill_id"
	if table == templateItems {
		col = "template_id"
	}
	for pos, it := range items {
		if _, err := q.Exec(ctx, `INSERT INTO `+table+` (`+col+`, workspace_id, position, name, unit_amount_minor, quantity, amount_minor, finance_category_id)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8::uuid)`, parentID, workspaceID, pos, it.Name, it.Unit, it.Quantity, it.Amount, nz(it.CategoryID)); err != nil {
			return err
		}
	}
	return nil
}

// deleteItems removes every item of a parent.
func deleteItems(ctx context.Context, q querier, table, parentID string) error {
	col := "bill_id"
	if table == templateItems {
		col = "template_id"
	}
	_, err := q.Exec(ctx, `DELETE FROM `+table+` WHERE `+col+` = $1::uuid`, parentID)
	return err
}

// listItems reads the items of a parent in their order.
func listItems(ctx context.Context, q querier, table, parentID string) ([]itemRow, error) {
	col := "bill_id"
	if table == templateItems {
		col = "template_id"
	}
	rows, err := q.Query(ctx, `SELECT id::text, name, unit_amount_minor, quantity, amount_minor, COALESCE(finance_category_id::text, '')
		FROM `+table+` WHERE `+col+` = $1::uuid ORDER BY position`, parentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []itemRow
	for rows.Next() {
		var i itemRow
		if err := rows.Scan(&i.ID, &i.Name, &i.Unit, &i.Quantity, &i.Amount, &i.CategoryID); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// itemCounts is how many items each of the bills has (a list shows the count, never the items).
func itemCounts(ctx context.Context, q querier, ids []string) (map[string]int32, error) {
	out := map[string]int32{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := q.Query(ctx, `SELECT bill_id::text, count(*) FROM billing_bill_items WHERE bill_id = ANY($1::uuid[]) GROUP BY 1`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int32
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// copyTemplateItems gives a generated bill the items of its template.
func copyTemplateItems(ctx context.Context, q querier, templateID, billID string) error {
	_, err := q.Exec(ctx, `INSERT INTO billing_bill_items (bill_id, workspace_id, position, name, unit_amount_minor, quantity, amount_minor, finance_category_id)
		SELECT $2::uuid, workspace_id, position, name, unit_amount_minor, quantity, amount_minor, finance_category_id
		FROM billing_template_items WHERE template_id = $1::uuid`, templateID, billID)
	return err
}

// sameItems reports whether two lists hold the same items in the same order (ids aside).
func sameItems(a, b []itemRow) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Unit != b[i].Unit || a[i].Quantity != b[i].Quantity || a[i].CategoryID != b[i].CategoryID {
			return false
		}
	}
	return true
}

// allocate splits total by weights with the largest-remainder method: the shares add up to total exactly, each is
// proportional to its weight, and the leftover units go to the largest fractions (ties to the earlier weight). A zero
// weight gets nothing. With no weight at all every share is zero.
func allocate(total int64, weights []int64) []int64 {
	out := make([]int64, len(weights))
	var sum int64
	for _, w := range weights {
		sum += w
	}
	if sum <= 0 || total <= 0 {
		return out
	}
	type frac struct {
		i   int
		rem int64
	}
	fr := make([]frac, 0, len(weights))
	var given int64
	for i, w := range weights {
		q, r := mulDiv(total, w, sum)
		out[i] = q
		given += q
		fr = append(fr, frac{i, r})
	}
	sort.SliceStable(fr, func(x, y int) bool { return fr[x].rem > fr[y].rem })
	for k := 0; given < total && k < len(fr); k++ {
		if weights[fr[k].i] > 0 {
			out[fr[k].i]++
			given++
		}
	}
	return out
}

// mulDiv is floor(a*b/c) and a*b mod c (so remainders over the same c compare directly), without overflowing a*b.
func mulDiv(a, b, c int64) (q, r int64) {
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	qq, rr := bits.Div64(hi, lo, uint64(c)) // hi < c always holds here: a <= c so a*b/c fits in 64 bits
	return int64(qq), int64(rr)
}
