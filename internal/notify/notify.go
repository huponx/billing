// Package notify tells the members of a workspace what happened to their bills: the reminders of the calendar (due soon,
// due today, overdue, partially paid), a bill given to them, and a payment that needs their decision. billing only says
// what happened and to whom; courier (gocommon/notifyclient) chooses the channels, the language and the template and
// applies the preferences of each user.
//
// Every kind is first checked against the switch of the workspace (billing_workspace_settings: off = never sent). An alert
// is claimed in billing_notification_log before it is sent (gocommon/notifyclaim), so replicas, restarts and overlapping
// polls send it once. Notifications are best effort: a failure is logged and never fails or delays the write that caused it.
package notify

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/huponx/billing/internal/store"
	"github.com/huponx/gocommon/currency"
	"github.com/huponx/gocommon/notifyclaim"
	"github.com/huponx/gocommon/notifyclient"
	"go.uber.org/zap"
)

// The event types of courier (courier/internal/catalog/event_types.yaml, category bill).
const (
	TypeDueSoon       = "bill.due_soon"
	TypeDueToday      = "bill.due_today"
	TypeOverdue       = "bill.overdue"
	TypePartiallyPaid = "bill.partially_paid"

	TypeAssigned      = "bill.assigned"
	TypePaymentReview = "bill.payment_review"
	TypePaymentVoided = "bill.payment_voided"
	TypePaymentFailed = "bill.payment_failed"
)

// Kind is the switch of the workspace a notification answers to.
type Kind int

// The switches (Settings of the bill app).
const (
	KindDue        Kind = iota // the four reminders of the calendar
	KindAssignment             // a bill or recurring bill was given or handed over
	KindReview                 // a payment needs a decision
)

// Sender is what the notifier needs of courier: *notifyclient.Client, or a fake in tests.
type Sender interface {
	Notify(ctx context.Context, r notifyclient.Request) (notifyclient.Result, error)
}

const (
	defaultTimeout = 10 * time.Second
	maxInFlight    = 8
)

// Notifier sends the notifications of billing.
type Notifier struct {
	st      *store.Store
	sender  Sender
	claim   *notifyclaim.Claimer
	log     *zap.Logger
	origin  string
	timeout time.Duration
	sem     chan struct{}
	wg      sync.WaitGroup
}

// Option changes the notifier.
type Option func(*Notifier)

// WithOrigin is the web origin the links of the notifications start with (https://bill.example.com).
func WithOrigin(o string) Option { return func(n *Notifier) { n.origin = strings.TrimRight(o, "/") } }

// WithTimeout is the time one notification may take.
func WithTimeout(d time.Duration) Option { return func(n *Notifier) { n.timeout = d } }

// New builds the notifier. A nil logger logs nothing.
func New(st *store.Store, sender Sender, log *zap.Logger, opts ...Option) (*Notifier, error) {
	if log == nil {
		log = zap.NewNop()
	}
	claim, err := notifyclaim.New(st.Pool(), "billing_notification_log")
	if err != nil {
		return nil, err
	}
	n := &Notifier{st: st, sender: sender, claim: claim, log: log, timeout: defaultTimeout, sem: make(chan struct{}, maxInFlight)}
	for _, o := range opts {
		o(n)
	}
	return n, nil
}

// Go runs fn after the commit of a write, in a tracked goroutine (Wait drains them), under its own timeout and detached
// from the request: the answer to the caller does not wait for courier.
func (n *Notifier) Go(ctx context.Context, fn func(context.Context)) {
	ctx = context.WithoutCancel(ctx)
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.sem <- struct{}{}
		defer func() { <-n.sem }()
		defer func() {
			if r := recover(); r != nil {
				n.log.Error("notification panicked", zap.Any("panic", r))
			}
		}()
		ctx, cancel := context.WithTimeout(ctx, n.timeout)
		defer cancel()
		fn(ctx)
	}()
}

// Wait blocks until every notification in flight is done (shutdown, tests).
func (n *Notifier) Wait() { n.wg.Wait() }

