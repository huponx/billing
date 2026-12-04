package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/huponx/gocommon/currency"
	"github.com/huponx/gocommon/recurrence"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
	"github.com/jackc/pgx/v5"
)

// The states of a template.
const (
	TemplateActive = "active"
	TemplatePaused = "paused"
	TemplateEnded  = "ended"
)

type tmplRow struct {
	ID, WorkspaceID, Direction, Name, Note, CategoryID, Counterparty string
	Visibility, OwnerID, AssigneeID, AccountID, Currency             string
	Amount                                                           int64
	DiscKind                                                         string
	DiscValue                                                        int64
	Unit                                                             string
	Every, DayOfWeek, DayOfMonth, Month                              int
	AnchorOn, StartOn, EndOn, Status, GeneratedThrough, ResumeFrom   string
	Version                                                          int64
	CreatedBy                                                        string
}

const tmplCols = `t.id::text, t.workspace_id::text, t.direction, t.name, t.note, COALESCE(t.finance_category_id::text, ''), t.counterparty, t.visibility,
	t.owner_id::text, t.assignee_id::text, COALESCE(t.default_account_id::text, ''), t.currency, t.amount_minor, COALESCE(t.default_discount_kind, ''),
	COALESCE(t.default_discount_value, 0), t.unit, t.every, COALESCE(t.day_of_week, 0), COALESCE(t.day_of_month, 0), COALESCE(t.month, 0),
	t.anchor_on::text, t.start_on::text, COALESCE(t.end_on::text, ''), t.status, COALESCE(t.generated_through::text, ''), COALESCE(t.resume_from::text, ''),
	t.version, t.created_by::text`

func scanTmpl(r pgx.Row) (tmplRow, error) {
	var t tmplRow
	err := r.Scan(&t.ID, &t.WorkspaceID, &t.Direction, &t.Name, &t.Note, &t.CategoryID, &t.Counterparty, &t.Visibility, &t.OwnerID, &t.AssigneeID,
		&t.AccountID, &t.Currency, &t.Amount, &t.DiscKind, &t.DiscValue, &t.Unit, &t.Every, &t.DayOfWeek, &t.DayOfMonth, &t.Month, &t.AnchorOn,
		&t.StartOn, &t.EndOn, &t.Status, &t.GeneratedThrough, &t.ResumeFrom, &t.Version, &t.CreatedBy)
	return t, err
}

func (t tmplRow) visibleTo(a Actor) bool {
	return t.Visibility == VisibilityShared || t.OwnerID == a.UserID
}

func (t tmplRow) writableBy(a Actor) bool {
	if t.Visibility == VisibilityPersonal {
		return t.OwnerID == a.UserID
	}
	return t.OwnerID == a.UserID || t.AssigneeID == a.UserID || a.Manager()
}

func (t tmplRow) rule() recurrence.Rule {
	r := recurrence.Rule{Unit: recurrence.Unit(t.Unit), Every: t.Every, DayOfWeek: t.DayOfWeek, DayOfMonth: t.DayOfMonth, Month: t.Month}
	r.AnchorOn, _ = time.Parse(dateLayout, t.AnchorOn)
	if t.EndOn != "" {
		r.EndOn, _ = time.Parse(dateLayout, t.EndOn)
	}
	return r
}

func (t tmplRow) proto(a Actor) *billingv1.Template {
	out := &billingv1.Template{
		Id: t.ID, Direction: t.Direction, Name: t.Name, FinanceCategoryId: t.CategoryID, Counterparty: t.Counterparty, Visibility: t.Visibility,
		OwnerId: t.OwnerID, AssigneeId: t.AssigneeID, DefaultAccountId: t.AccountID, Currency: t.Currency, AmountMinor: t.Amount,
		Recurrence: &billingv1.Recurrence{Unit: t.Unit, Every: int32(t.Every), DayOfWeek: int32(t.DayOfWeek), DayOfMonth: int32(t.DayOfMonth), Month: int32(t.Month), AnchorOn: t.AnchorOn},
		StartOn:    t.StartOn, EndOn: t.EndOn, Status: t.Status, GeneratedThrough: t.GeneratedThrough, ResumeFrom: t.ResumeFrom, Version: t.Version,
		Note: t.Note, CanWrite: t.writableBy(a),
	}
	if t.DiscKind != "" {
		out.DefaultDiscount = &billingv1.Discount{Kind: t.DiscKind, Value: t.DiscValue}
	}
	return out
}

func loadTemplate(ctx context.Context, q querier, a Actor, id string, lock bool) (tmplRow, error) {
	if checkUUID("template_id", id) != nil {
		return tmplRow{}, notFoundR(ReasonTemplateNotFound, "template not found")
	}
	sql := `SELECT ` + tmplCols + ` FROM billing_templates t WHERE t.id = $1::uuid AND t.workspace_id = $2`
	if lock {
		sql += ` FOR UPDATE OF t`
	}
	t, err := scanTmpl(q.QueryRow(ctx, sql, id, a.WorkspaceID))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !t.visibleTo(a)) {
		return t, notFoundR(ReasonTemplateNotFound, "template not found")
	}
	return t, err
}

