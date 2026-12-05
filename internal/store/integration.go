package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/currency"
	integrationv1 "github.com/huponx/protogen/go/integration/v1"
	"github.com/jackc/pgx/v5"
)

// SourceIntegration is billing_bills.source of a bill imported from the integration service.
const SourceIntegration = "integration"

// ErrBadInvoice marks an integration record that cannot become a bill (the poll skips it and moves on).
var ErrBadInvoice = errors.New("invalid invoice record")

// ---- the cursor of the integration change log ----

// IntegrationCursor is the id of the last integration change applied.
func (s *Store) IntegrationCursor(ctx context.Context) (int64, error) {
	var n int64
	err := s.pool.QueryRow(ctx, `SELECT last_id FROM billing_integration_cursor WHERE id`).Scan(&n)
	return n, wrapDB(err)
}

// SetIntegrationCursor records the last change applied (it may go back: a reset integration database restarts its ids).
func (s *Store) SetIntegrationCursor(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, `UPDATE billing_integration_cursor SET last_id = $1, updated_at = now() WHERE id`, id)
	return wrapDB(err)
}

// ---- the import of an invoice ----

// Invoice is an `invoice` record of the integration service, parsed and validated.
type Invoice struct {
	ConnectionID, WorkspaceID, OwnerID, ExternalID string
	Name, Currency, IssuedOn, DueOn, Period        string
	AmountMinor                                    int64
	Paid                                           bool
	PaidOn                                         string // YYYY-MM-DD the provider says it was paid ("" = unknown or not a date)
	URL                                            string
	ProviderName                                   string // the provider the record comes from ("" = unknown)
	// Items are the lines of the invoice; empty when the provider sent none or they do not add up to the amount.
	Items []itemRow
	// the bill consumer settings of the connection
	Direction, Visibility, AssigneeID, CategoryID, AccountID string
}

// ImportResult says what an import did.
type ImportResult struct {
	WorkspaceID string
	BillID      string
	Created     bool
	Updated     bool
}

// Changed reports whether anything was written (the devices must read again).
func (r ImportResult) Changed() bool { return r.Created || r.Updated }

type invoicePayload struct {
	ExternalKey string          `json:"externalKey"`
	Name        string          `json:"name"`
	Period      string          `json:"period"`
	AmountMinor json.RawMessage `json:"amountMinor"`
	Currency    string          `json:"currency"`
	IssuedOn    string          `json:"issuedOn"`
	DueOn       string          `json:"dueOn"`
	Paid        bool            `json:"paid"`
	PaidOn      string          `json:"paidOn"`
	URL         string          `json:"url"`
	Settings    struct {
		Direction         string `json:"direction"`
		Visibility        string `json:"visibility"`
		AssigneeID        string `json:"assigneeId"`
		FinanceCategoryID string `json:"financeCategoryId"`
		FinanceAccountID  string `json:"financeAccountId"`
	} `json:"_settings"`
	// Provider is added by the integration service: the provider the record comes from.
	Provider struct {
		Name string `json:"name"`
	} `json:"_provider"`
	Items []invoiceLine `json:"items"`
}

func badInvoice(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrBadInvoice, fmt.Sprintf(format, args...))
}

func isoDate(v string) (string, bool) {
	v = trim(v)
	if len(v) > 10 {
		v = v[:10] // an RFC 3339 timestamp: the date part
	}
	t, err := parseDate("date", v)
	if err != nil {
		return "", false
	}
	return fmtDate(t), true
}