// Enabled reads the switch of one kind for the workspace. A workspace whose settings cannot be read gets nothing.
func (n *Notifier) Enabled(ctx context.Context, workspaceID string, k Kind) bool {
	s, err := n.st.NotifySettings(ctx, workspaceID)
	if err != nil {
		n.log.Warn("read notification settings", zap.String("workspace", workspaceID), zap.Error(err))
		return false
	}
	switch k {
	case KindDue:
		return s.GetDue()
	case KindAssignment:
		return s.GetAssignment()
	case KindReview:
		return s.GetReview()
	}
	return false
}

// Send claims the alert (workspace, key, period) and hands it to courier; it does nothing when someone claimed it
// before or there is nobody to tell. The idempotency key of courier is key:period, so a retry is a no-op there too. When
// courier did not take it the claim is given back, so the next try sends it.
func (n *Notifier) Send(ctx context.Context, workspaceID, key, period string, req notifyclient.Request) error {
	if len(req.UserIDs) == 0 {
		return nil
	}
	first, err := n.claim.Claim(ctx, workspaceID, key, period)
	if err != nil {
		return fmt.Errorf("claim %s: %w", key, err)
	}
	if !first {
		return nil
	}
	req.IdempotencyKey = key + ":" + period
	if _, err := n.sender.Notify(ctx, req); err != nil {
		if _, e := n.st.Pool().Exec(ctx, `DELETE FROM billing_notification_log WHERE workspace_id = $1::uuid AND key = $2 AND period = $3`, workspaceID, key, period); e != nil {
			n.log.Warn("release claim", zap.String("key", key), zap.Error(e))
		}
		return fmt.Errorf("notify %s: %w", key, err)
	}
	return nil
}

// Link is the deep link of a page of a workspace in the bill app.
func (n *Notifier) Link(workspaceID, path string) string {
	return n.origin + "/w/" + workspaceID + path
}

// Money formats an amount in minor units with its currency, as Finance does in its notifications: 1,250,000 VND, 12.50 USD.
func Money(minor int64, code string) string {
	exp, _ := currency.Exponent(code)
	neg := minor < 0
	if neg {
		minor = -minor
	}
	div := int64(1)
	for i := 0; i < exp; i++ {
		div *= 10
	}
	whole := strconv.FormatInt(minor/div, 10)
	var b strings.Builder
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	out := b.String()
	if exp > 0 {
		out += "." + fmt.Sprintf("%0*d", exp, minor%div)
	}
	if neg {
		out = "-" + out
	}
	return out + " " + code
}

// ---- a bill or a recurring bill was given ----

// Assignment is a bill or a recurring bill that now belongs to (or is assigned to) someone else.
type Assignment struct {
	WorkspaceID string
	ActorID     string // who did it; "" when a job did (the owner left)
	Template    bool   // a recurring bill (no bill page: the link goes to the list)
	ID          string
	Name        string
	Direction   string
	Currency    string
	Amount      int64
	Version     int64
	// To are the people who now have it; the actor is never told (they know).
	To []string
}

// Assigned tells the new owner or assignee. It is for a call after the commit of the write, usually inside Go.
func (n *Notifier) Assigned(ctx context.Context, as Assignment) {
	if !n.Enabled(ctx, as.WorkspaceID, KindAssignment) {
		return
	}
	var to []string
	for _, u := range as.To {
		if u != as.ActorID {
			to = append(to, u)
		}
	}
	to, err := n.st.Members(ctx, as.WorkspaceID, to...)
	if err != nil || len(to) == 0 {
		if err != nil {
			n.log.Warn("assignment recipients", zap.String("workspace", as.WorkspaceID), zap.Error(err))
		}
		return
	}
	name, err := n.st.WorkspaceName(ctx, as.WorkspaceID)
	if err != nil {
		n.log.Warn("workspace name", zap.String("workspace", as.WorkspaceID), zap.Error(err))
		return
	}
	data := map[string]string{"workspace": name, "bill": as.Name, "direction": as.Direction, "amount": Money(as.Amount, as.Currency),
		"link": n.Link(as.WorkspaceID, "/bills/"+as.ID)}
	kind := "bill"
	if as.Template {
		kind = "template"
		data["link"] = n.Link(as.WorkspaceID, "/recurring")
	}
	if as.ActorID != "" {
		if actor, err := n.st.UserName(ctx, as.ActorID); err == nil && actor != "" {
			data["actor"] = actor
		}
	}
	// one alert per (item, new holder, version): giving it away again later is news, a retry of the same write is not
	for _, u := range to {
		key := "billing:" + as.WorkspaceID + ":" + kind + ":" + as.ID + ":assigned:" + u
		if err := n.Send(ctx, as.WorkspaceID, key, strconv.FormatInt(as.Version, 10), notifyclient.Request{EventType: TypeAssigned, UserIDs: []string{u}, Data: data}); err != nil {
			n.log.Warn("send notification", zap.String("workspace", as.WorkspaceID), zap.String("type", TypeAssigned), zap.Error(err))
		}
	}
}