func requireWriteT(a Actor, t tmplRow) error {
	if !t.writableBy(a) {
		return denied(ReasonNotAllowed, "you may not change this template", "what", "template")
	}
	return nil
}

// ruleOf builds and validates the rule of a request. Only the fields the unit uses are kept.
func ruleOf(r *billingv1.Recurrence) (recurrence.Rule, error) {
	if r == nil {
		return recurrence.Rule{}, fieldErr("recurrence", "required")
	}
	rule := recurrence.Rule{Unit: recurrence.Unit(r.GetUnit()), Every: int(r.GetEvery())}
	switch rule.Unit {
	case recurrence.Week:
		rule.DayOfWeek = int(r.GetDayOfWeek())
	case recurrence.Month:
		rule.DayOfMonth = int(r.GetDayOfMonth())
	case recurrence.Year:
		rule.DayOfMonth, rule.Month = int(r.GetDayOfMonth()), int(r.GetMonth())
	}
	if err := rule.Validate(); err != nil {
		return rule, invalidR(ReasonInvalidRecurrence, err.Error(), "message", err.Error())
	}
	return rule, nil
}

func sameRule(t tmplRow, r recurrence.Rule) bool {
	return t.Unit == string(r.Unit) && t.Every == r.Every && t.DayOfWeek == r.DayOfWeek && t.DayOfMonth == r.DayOfMonth && t.Month == r.Month
}

// templateDiscount is the discount a template gives a period of the given amount: 0 when it gives none.
func templateDiscount(kind string, value, amount int64) int64 {
	switch kind {
	case DiscountKindFixed:
		return value
	case DiscountKindPercent:
		return currency.PercentOf(amount, value)
	}
	return 0
}

// checkTemplateDiscount validates a default discount against the amount: it must take something and leave something.
func checkTemplateDiscount(kind string, value, amount int64) error {
	if kind == "" {
		return nil
	}
	if _, err := discountOf(kind, value, amount); err != nil {
		return err
	}
	if d := templateDiscount(kind, value, amount); d <= 0 || d >= amount {
		return invalidR(ReasonDiscountInvalid, "the discount must be above zero and below the amount", "kind", kind)
	}
	return nil
}