// ParseInvoice reads the record of an invoice. Settings that are missing or wrong fall back to the defaults (payable,
// shared, assigned to the owner, no category); a record that has no usable amount, currency, name or due date is bad.
func ParseInvoice(ch *integrationv1.Change, rec *integrationv1.Record) (Invoice, error) {
	var p invoicePayload
	dec := json.NewDecoder(strings.NewReader(rec.GetPayloadJson()))
	if err := dec.Decode(&p); err != nil {
		return Invoice{}, badInvoice("payload is not JSON: %v", err)
	}
	inv := Invoice{ConnectionID: rec.GetConnectionId(), WorkspaceID: ch.GetWorkspaceId(), OwnerID: ch.GetOwnerId(), Paid: p.Paid, URL: trim(p.URL), Period: trim(p.Period)}
	if inv.ConnectionID == "" {
		inv.ConnectionID = ch.GetConnectionId()
	}
	if inv.WorkspaceID == "" {
		inv.WorkspaceID = rec.GetWorkspaceId()
	}
	for f, v := range map[string]string{"connection_id": inv.ConnectionID, "workspace_id": inv.WorkspaceID, "owner_id": inv.OwnerID} {
		if checkUUID(f, v) != nil {
			return Invoice{}, badInvoice("%s is not a uuid", f)
		}
	}
	inv.ExternalID = trim(p.ExternalKey)
	if inv.ExternalID == "" {
		inv.ExternalID = trim(rec.GetExternalKey())
	}
	if inv.ExternalID == "" {
		return Invoice{}, badInvoice("no externalKey")
	}
	inv.Name = trim(p.Name)
	if inv.Name == "" {
		inv.Name = inv.ExternalID
	}
	if utf8.RuneCountInString(inv.Name) > 200 {
		inv.Name = string([]rune(inv.Name)[:200])
	}
	raw := bytes.Trim(bytes.TrimSpace(p.AmountMinor), `"`)
	amount, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil {
		f, ferr := strconv.ParseFloat(string(raw), 64) // 12000.0
		if ferr != nil || f != float64(int64(f)) {
			return Invoice{}, badInvoice("amountMinor is not an integer")
		}
		amount = int64(f)
	}
	if amount <= 0 {
		return Invoice{}, badInvoice("amountMinor must be above zero")
	}
	inv.AmountMinor = amount
	inv.Currency = strings.ToUpper(trim(p.Currency))
	if !currency.Known(inv.Currency) {
		return Invoice{}, badInvoice("unknown currency %q", p.Currency)
	}
	var ok bool
	if inv.DueOn, ok = isoDate(p.DueOn); !ok {
		return Invoice{}, badInvoice("dueOn is not a date")
	}
	if inv.IssuedOn, ok = isoDate(p.IssuedOn); !ok {
		inv.IssuedOn = inv.DueOn
	}
	if d, ok := isoDate(p.PaidOn); ok {
		inv.PaidOn = d
	}
	inv.Direction = DirectionPayable
	if p.Settings.Direction == DirectionReceivable {
		inv.Direction = DirectionReceivable
	}
	inv.Visibility = VisibilityShared
	if p.Settings.Visibility == VisibilityPersonal {
		inv.Visibility = VisibilityPersonal
	}
	inv.AssigneeID = inv.OwnerID
	if checkUUID("assignee", p.Settings.AssigneeID) == nil && p.Settings.AssigneeID != "" && inv.Visibility == VisibilityShared {
		inv.AssigneeID = p.Settings.AssigneeID
	}
	if p.Settings.FinanceCategoryID != "" && checkUUID("category", p.Settings.FinanceCategoryID) == nil {
		inv.CategoryID = p.Settings.FinanceCategoryID
	}
	if p.Settings.FinanceAccountID != "" && checkUUID("account", p.Settings.FinanceAccountID) == nil {
		inv.AccountID = p.Settings.FinanceAccountID
	}
	inv.ProviderName = trim(p.Provider.Name)
	inv.Items = invoiceItems(p.Items, inv.AmountMinor)
	return inv, nil
}

// ApplyIntegration imports the invoice (nil: nothing to import, a change that is skipped) and moves the integration
// cursor to cursorID in ONE transaction, so a crash never leaves an applied change behind the cursor or a cursor ahead of
// a change that was not applied. Importing is idempotent: (connection_id, external_id) is unique.
func (s *Store) ApplyIntegration(ctx context.Context, inv *Invoice, cursorID int64) (ImportResult, error) {
	var res ImportResult
	err := s.tx(ctx, func(tx pgx.Tx) error {
		if inv != nil {
			r, err := s.importInvoice(ctx, tx, *inv)
			if err != nil {
				return err
			}
			res = r
		}
		_, err := tx.Exec(ctx, `UPDATE billing_integration_cursor SET last_id = $1, updated_at = now() WHERE id`, cursorID)
		return err
	})
	return res, err
}

const providerPaidNote = "The provider marked this bill as paid."