// ---- a payment needs a decision ----

// Applied tells the people of a bill what Finance's word did to a payment, from the result of ApplyFinance: a payment
// that was restored but does not match (review), one that was deleted in Finance (voided), an operation that cannot
// finish (failed). Every other outcome is silent.
func (n *Notifier) Applied(ctx context.Context, ap store.Applied) {
	switch ap.Outcome {
	case store.OutcomeReview:
		n.payment(ctx, ap, TypePaymentReview, "review", ap.ReviewWhy, false)
	case store.OutcomeVoided:
		n.payment(ctx, ap, TypePaymentVoided, "voided", "voided", false)
	case store.OutcomeOperationReview:
		n.payment(ctx, ap, TypePaymentFailed, "failed", "once", true)
	case store.OutcomeOperationAbandon:
		n.payment(ctx, ap, TypePaymentFailed, "failed", "once", true)
	}
}

// Stale tells the creator and the owner of operations that stayed pending and now need to be reconciled.
func (n *Notifier) Stale(ctx context.Context, ops ...store.StaleOperation) {
	for _, op := range ops {
		n.payment(ctx, store.Applied{WorkspaceID: op.WorkspaceID, BillID: op.BillID, PaymentID: op.PaymentID, OperationID: op.OperationID},
			TypePaymentFailed, "failed", "once", true)
	}
}

// payment sends one of the three payment events. The key is the payment (the operation it makes, for a failed one) and
// the state; the period tells the occurrences apart (a review for another reason is news, a failed operation is told once
// however it got there: stale, sent to review, abandoned).
func (n *Notifier) payment(ctx context.Context, ap store.Applied, typ, state, period string, failed bool) {
	if ap.BillID == "" || ap.WorkspaceID == "" || !n.Enabled(ctx, ap.WorkspaceID, KindReview) {
		return
	}
	notice, err := n.st.BillNotice(ctx, ap.BillID, ap.PaymentID)
	if err != nil {
		n.log.Warn("bill notice", zap.String("bill", ap.BillID), zap.Error(err))
		return
	}
	var who []string
	if failed {
		who = []string{notice.CreatedBy, notice.OwnerID}
	} else {
		who = []string{notice.OwnerID}
		if notice.Visibility == "shared" {
			who = append(who, notice.AssigneeID)
		}
	}
	who, err = n.st.Members(ctx, notice.WorkspaceID, who...)
	if err != nil || len(who) == 0 {
		if err != nil {
			n.log.Warn("payment recipients", zap.String("workspace", notice.WorkspaceID), zap.Error(err))
		}
		return
	}
	data := map[string]string{"workspace": notice.WorkspaceName, "bill": notice.Name, "direction": notice.Direction,
		"amount": Money(notice.PaymentAmount, notice.Currency), "link": n.Link(notice.WorkspaceID, "/bills/"+notice.BillID)}
	if typ == TypePaymentVoided && ap.ActorID != "" {
		if actor, err := n.st.UserName(ctx, ap.ActorID); err == nil && actor != "" {
			data["actor"] = actor
		}
	}
	kind, id := "payment", ap.PaymentID
	if failed && ap.OperationID != "" {
		kind, id = "operation", ap.OperationID
	}
	key := "billing:" + notice.WorkspaceID + ":" + kind + ":" + id + ":" + state
	if err := n.Send(ctx, notice.WorkspaceID, key, period, notifyclient.Request{EventType: typ, UserIDs: who, Data: data}); err != nil {
		n.log.Warn("send notification", zap.String("workspace", notice.WorkspaceID), zap.String("type", typ), zap.Error(err))
	}
}