// GenerateForTemplate generates, in the transaction of the caller, every period of an active template whose due date is
// up to GenerateHorizonDays after today, from after what was generated (and not before the start and the resume date),
// at most GenerateBatch of them. Each period is a bill (ON CONFLICT (template_id, period_on) DO NOTHING, so a retry or
// another replica creates nothing twice) with the amount of the template and, when the template gives a discount, the
// provisional adjustment that applies it. It returns how many bills it created.
func (s *Store) GenerateForTemplate(ctx context.Context, tx pgx.Tx, templateID string, today time.Time) (int, error) {
	t, err := scanTmpl(tx.QueryRow(ctx, `SELECT `+tmplCols+` FROM billing_templates t WHERE t.id = $1::uuid FOR UPDATE OF t`, templateID))
	if err != nil {
		return 0, err
	}
	if t.Status != TemplateActive {
		return 0, nil
	}
	today = recurrence.Civil(today)
	from, _ := time.Parse(dateLayout, t.StartOn)
	if t.GeneratedThrough != "" {
		g, _ := time.Parse(dateLayout, t.GeneratedThrough)
		if g = g.AddDate(0, 0, 1); g.After(from) {
			from = g
		}
	}
	if t.ResumeFrom != "" {
		if r, _ := time.Parse(dateLayout, t.ResumeFrom); r.After(from) {
			from = r
		}
	}
	through := today.AddDate(0, 0, GenerateHorizonDays)
	if from.After(through) {
		return 0, nil
	}
	occ, err := recurrence.Generate(t.rule(), from, through, GenerateBatch)
	if err != nil {
		return 0, invalidR(ReasonInvalidRecurrence, err.Error(), "message", err.Error())
	}
	if len(occ) == 0 {
		return 0, nil
	}
	created := 0
	for _, o := range occ {
		day := fmtDate(o.Date)
		var id string
		err := tx.QueryRow(ctx, `INSERT INTO billing_bills (workspace_id, template_id, period_on, direction, name, note, finance_category_id, counterparty, visibility,
				owner_id, assignee_id, currency, expected_minor, amount_minor, issued_on, due_on, created_by)
			VALUES ($1, $2::uuid, $3::date, $4, $5, $6, $7::uuid, $8, $9, $10::uuid, $11::uuid, $12, $13, $13, $3::date, $3::date, $14::uuid)
			ON CONFLICT (template_id, period_on) DO NOTHING RETURNING id::text`,
			t.WorkspaceID, t.ID, day, t.Direction, t.Name, t.Note, nz(t.CategoryID), t.Counterparty, t.Visibility, t.OwnerID, t.AssigneeID, t.Currency,
			t.Amount, t.CreatedBy).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return created, err
		}
		created++
		if err := copyTemplateItems(ctx, tx, t.ID, id); err != nil {
			return created, err
		}
		if d := templateDiscount(t.DiscKind, t.DiscValue, t.Amount); t.DiscKind != "" && d > 0 && d < t.Amount {
			sp := adjSpec{Type: AdjDiscountFixed, NewAmount: t.Amount - d, Origin: OriginTemplateDef, Provisional: true, Reason: "template_default"}
			if t.DiscKind == DiscountKindPercent {
				sp.Type, sp.PercentBP = AdjDiscountPercent, t.DiscValue
			}
			if _, err := applyAdjustment(ctx, tx, t.WorkspaceID, id, sp); err != nil {
				return created, err
			}
		}
		if err := audit(ctx, tx, t.WorkspaceID, "", id, t.ID, ActionBillGenerated, map[string]any{"period_on": day, "amount_minor": t.Amount}); err != nil {
			return created, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE billing_templates SET generated_through = $2::date, updated_at = now() WHERE id = $1::uuid`, t.ID, fmtDate(occ[len(occ)-1].Date)); err != nil {
		return created, err
	}
	return created, nil
}

// ---- reading ----

// GetTemplate returns a template the caller may see.
func (s *Store) GetTemplate(ctx context.Context, a Actor, req *billingv1.GetTemplateRequest) (*billingv1.GetTemplateResponse, error) {
	t, err := loadTemplate(ctx, s.pool, a, req.GetTemplateId(), false)
	if err != nil {
		return nil, err
	}
	out := t.proto(a)
	if err := s.fillTemplateItems(ctx, out); err != nil {
		return nil, err
	}
	return &billingv1.GetTemplateResponse{Template: out}, nil
}

// fillTemplateItems loads the items of templates (one query for all of them).
func (s *Store) fillTemplateItems(ctx context.Context, ts ...*billingv1.Template) error {
	if len(ts) == 0 {
		return nil
	}
	ids := make([]string, len(ts))
	for i, t := range ts {
		ids[i] = t.Id
	}
	rows, err := s.pool.Query(ctx, `SELECT template_id::text, id::text, name, unit_amount_minor, quantity, amount_minor, COALESCE(finance_category_id::text, '')
		FROM billing_template_items WHERE template_id = ANY($1::uuid[]) ORDER BY template_id, position`, ids)
	if err != nil {
		return wrapDB(err)
	}
	defer rows.Close()
	by := map[string][]*billingv1.LineItem{}
	for rows.Next() {
		var tid string
		var i itemRow
		if err := rows.Scan(&tid, &i.ID, &i.Name, &i.Unit, &i.Quantity, &i.Amount, &i.CategoryID); err != nil {
			return wrapDB(err)
		}
		by[tid] = append(by[tid], i.proto())
	}
	if err := rows.Err(); err != nil {
		return wrapDB(err)
	}
	for _, t := range ts {
		t.Items = by[t.Id]
	}
	return nil
}

// ListTemplates lists the templates the caller may see (a personal one only by its owner).
func (s *Store) ListTemplates(ctx context.Context, a Actor, req *billingv1.ListTemplatesRequest) (*billingv1.ListTemplatesResponse, error) {
	switch req.GetStatus() {
	case "", TemplateActive, TemplatePaused, TemplateEnded:
	default:
		return nil, invalidR(ReasonInvalidFilter, "unknown status", "field", "status", "value", req.GetStatus())
	}
	rows, err := s.pool.Query(ctx, `SELECT `+tmplCols+` FROM billing_templates t WHERE t.workspace_id = $1 AND (t.visibility = 'shared' OR t.owner_id = $2::uuid)
		AND ($3 = '' OR t.status = $3) ORDER BY CASE t.status WHEN 'active' THEN 0 WHEN 'paused' THEN 1 ELSE 2 END, lower(t.name), t.id`, a.WorkspaceID, a.UserID, req.GetStatus())
	if err != nil {
		return nil, wrapDB(err)
	}
	defer rows.Close()
	out := &billingv1.ListTemplatesResponse{}
	for rows.Next() {
		t, err := scanTmpl(rows)
		if err != nil {
			return nil, wrapDB(err)
		}
		out.Templates = append(out.Templates, t.proto(a))
	}
	if err := rows.Err(); err != nil {
		return nil, wrapDB(err)
	}
	rows.Close()
	return out, s.fillTemplateItems(ctx, out.Templates...)
}

func (s *Store) templateFor(ctx context.Context, a Actor, id string) (*billingv1.Template, error) {
	t, err := loadTemplate(ctx, s.pool, a, id, false)
	if err != nil {
		return nil, err
	}
	out := t.proto(a)
	return out, s.fillTemplateItems(ctx, out)
}

// ---- creating ----

// CreateTemplate creates a recurring template and generates its first periods in the same transaction.
func (s *Store) CreateTemplate(ctx context.Context, a Actor, req *billingv1.CreateTemplateRequest) (*billingv1.CreateTemplateResponse, error) {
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
		return nil, fieldErr("assignee_id", "a personal template is assigned to its owner")
	}
	var dk string
	var dv int64
	if d := req.GetDefaultDiscount(); d != nil && d.GetKind() != "" {
		dk, dv = d.GetKind(), d.GetValue()
		if err := checkTemplateDiscount(dk, dv, amount); err != nil {
			return nil, err
		}
	}
	if v := req.GetDefaultAccountId(); v != "" {
		if err := checkUUID("default_account_id", v); err != nil {
			return nil, err
		}
	}
	rule, err := ruleOf(req.GetRecurrence())
	if err != nil {
		return nil, err
	}
	today, err := s.todayOf(ctx, s.pool, a.WorkspaceID)
	if err != nil {
		return nil, err
	}
	start := today
	if v := req.GetStartOn(); v != "" {
		if start, err = parseDate("start_on", v); err != nil {
			return nil, err
		}
	}
	if start.Before(today.AddDate(0, -MaxBackfillMonths, 0)) {
		return nil, invalidR(ReasonStartTooOld, "the start is too far back", "max_months", fmt.Sprint(MaxBackfillMonths))
	}
	var end time.Time
	if v := req.GetEndOn(); v != "" {
		if end, err = parseDate("end_on", v); err != nil {
			return nil, err
		}
		if end.Before(start) {
			return nil, invalidR(ReasonEndBeforeStart, "the end is before the start")
		}
	}
	anchor, err := recurrence.FirstAnchor(rule, start)
	if err != nil {
		return nil, invalidR(ReasonInvalidRecurrence, err.Error(), "message", err.Error())
	}
	if err := s.checkCategory(ctx, a.WorkspaceID, req.GetDirection(), req.GetFinanceCategoryId()); err != nil {
		return nil, err
	}
	res, replayed, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "CreateTemplate", req, true, func(tx pgx.Tx) (Result, error) {
		if assignee != a.UserID {
			if err := requireMember(ctx, tx, a.WorkspaceID, assignee); err != nil {
				return nil, err
			}
		}
		var id string
		var endV any
		if !end.IsZero() {
			endV = fmtDate(end)
		}
		var dkv, dvv any
		if dk != "" {
			dkv, dvv = dk, dv
		}
		var dow, dom, mon any
		switch rule.Unit {
		case recurrence.Week:
			dow = rule.DayOfWeek
		case recurrence.Month:
			dom = rule.DayOfMonth
		case recurrence.Year:
			dom, mon = rule.DayOfMonth, rule.Month
		}
		if err := tx.QueryRow(ctx, `INSERT INTO billing_templates (workspace_id, direction, name, note, finance_category_id, counterparty, visibility, owner_id, assignee_id,
				default_account_id, currency, amount_minor, default_discount_kind, default_discount_value, unit, every, day_of_week, day_of_month, month, anchor_on,
				start_on, end_on, created_by)
			VALUES ($1, $2, $3, $4, $5::uuid, $6, $7, $8::uuid, $9::uuid, $10::uuid, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20::date, $21::date, $22::date, $8::uuid)
			RETURNING id::text`, a.WorkspaceID, req.GetDirection(), name, note, nz(req.GetFinanceCategoryId()), cp, vis, a.UserID, assignee,
			nz(req.GetDefaultAccountId()), cur, amount, dkv, dvv, string(rule.Unit), rule.Every, dow, dom, mon, fmtDate(anchor), fmtDate(start), endV).Scan(&id); err != nil {
			return nil, err
		}
		if err := insertItems(ctx, tx, templateItems, a.WorkspaceID, id, items); err != nil {
			return nil, err
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, "", id, ActionTemplateCreated, map[string]any{"amount_minor": amount, "currency": cur, "items": len(items)}); err != nil {
			return nil, err
		}
		if _, err := s.GenerateForTemplate(ctx, tx, id, today); err != nil {
			return nil, err
		}
		return Result{"template_id": id}, nil
	})
	if err != nil {
		return nil, err
	}
	t, err := s.templateFor(ctx, a, res["template_id"])
	if err != nil {
		return nil, err
	}
	return &billingv1.CreateTemplateResponse{Template: t, Replayed: replayed}, nil
}

// ---- updating ----

var errPreview = errors.New("preview: roll back")

// UpdateTemplate changes a template. What was generated stays as it is; the new values apply to the periods not generated
// yet. A changed rule starts after what was generated (the new anchor is the first date of the new rule after
// generated_through). regenerate_future cancels the future periods with no payment and generates them again;
// reprice_open_instances re-prices the open periods nobody touched (and lists the ones it left alone and why); preview
// returns what would change and writes nothing.
func (s *Store) UpdateTemplate(ctx context.Context, a Actor, req *billingv1.UpdateTemplateRequest) (*billingv1.UpdateTemplateResponse, error) {
	pre, err := loadTemplate(ctx, s.pool, a, req.GetTemplateId(), false)
	if err != nil {
		return nil, err
	}
	if req.GetFinanceCategoryId() != pre.CategoryID {
		if err := s.checkCategory(ctx, a.WorkspaceID, pre.Direction, req.GetFinanceCategoryId()); err != nil {
			return nil, err
		}
	}
	var newItems []itemRow
	if req.GetReplaceItems() {
		if newItems, err = s.validateItems(ctx, a.WorkspaceID, pre.Direction, req.GetItems()); err != nil {
			return nil, err
		}
	}
	var results []*billingv1.RepriceResult
	var cancelled int32
	run := func(tx pgx.Tx) (Result, error) {
		results, cancelled = nil, 0
		t, err := loadTemplate(ctx, tx, a, req.GetTemplateId(), true)
		if err != nil {
			return nil, err
		}
		if err := requireWriteT(a, t); err != nil {
			return nil, err
		}
		if err := checkVersion(req.GetExpectedVersion(), t.Version); err != nil {
			return nil, err
		}
		if t.Status == TemplateEnded {
			return nil, precond(ReasonTemplateEnded, "the template has ended")
		}
		today, err := s.todayOf(ctx, tx, a.WorkspaceID)
		if err != nil {
			return nil, err
		}
		old := t
		if v := trim(req.GetName()); v != "" {
			t.Name = v
		}
		t.Note, t.Counterparty = trim(req.GetNote()), trim(req.GetCounterparty())
		if err := validText(t.Name, t.Note, t.Counterparty); err != nil {
			return nil, err
		}
		t.CategoryID = req.GetFinanceCategoryId()
		if v := req.GetDefaultAccountId(); v != "" {
			if err := checkUUID("default_account_id", v); err != nil {
				return nil, err
			}
		}
		t.AccountID = req.GetDefaultAccountId()
		if v := req.GetAssigneeId(); v != "" && v != t.AssigneeID {
			if t.Visibility == VisibilityPersonal && v != t.OwnerID {
				return nil, fieldErr("assignee_id", "a personal template is assigned to its owner")
			}
			if err := requireMember(ctx, tx, a.WorkspaceID, v); err != nil {
				return nil, err
			}
			t.AssigneeID = v
		}
		if v := req.GetAmountMinor(); v != 0 {
			if v < 0 {
				return nil, fieldErr("amount_minor", "must be above zero")
			}
			t.Amount = v
		}
		if req.GetReplaceItems() {
			if len(newItems) > 0 {
				if v := req.GetAmountMinor(); v != 0 && v != itemTotal(newItems) {
					return nil, invalidR(ReasonItemsTotalMismatch, "the amount is not the total of the items")
				}
				t.Amount = itemTotal(newItems)
			}
			if err := deleteItems(ctx, tx, templateItems, t.ID); err != nil {
				return nil, err
			}
			if err := insertItems(ctx, tx, templateItems, a.WorkspaceID, t.ID, newItems); err != nil {
				return nil, err
			}
		} else if v := req.GetAmountMinor(); v != 0 && v != old.Amount {
			if cur, err := listItems(ctx, tx, templateItems, t.ID); err != nil {
				return nil, err
			} else if len(cur) > 0 {
				return nil, invalidR(ReasonItemsTotalMismatch, "the amount is the total of the items: change the items")
			}
		}
		switch {
		case req.GetUnsetDefaultDiscount():
			t.DiscKind, t.DiscValue = "", 0
		case req.GetDefaultDiscount() != nil && req.GetDefaultDiscount().GetKind() != "":
			t.DiscKind, t.DiscValue = req.GetDefaultDiscount().GetKind(), req.GetDefaultDiscount().GetValue()
		}
		if err := checkTemplateDiscount(t.DiscKind, t.DiscValue, t.Amount); err != nil {
			return nil, err
		}
		switch {
		case req.GetClearEndOn():
			t.EndOn = ""
		case req.GetEndOn() != "":
			e, err := parseDate("end_on", req.GetEndOn())
			if err != nil {
				return nil, err
			}
			if st, _ := time.Parse(dateLayout, t.StartOn); e.Before(st) {
				return nil, invalidR(ReasonEndBeforeStart, "the end is before the start")
			}
			t.EndOn = req.GetEndOn()
		}
		regenerate := req.GetRegenerateFuture()
		if regenerate {
			n, err := cancelFuturePeriods(ctx, tx, a, t, today)
			if err != nil {
				return nil, err
			}
			cancelled = int32(n)
			// every period up to today exists (or was cancelled by a person), and a future one that was kept holds its place by its
			// unique (template, period): generation can start right after today. A template that never generated stays that way.
			if t.GeneratedThrough != "" && t.GeneratedThrough > fmtDate(today) {
				t.GeneratedThrough = fmtDate(today)
			}
		}
		if r := req.GetRecurrence(); r != nil {
			rule, err := ruleOf(r)
			if err != nil {
				return nil, err
			}
			if !sameRule(t, rule) {
				// the new rule starts after what was generated: nothing is generated twice and no period is skipped
				base, _ := time.Parse(dateLayout, t.StartOn)
				if t.GeneratedThrough != "" {
					g, _ := time.Parse(dateLayout, t.GeneratedThrough)
					base = g.AddDate(0, 0, 1)
				}
				anchor, err := recurrence.FirstAnchor(rule, base)
				if err != nil {
					return nil, invalidR(ReasonInvalidRecurrence, err.Error(), "message", err.Error())
				}
				t.Unit, t.Every, t.DayOfWeek, t.DayOfMonth, t.Month, t.AnchorOn = string(rule.Unit), rule.Every, rule.DayOfWeek, rule.DayOfMonth, rule.Month, fmtDate(anchor)
			}
		}
		var dkv, dvv, endV, gtV, dow, dom, mon any
		if t.DiscKind != "" {
			dkv, dvv = t.DiscKind, t.DiscValue
		}
		endV, gtV = nz(t.EndOn), nz(t.GeneratedThrough)
		switch recurrence.Unit(t.Unit) {
		case recurrence.Week:
			dow = t.DayOfWeek
		case recurrence.Month:
			dom = t.DayOfMonth
		case recurrence.Year:
			dom, mon = t.DayOfMonth, t.Month
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_templates SET name = $2, note = $3, finance_category_id = $4::uuid, counterparty = $5, assignee_id = $6::uuid,
				default_account_id = $7::uuid, amount_minor = $8, default_discount_kind = $9, default_discount_value = $10, unit = $11, every = $12, day_of_week = $13,
				day_of_month = $14, month = $15, anchor_on = $16::date, end_on = $17::date, generated_through = $18::date, version = version + 1, updated_at = now()
			WHERE id = $1::uuid`, t.ID, t.Name, t.Note, nz(t.CategoryID), t.Counterparty, t.AssigneeID, nz(t.AccountID), t.Amount, dkv, dvv, t.Unit, t.Every, dow, dom, mon,
			t.AnchorOn, endV, gtV); err != nil {
			return nil, err
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, "", t.ID, ActionTemplateUpdated, map[string]any{
			"amount_minor": t.Amount, "old_amount_minor": old.Amount, "regenerate_future": regenerate, "reprice_open_instances": req.GetRepriceOpenInstances(),
		}); err != nil {
			return nil, err
		}
		if regenerate && t.Status == TemplateActive {
			if _, err := s.GenerateForTemplate(ctx, tx, t.ID, today); err != nil {
				return nil, err
			}
		}
		if req.GetRepriceOpenInstances() {
			if results, err = repriceInstances(ctx, tx, a, t); err != nil {
				return nil, err
			}
		}
		raw, _ := json.Marshal(results)
		return Result{"template_id": t.ID, "cancelled": fmt.Sprint(cancelled), "reprice": string(raw)}, nil
	}

	var res Result
	replayed := false
	if req.GetPreview() {
		err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			if res, err = run(tx); err != nil {
				return err
			}
			return errPreview
		})
		if !errors.Is(err, errPreview) {
			return nil, wrapDB(err)
		}
	} else if res, replayed, err = s.idempotent(ctx, a, req.GetIdempotencyKey(), "UpdateTemplate", req, false, run); err != nil {
		return nil, err
	}
	out := &billingv1.UpdateTemplateResponse{}
	if req.GetPreview() {
		// nothing was written: show the template as it would be
		pt, err := loadTemplate(ctx, s.pool, a, pre.ID, false)
		if err != nil {
			return nil, err
		}
		out.Template = pt.proto(a)
		if err := s.fillTemplateItems(ctx, out.Template); err != nil {
			return nil, err
		}
		if req.GetReplaceItems() {
			// the preview rolled the items back: show the ones that were asked for
			out.Template.Items = itemsProto(newItems)
			if len(newItems) > 0 {
				out.Template.AmountMinor = itemTotal(newItems)
			}
		}
	} else {
		if out.Template, err = s.templateFor(ctx, a, res["template_id"]); err != nil {
			return nil, err
		}
	}
	if replayed {
		var items []*billingv1.RepriceResult
		_ = json.Unmarshal([]byte(res["reprice"]), &items)
		results = items
		fmt.Sscan(res["cancelled"], &cancelled)
	}
	out.Reprice, out.CancelledFuture = results, cancelled
	return out, nil
}