func (s *Store) importInvoice(ctx context.Context, tx pgx.Tx, inv Invoice) (ImportResult, error) {
	res := ImportResult{WorkspaceID: inv.WorkspaceID}
	assignee := inv.AssigneeID
	if assignee != inv.OwnerID {
		if ok, err := isMember(ctx, tx, inv.WorkspaceID, assignee); err != nil {
			return res, err
		} else if !ok {
			assignee = inv.OwnerID
		}
	}
	note := ""
	if inv.Paid {
		note = providerPaidNote
	}
	var id string
	err := tx.QueryRow(ctx, `INSERT INTO billing_bills (workspace_id, direction, name, note, finance_category_id, counterparty, visibility, owner_id, assignee_id,
			currency, expected_minor, amount_minor, issued_on, due_on, created_by, source, connection_id, external_id, provider_paid, source_label, default_account_id)
		VALUES ($1, $2, $3, $4, $5::uuid, '', $6, $7::uuid, $8::uuid, $9, $10, $10, $11::date, $12::date, $7::uuid, 'integration', $13::uuid, $14, $15, left($16, 100), $17::uuid)
		ON CONFLICT (connection_id, external_id) WHERE connection_id IS NOT NULL DO NOTHING RETURNING id::text`,
		inv.WorkspaceID, inv.Direction, inv.Name, note, nz(inv.CategoryID), inv.Visibility, inv.OwnerID, assignee,
		inv.Currency, inv.AmountMinor, inv.IssuedOn, inv.DueOn, inv.ConnectionID, inv.ExternalID, inv.Paid, inv.ProviderName, nz(inv.AccountID)).Scan(&id)
	if err == nil {
		res.BillID, res.Created = id, true
		if len(inv.Items) > 0 {
			if err := insertItems(ctx, tx, billItems, inv.WorkspaceID, id, inv.Items); err != nil {
				return res, err
			}
		}
		detail := map[string]any{"created": true, "amount_minor": inv.AmountMinor, "currency": inv.Currency, "connection_id": inv.ConnectionID, "external_id": inv.ExternalID}
		if inv.Paid {
			paid, err := autoPay(ctx, s, tx, inv, id, inv.AmountMinor)
			if err != nil {
				return res, err
			}
			if paid {
				detail["auto_paid"] = true
			}
		}
		return res, audit(ctx, tx, inv.WorkspaceID, inv.OwnerID, id, "", ActionBillImported, detail)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return res, err
	}
	// already imported: lock it and refresh what the provider owns, unless somebody made it theirs
	var (
		name, curNote, issued, due, lifecycle, currencyCode string
		amount                                              int64
		edited, provPaid, hasMoney                          bool
	)
	if err := tx.QueryRow(ctx, `SELECT b.id::text, b.name, b.note, b.issued_on::text, b.due_on::text, b.lifecycle, b.currency, b.amount_minor, b.user_edited, b.provider_paid,
			b.paid_minor > 0 OR EXISTS (SELECT 1 FROM billing_payments p WHERE p.bill_id = b.id)
			OR EXISTS (SELECT 1 FROM billing_payment_operations o WHERE o.bill_id = b.id AND o.status IN `+openOps+`)
			OR EXISTS (SELECT 1 FROM billing_adjustments a WHERE a.bill_id = b.id)
		FROM billing_bills b WHERE b.connection_id = $1::uuid AND b.external_id = $2 FOR UPDATE OF b`, inv.ConnectionID, inv.ExternalID).
		Scan(&id, &name, &curNote, &issued, &due, &lifecycle, &currencyCode, &amount, &edited, &provPaid, &hasMoney); err != nil {
		return res, err
	}
	res.BillID = id
	// the label of a bill imported before the provider name travelled with the record (no version change: nothing the user sees moved)
	if inv.ProviderName != "" {
		if _, err := tx.Exec(ctx, `UPDATE billing_bills SET source_label = left($2, 100) WHERE id = $1::uuid AND source_label <> left($2, 100)`, id, inv.ProviderName); err != nil {
			return res, err
		}
	}
	changes := map[string]any{}
	if !edited && !hasMoney && lifecycle == "active" && (name != inv.Name || amount != inv.AmountMinor || issued != inv.IssuedOn || due != inv.DueOn || currencyCode != inv.Currency) {
		if _, err := tx.Exec(ctx, `UPDATE billing_bills SET name = $2, amount_minor = $3, expected_minor = $3, issued_on = $4::date, due_on = $5::date, currency = $6,
				version = version + 1, updated_at = now() WHERE id = $1::uuid`, id, inv.Name, inv.AmountMinor, inv.IssuedOn, inv.DueOn, inv.Currency); err != nil {
			return res, err
		}
		changes["old_amount_minor"], changes["amount_minor"], changes["due_on"] = amount, inv.AmountMinor, inv.DueOn
		amount = inv.AmountMinor
	}
	// the lines of an untouched bill follow the provider (their total is the amount, checked when the record was read)
	if len(inv.Items) > 0 && !edited && !hasMoney && lifecycle == "active" && amount == inv.AmountMinor {
		cur, err := listItems(ctx, tx, billItems, id)
		if err != nil {
			return res, err
		}
		if !sameItems(cur, inv.Items) {
			if err := deleteItems(ctx, tx, billItems, id); err != nil {
				return res, err
			}
			if err := insertItems(ctx, tx, billItems, inv.WorkspaceID, id, inv.Items); err != nil {
				return res, err
			}
			if _, err := tx.Exec(ctx, `UPDATE billing_bills SET version = version + 1, updated_at = now() WHERE id = $1::uuid`, id); err != nil {
				return res, err
			}
			changes["items_updated"] = len(inv.Items)
		}
	}
	if inv.Paid && !provPaid {
		newNote := trim(curNote + "\n" + providerPaidNote)
		if utf8.RuneCountInString(newNote) > 1000 {
			newNote = curNote
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_bills SET provider_paid = true, note = $2, version = version + 1, updated_at = now() WHERE id = $1::uuid`, id, newNote); err != nil {
			return res, err
		}
		changes["provider_paid"] = true
	}
	// the provider says paid and nobody touched the bill: settle it with a payment (never twice, never after the user voided it)
	if inv.Paid && !edited && !hasMoney && lifecycle == "active" {
		paid, err := autoPay(ctx, s, tx, inv, id, amount)
		if err != nil {
			return res, err
		}
		if paid {
			changes["auto_paid"] = true
		}
	}
	// the provider's date of the payment arrived after the payment was made (or changed): the payment it made follows it
	if inv.Paid {
		on, err := correctProviderPaidOn(ctx, s, tx, inv, id)
		if err != nil {
			return res, err
		}
		if on != "" {
			changes["paid_on_corrected"] = on
		}
	}
	if len(changes) == 0 {
		return res, nil
	}
	res.Updated = true
	changes["created"] = false
	return res, audit(ctx, tx, inv.WorkspaceID, inv.OwnerID, id, "", ActionBillImported, changes)
}

// MethodProvider is the method of a payment the importer recorded because the provider said the invoice was paid.
const MethodProvider = "provider"

// autoPay records the payment of an imported invoice the provider reports as paid, inside the transaction of the import
// and with the bill already locked. It is the payment without an account of RecordPayment (an operation that completes at
// once, the payment row, paid_minor by SUM, the payment.recorded audit), made by the owner of the connection: no Finance
// transaction. The caller has checked that the bill is active, not edited and has no money, operation or adjustment; here
// a payment of method 'provider' that exists (valid or voided by the user) means it was handled and nothing is recorded.
// The operation key is derived from the connection and the external id, so a replay can never insert a second one.
func autoPay(ctx context.Context, s *Store, tx pgx.Tx, inv Invoice, billID string, amount int64) (bool, error) {
	if amount <= 0 {
		return false, nil
	}
	var handled bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing_payments WHERE bill_id = $1::uuid AND method = $2)
		OR EXISTS (SELECT 1 FROM billing_payment_operations WHERE bill_id = $1::uuid AND method = $2)`, billID, MethodProvider).Scan(&handled); err != nil {
		return false, err
	}
	if handled {
		return false, nil
	}
	today, err := s.todayOf(ctx, tx, inv.WorkspaceID)
	if err != nil {
		return false, err
	}
	paidOn := fmtDate(today)
	if inv.PaidOn != "" {
		if d, err := parseDate("paid_on", inv.PaidOn); err == nil && !d.After(today) {
			paidOn = fmtDate(d)
		}
	}
	ref := inv.ExternalID
	if utf8.RuneCountInString(ref) > 200 {
		ref = string([]rune(ref)[:200])
	}
	opID, payID := uuid.NewString(), uuid.NewString()
	key := uuid.NewSHA1(payNamespace, []byte("integration-paid:"+inv.ConnectionID+":"+inv.ExternalID)).String()
	finKey := uuid.NewSHA1(payNamespace, []byte(opID)).String()
	if _, err := tx.Exec(ctx, `INSERT INTO billing_payment_operations (id, workspace_id, bill_id, payment_id, amount_minor, paid_on, method, reference,
			idempotency_key, finance_idempotency_key, status, created_by)
		VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5, $6::date, $7, $8, $9::uuid, $10::uuid, 'PENDING', $11::uuid)`,
		opID, inv.WorkspaceID, billID, payID, amount, paidOn, MethodProvider, ref, key, finKey, inv.OwnerID); err != nil {
		return false, err
	}
	return true, completeOperation(ctx, tx, opID, "")
}

// correctProviderPaidOn moves the date of the payment the importer made (method 'provider', still valid) to the date the
// provider reports (never later than today). The first import may have had no date and used the day of the import; a
// payment a person recorded, or one they voided, is not touched. It returns the new date, or "" when nothing moved.
func correctProviderPaidOn(ctx context.Context, s *Store, tx pgx.Tx, inv Invoice, billID string) (string, error) {
	if inv.PaidOn == "" {
		return "", nil
	}
	d, err := parseDate("paid_on", inv.PaidOn)
	if err != nil {
		return "", nil
	}
	today, err := s.todayOf(ctx, tx, inv.WorkspaceID)
	if err != nil {
		return "", err
	}
	if d.After(today) {
		d = today
	}
	on := fmtDate(d)
	tag, err := tx.Exec(ctx, `UPDATE billing_payments SET paid_on = $2::date, updated_at = now()
		WHERE bill_id = $1::uuid AND method = $3 AND state = 'valid' AND paid_on <> $2::date`, billID, on, MethodProvider)
	if err != nil || tag.RowsAffected() == 0 {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE billing_payment_operations SET paid_on = $2::date, updated_at = now() WHERE bill_id = $1::uuid AND method = $3`, billID, on, MethodProvider); err != nil {
		return "", err
	}
	return on, nil
}

// invoiceLine is a line of the invoice as the integration service sends it.
type invoiceLine struct {
	Name            string          `json:"name"`
	UnitAmountMinor json.RawMessage `json:"unitAmountMinor"`
	Quantity        json.RawMessage `json:"quantity"`
}

// rawInt reads a whole number sent as a number or a string ("12000", 12000, 12000.0).
func rawInt(raw json.RawMessage) (int64, bool) {
	r := string(bytes.Trim(bytes.TrimSpace(raw), `"`))
	if r == "" || r == "null" {
		return 0, false
	}
	if n, err := strconv.ParseInt(r, 10, 64); err == nil {
		return n, true
	}
	f, err := strconv.ParseFloat(r, 64)
	if err != nil || f != float64(int64(f)) {
		return 0, false
	}
	return int64(f), true
}

// invoiceItems turns the lines of the record into items. The lines are an aid, never a reason to refuse the invoice: when
// one is not usable (no name, a unit that is not above zero, a quantity out of 1..1000), when there are more than a bill
// holds, or when they do not add up to the amount of the invoice, none is kept and the bill has the single amount.
func invoiceItems(in []invoiceLine, amount int64) []itemRow {
	if len(in) == 0 || len(in) > MaxItems {
		return nil
	}
	out := make([]itemRow, 0, len(in))
	var total int64
	for _, l := range in {
		name := trim(l.Name)
		if utf8.RuneCountInString(name) > 200 {
			name = string([]rune(name)[:200])
		}
		unit, ok := rawInt(l.UnitAmountMinor)
		qty := int64(1)
		if q := bytes.TrimSpace(l.Quantity); len(q) > 0 && string(q) != "null" {
			n, okq := rawInt(q)
			if !okq {
				return nil
			}
			qty = n
		}
		if name == "" || !ok || unit <= 0 || qty < 1 || qty > 1000 || unit > math.MaxInt64/qty {
			return nil
		}
		line := unit * qty
		if total > math.MaxInt64-line {
			return nil
		}
		total += line
		out = append(out, itemRow{Name: name, Unit: unit, Quantity: int32(qty), Amount: line})
	}
	if total != amount {
		return nil
	}
	return out
}