// cancelFuturePeriods cancels the active periods of a template that are due after today and have no payment and no
// operation in flight. They leave the template (template_id is cleared) so that the period date is free for the
// periods generated again; the audit row keeps the link.
func cancelFuturePeriods(ctx context.Context, tx pgx.Tx, a Actor, t tmplRow, today time.Time) (int, error) {
	rows, err := tx.Query(ctx, `SELECT b.id::text FROM billing_bills b WHERE b.template_id = $1::uuid AND b.lifecycle = 'active' AND b.due_on > $2::date AND b.paid_minor = 0
		AND NOT EXISTS (SELECT 1 FROM billing_payments p WHERE p.bill_id = b.id AND p.state = 'valid')
		AND NOT EXISTS (SELECT 1 FROM billing_payment_operations o WHERE o.bill_id = b.id AND o.status IN `+openOps+`) ORDER BY b.due_on FOR UPDATE OF b`, t.ID, fmtDate(today))
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `UPDATE billing_bills SET lifecycle = 'cancelled', cancel_reason = 'template_regenerated', template_id = NULL, version = version + 1, updated_at = now() WHERE id = $1::uuid`, id); err != nil {
			return 0, err
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, id, t.ID, ActionBillCancelled, map[string]any{"reason": "template_regenerated"}); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

// The reasons a period is left alone by a re-price.
const (
	SkipHasPayment = "has_payment"
	SkipOperation  = "operation_in_flight"
	SkipByHand     = "adjusted_by_hand"
	SkipNotActive  = "not_active"
)

// repriceInstances re-prices the periods of a template to its current amount and default discount: the open ones that no
// payment, operation or person touched. It reverses the discount the template gave, corrects the amount when the
// template's amount changed, and applies the new discount, all as provisional adjustments with the origin
// template_reprice. The others are listed with the reason they were left alone.
func repriceInstances(ctx context.Context, tx pgx.Tx, a Actor, t tmplRow) ([]*billingv1.RepriceResult, error) {
	tItems, err := listItems(ctx, tx, templateItems, t.ID)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT id::text FROM billing_bills WHERE template_id = $1::uuid AND lifecycle <> 'cancelled' ORDER BY due_on, id`, t.ID)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []*billingv1.RepriceResult
	for _, id := range ids {
		b, err := loadBillAny(ctx, tx, id, true)
		if err != nil {
			return nil, err
		}
		res := &billingv1.RepriceResult{BillId: b.ID, PeriodOn: b.PeriodOn, OldAmountMinor: b.Amount}
		skip := ""
		switch {
		case b.Lifecycle != "active":
			skip = SkipNotActive
		default:
			if has, err := validPayment(ctx, tx, b.ID); err != nil {
				return nil, err
			} else if has || b.Paid > 0 {
				skip = SkipHasPayment
			} else if op, err := openOperation(ctx, tx, b.ID); err != nil {
				return nil, err
			} else if op {
				skip = SkipOperation
			} else {
				var hand bool
				if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM billing_adjustments WHERE bill_id = $1::uuid AND origin IN ('user', 'payment', 'system'))`, b.ID).Scan(&hand); err != nil {
					return nil, err
				}
				if hand {
					skip = SkipByHand
				}
			}
		}
		if skip != "" {
			res.SkippedReason = skip
			res.NewAmountMinor = b.Amount
			out = append(out, res)
			continue
		}
		// the discount the template gave this period still in force, and the amount before it
		arows, err := tx.Query(ctx, `SELECT `+adjCols+` FROM billing_adjustments a WHERE a.bill_id = $1::uuid AND a.payment_id IS NULL
			AND a.adjustment_type IN ('discount_fixed', 'discount_percent') AND a.origin IN ('template_default', 'template_reprice') AND a.superseded_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM billing_adjustments r WHERE r.reverses_adjustment_id = a.id) ORDER BY a.created_at`, b.ID)
		if err != nil {
			return nil, err
		}
		var discs []adjRow
		var d int64
		for arows.Next() {
			x, err := scanAdj(arows)
			if err != nil {
				arows.Close()
				return nil, err
			}
			discs = append(discs, x)
			d -= x.Delta
		}
		arows.Close()
		if err := arows.Err(); err != nil {
			return nil, err
		}
		base := b.Amount + d
		dn := templateDiscount(t.DiscKind, t.DiscValue, t.Amount)
		if t.DiscKind == "" || dn <= 0 || dn >= t.Amount {
			dn = 0
		}
		target := t.Amount - dn
		bItems, err := listItems(ctx, tx, billItems, b.ID)
		if err != nil {
			return nil, err
		}
		itemsDiffer := !sameItems(tItems, bItems)
		if target == b.Amount && !itemsDiffer {
			continue // already at the price
		}
		if itemsDiffer {
			if err := deleteItems(ctx, tx, billItems, b.ID); err != nil {
				return nil, err
			}
			if err := copyTemplateItems(ctx, tx, t.ID, b.ID); err != nil {
				return nil, err
			}
		}
		for _, x := range discs {
			if _, err := reverseAdjustment(ctx, tx, a.WorkspaceID, x, OriginTemplateRep, "template_reprice", a.UserID, ""); err != nil {
				return nil, err
			}
		}
		if base != t.Amount {
			if _, err := applyAdjustment(ctx, tx, a.WorkspaceID, b.ID, adjSpec{Type: AdjCorrection, NewAmount: t.Amount, Origin: OriginTemplateRep, Provisional: true,
				Reason: "template_reprice", By: a.UserID}); err != nil {
				return nil, err
			}
		}
		if dn > 0 {
			sp := adjSpec{Type: AdjDiscountFixed, NewAmount: target, Origin: OriginTemplateRep, Provisional: true, Reason: "template_reprice", By: a.UserID}
			if t.DiscKind == DiscountKindPercent {
				sp.Type, sp.PercentBP = AdjDiscountPercent, t.DiscValue
			}
			if _, err := applyAdjustment(ctx, tx, a.WorkspaceID, b.ID, sp); err != nil {
				return nil, err
			}
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, b.ID, t.ID, ActionBillRepriced, map[string]any{"old_amount_minor": b.Amount, "new_amount_minor": target}); err != nil {
			return nil, err
		}
		res.Applied, res.NewAmountMinor = true, target
		out = append(out, res)
	}
	return out, nil
}

// ---- pause, resume, end, transfer ----

// PauseTemplate stops the generation of periods.
func (s *Store) PauseTemplate(ctx context.Context, a Actor, req *billingv1.PauseTemplateRequest) (*billingv1.PauseTemplateResponse, error) {
	res, _, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "PauseTemplate", req, false, func(tx pgx.Tx) (Result, error) {
		t, err := s.lockWritableTemplate(ctx, tx, a, req.GetTemplateId(), req.GetExpectedVersion())
		if err != nil {
			return nil, err
		}
		if t.Status != TemplateActive {
			return nil, precond(ReasonTemplateNotActive, "the template is "+t.Status, "status", t.Status)
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_templates SET status = 'paused', version = version + 1, updated_at = now() WHERE id = $1::uuid`, t.ID); err != nil {
			return nil, err
		}
		return Result{"template_id": t.ID}, audit(ctx, tx, a.WorkspaceID, a.UserID, "", t.ID, ActionTemplatePaused, nil)
	})
	if err != nil {
		return nil, err
	}
	t, err := s.templateFor(ctx, a, res["template_id"])
	return &billingv1.PauseTemplateResponse{Template: t}, err
}

// ResumeTemplate resumes the generation from today: the periods of the pause are not generated afterwards.
func (s *Store) ResumeTemplate(ctx context.Context, a Actor, req *billingv1.ResumeTemplateRequest) (*billingv1.ResumeTemplateResponse, error) {
	res, _, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "ResumeTemplate", req, false, func(tx pgx.Tx) (Result, error) {
		t, err := s.lockWritableTemplate(ctx, tx, a, req.GetTemplateId(), req.GetExpectedVersion())
		if err != nil {
			return nil, err
		}
		if t.Status == TemplateEnded {
			return nil, precond(ReasonTemplateEnded, "the template has ended")
		}
		if t.Status != TemplatePaused {
			return nil, precond(ReasonTemplateNotActive, "the template is not paused", "status", t.Status)
		}
		today, err := s.todayOf(ctx, tx, a.WorkspaceID)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_templates SET status = 'active', resume_from = $2::date, version = version + 1, updated_at = now() WHERE id = $1::uuid`, t.ID, fmtDate(today)); err != nil {
			return nil, err
		}
		if err := audit(ctx, tx, a.WorkspaceID, a.UserID, "", t.ID, ActionTemplateResumed, map[string]any{"resume_from": fmtDate(today)}); err != nil {
			return nil, err
		}
		_, err = s.GenerateForTemplate(ctx, tx, t.ID, today)
		return Result{"template_id": t.ID}, err
	})
	if err != nil {
		return nil, err
	}
	t, err := s.templateFor(ctx, a, res["template_id"])
	return &billingv1.ResumeTemplateResponse{Template: t}, err
}

// EndTemplate ends a template: nothing more is generated, what was generated stays.
func (s *Store) EndTemplate(ctx context.Context, a Actor, req *billingv1.EndTemplateRequest) (*billingv1.EndTemplateResponse, error) {
	res, _, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "EndTemplate", req, false, func(tx pgx.Tx) (Result, error) {
		t, err := s.lockWritableTemplate(ctx, tx, a, req.GetTemplateId(), req.GetExpectedVersion())
		if err != nil {
			return nil, err
		}
		if t.Status == TemplateEnded {
			return nil, precond(ReasonTemplateEnded, "the template has already ended")
		}
		today, err := s.todayOf(ctx, tx, a.WorkspaceID)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_templates SET status = 'ended', end_on = COALESCE(end_on, $2::date), version = version + 1, updated_at = now() WHERE id = $1::uuid`, t.ID, fmtDate(today)); err != nil {
			return nil, err
		}
		return Result{"template_id": t.ID}, audit(ctx, tx, a.WorkspaceID, a.UserID, "", t.ID, ActionTemplateEnded, nil)
	})
	if err != nil {
		return nil, err
	}
	t, err := s.templateFor(ctx, a, res["template_id"])
	return &billingv1.EndTemplateResponse{Template: t}, err
}

// TransferTemplateOwner hands a shared template to another member.
func (s *Store) TransferTemplateOwner(ctx context.Context, a Actor, req *billingv1.TransferTemplateOwnerRequest) (*billingv1.TransferTemplateOwnerResponse, error) {
	res, _, err := s.idempotent(ctx, a, req.GetIdempotencyKey(), "TransferTemplateOwner", req, false, func(tx pgx.Tx) (Result, error) {
		t, err := loadTemplate(ctx, tx, a, req.GetTemplateId(), true)
		if err != nil {
			return nil, err
		}
		if t.Visibility == VisibilityPersonal {
			return nil, precond(ReasonPersonalNotTransferable, "a personal template has no one to hand it to")
		}
		if t.OwnerID != a.UserID && !a.Manager() {
			return nil, denied(ReasonOwnerOnly, "only the owner or an admin hands the template over")
		}
		if err := checkVersion(req.GetExpectedVersion(), t.Version); err != nil {
			return nil, err
		}
		if err := requireMember(ctx, tx, a.WorkspaceID, req.GetNewOwnerId()); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE billing_templates SET owner_id = $2::uuid, version = version + 1, updated_at = now() WHERE id = $1::uuid`, t.ID, req.GetNewOwnerId()); err != nil {
			return nil, err
		}
		return Result{"template_id": t.ID}, audit(ctx, tx, a.WorkspaceID, a.UserID, "", t.ID, ActionTemplateTransferred, map[string]any{"from": t.OwnerID, "to": req.GetNewOwnerId()})
	})
	if err != nil {
		return nil, err
	}
	t, err := s.templateFor(ctx, a, res["template_id"])
	return &billingv1.TransferTemplateOwnerResponse{Template: t}, err
}

func (s *Store) lockWritableTemplate(ctx context.Context, tx pgx.Tx, a Actor, id string, version int64) (tmplRow, error) {
	t, err := loadTemplate(ctx, tx, a, id, true)
	if err != nil {
		return t, err
	}
	if err := requireWriteT(a, t); err != nil {
		return t, err
	}
	return t, checkVersion(version, t.Version)
}
