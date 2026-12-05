// Package worker is the background work of billing: the generation of the periods of the templates, the notifications of
// due bills, the follow-up of Finance (events and reconciliation), the completion of the payments Finance already recorded
// and the hand-over of what a member who left owned.
//
// Every job is a method of Worker that does one run and returns (the tests call them with a fake clock, the store's
// clock, and the fake Finance); Start puts each of them on gocommon/worker.Every. The jobs are safe on several replicas:
// generation locks the templates with SKIP LOCKED and inserts with ON CONFLICT DO NOTHING, notifications are claimed
// before they are sent, the Finance poll and the daily reconciliation take a database advisory lock (and everything they
// apply is idempotent anyway).
package worker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/huponx/billing/internal/live"
	"github.com/huponx/billing/internal/notify"
	"github.com/huponx/billing/internal/store"
	"github.com/huponx/gocommon/financeclient"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/integrationclient"
	"github.com/huponx/gocommon/notifyclient"
	"github.com/huponx/gocommon/realtime"
	gworker "github.com/huponx/gocommon/worker"
	financev1 "github.com/huponx/protogen/go/finance/v1"
	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"
)

// Config holds the intervals of the loops and what the notifications link to.
type Config struct {
	GenerateEvery    time.Duration
	NotifyEvery      time.Duration
	FinancePollEvery time.Duration
	ReconcileEvery   time.Duration
	// IntegrationPollEvery and IntegrationReconcileEvery are the loops of the integration service (invoices of providers).
	IntegrationPollEvery      time.Duration
	IntegrationReconcileEvery time.Duration
	KeyPurgeEvery             time.Duration
	// UserPurgeEvery is how often the data of deleted accounts is purged.
	UserPurgeEvery time.Duration
	// OrphanSweepEvery is how often the data of workspaces that no longer exist is removed (0: never).
	OrphanSweepEvery time.Duration
	// AuditRetention is how long the activity trail is kept (0 keeps it for ever).
	AuditRetention time.Duration
	// WebOrigin is what the links of the notifications start with.
	WebOrigin string
}

// Deps is what the worker needs. Finance carries the token of the service (events and reconciliation); Notifier is nil
// when billing sends no notifications (Courier, when set and there is no Notifier, builds one); Bus is nil when there
// is no realtime. The clock is the one of the store (Store.SetClock).
type Deps struct {
	Store   *store.Store
	Finance financeclient.Finance
	// Integration is nil when billing does not follow the integration service (no BILLING_INTEGRATION_ADDR).
	Integration integrationclient.Integration
	Courier     *notifyclient.Client
	Notifier    *notify.Notifier
	// Purger is identity as seen by the cleanup of deleted accounts (nil: no cleanup).
	Purger identityclient.Purger
	Bus    *realtime.Bus
	Log    *zap.Logger
	Config Config
}

// Sender is what the notifier needs of courier (*notifyclient.Client satisfies it).
type Sender interface {
	Notify(ctx context.Context, r notifyclient.Request) (notifyclient.Result, error)
}

// Tuning of the jobs.
const (
	// OperationsEvery is how often stale operations are marked and the posted ones completed.
	OperationsEvery = time.Minute
	// NotifyFrom is the local hour of the workspace from which notifications go out.
	NotifyFrom = 8
	// OverdueDays is how many days after the due date an overdue notification is still sent.
	OverdueDays = 7
	// DueSoonDays is how many days before the due date the first reminder goes out.
	DueSoonDays = 3
	// NotificationLogRetention is how long the claims are kept (longer than any period of an alert).
	NotificationLogRetention = 60 * 24 * time.Hour

	eventPage      = 200
	reconcilePage  = 100
	poisonAttempts = 5

	lockPoll      int64 = 7_449_001_001
	lockReconcile int64 = 7_449_001_002
)

// Worker runs the jobs.
type Worker struct {
	st     *store.Store
	fin    financeclient.Finance
	integ  integrationclient.Integration
	purger identityclient.Purger
	send   Sender
	notif  *notify.Notifier
	bus    *realtime.Bus
	log    *zap.Logger
	cfg    Config
	scope  []string
	fails  map[int64]int // consecutive failures of an event (a poison event is skipped after a few)
	ifails map[int64]int // the same for the changes of the integration service
	now    func() time.Time
}

// Option configures New.
type Option func(*Worker)

// WithSender replaces courier (tests): the worker builds its notifier on it, unless Deps has one.
func WithSender(s Sender) Option { return func(w *Worker) { w.send = s } }

// WithWorkspaces restricts every job to some workspaces (tests that share a database with other tests).
func WithWorkspaces(ids ...string) Option { return func(w *Worker) { w.scope = ids } }

// New builds a Worker; the zero intervals of the config get their defaults.
func New(deps Deps, opts ...Option) (*Worker, error) {
	if deps.Store == nil {
		return nil, errors.New("worker: no store")
	}
	log := deps.Log
	if log == nil {
		log = zap.NewNop()
	}
	w := &Worker{st: deps.Store, fin: deps.Finance, notif: deps.Notifier, bus: deps.Bus, log: log, cfg: deps.Config, fails: map[int64]int{}, ifails: map[int64]int{}, integ: deps.Integration, purger: deps.Purger, now: deps.Store.Now}
	if deps.Courier != nil {
		w.send = deps.Courier
	}
	for _, o := range opts {
		o(w)
	}
	// the notifier of main is shared with the service; without one the worker builds its own from the sender
	if w.notif == nil && w.send != nil {
		n, err := notify.New(deps.Store, w.send, log, notify.WithOrigin(deps.Config.WebOrigin))
		if err != nil {
			return nil, err
		}
		w.notif = n
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&w.cfg.GenerateEvery, time.Hour)
	def(&w.cfg.NotifyEvery, time.Hour)
	def(&w.cfg.FinancePollEvery, 30*time.Second)
	def(&w.cfg.ReconcileEvery, 24*time.Hour)
	def(&w.cfg.IntegrationPollEvery, 30*time.Second)
	def(&w.cfg.IntegrationReconcileEvery, 24*time.Hour)
	def(&w.cfg.KeyPurgeEvery, time.Hour)
	def(&w.cfg.UserPurgeEvery, 10*time.Minute)
	return w, nil
}

// Start runs the loops until ctx is done. It returns at once (each loop runs in its own goroutine).
func Start(ctx context.Context, deps Deps) {
	w, err := New(deps)
	if err != nil {
		deps.Log.Error("worker is not started", zap.Error(err))
		return
	}
	w.Start(ctx)
}

// Start runs the loops of w until ctx is done.
func (w *Worker) Start(ctx context.Context) {
	loop := func(name string, every time.Duration, fn func(context.Context) error, now bool) {
		opts := []gworker.EveryOption{gworker.EveryLogger(w.log.With(zap.String("job", name)))}
		if now {
			opts = append(opts, gworker.RunImmediately())
		}
		go gworker.Every(ctx, every, w.logged(name, fn), opts...)
	}
	// generation and the hand-over catch up at once on start (an offline worker has periods to generate)
	loop("generate", w.cfg.GenerateEvery, w.Generate, true)
	loop("owner_left", w.cfg.GenerateEvery, w.TransferOwners, true)
	loop("notify", w.cfg.NotifyEvery, w.Notify, false)
	if w.fin != nil {
		loop("finance_poll", w.cfg.FinancePollEvery, w.Poll, true)
		loop("finance_reconcile", w.cfg.ReconcileEvery, w.Reconcile, false)
	} else {
		w.log.Warn("no Finance client: the events and the reconciliation are off")
	}
	if w.integ != nil {
		loop("integration_poll", w.cfg.IntegrationPollEvery, w.PollIntegration, true)
		loop("integration_reconcile", w.cfg.IntegrationReconcileEvery, w.ReconcileIntegration, false)
	} else {
		w.log.Warn("no integration client: the invoices of providers are not imported")
	}
	loop("operations", OperationsEvery, w.Operations, false)
	loop("purge", w.cfg.KeyPurgeEvery, w.Purge, false)
	if w.cfg.OrphanSweepEvery > 0 {
		if w.st.HasDirectory() {
			loop("orphan_sweep", w.cfg.OrphanSweepEvery, w.SweepOrphans, false)
		} else {
			w.log.Warn("no workspace directory: the data of deleted workspaces is not swept")
		}
	}
	if w.purger != nil {
		loop("purge_users", w.cfg.UserPurgeEvery, w.PurgeUsers, false)
	} else {
		w.log.Warn("no identity client: the data of deleted accounts is not purged")
	}
}

// logged adds the timing and the outcome of a run to the log.
func (w *Worker) logged(name string, fn func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		start := time.Now()
		err := fn(ctx)
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		w.log.Debug("job done", zap.String("job", name), zap.Duration("took", time.Since(start)))
		return nil
	}
}

// exclusive runs fn only if no other replica holds the advisory lock id (held for the duration of fn).
func (w *Worker) exclusive(ctx context.Context, id int64, name string, fn func(context.Context) error) error {
	ran := false
	err := w.st.InTx(ctx, func(tx pgx.Tx) error {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, id).Scan(&ok); err != nil {
			return err
		}
		if !ok {
			return nil
		}
		ran = true
		return fn(ctx)
	})
	if err == nil && !ran {
		w.log.Debug("another replica runs this job", zap.String("job", name))
	}
	return err
}

// ---- 1. generation of the periods ----

// Generate generates the periods of every active template up to 30 days ahead of today (in the time zone of its
// workspace), catching up whatever an offline worker missed, at most 500 periods per template per run.
func (w *Worker) Generate(ctx context.Context) error {
	st, err := w.st.GeneratePeriods(ctx, w.scope)
	live.PublishAll(ctx, w.bus, live.EntityBills, st.Workspaces)
	if st.Created > 0 || st.Errors > 0 {
		w.log.Info("periods generated", zap.Int("templates", st.Templates), zap.Int("created", st.Created), zap.Int("locked", st.Locked), zap.Int("errors", st.Errors))
	}
	return err
}

// ---- 6. members who left ----

// TransferOwners hands the shared bills and templates of members who left to the owner of the workspace and pauses their
// personal templates.
func (w *Worker) TransferOwners(ctx context.Context) error {
	r, err := w.st.TransferDepartedOwners(ctx, w.scope)
	w.announceHandOver(ctx, r)
	if r.Bills+r.Templates+r.PausedTemplates > 0 {
		w.log.Info("work of departed members handed over", zap.Int("bills", r.Bills), zap.Int("templates", r.Templates), zap.Int("paused_templates", r.PausedTemplates))
	}
	return err
}

// ---- 5. operations ----

// Operations marks the operations PENDING for more than 15 minutes RECONCILIATION_REQUIRED and completes the ones
// Finance already posted.
func (w *Worker) Operations(ctx context.Context) error {
	stale, err1 := w.st.MarkStaleOperations(ctx)
	if len(stale) > 0 {
		w.log.Warn("operations need reconciliation", zap.Int("count", len(stale)))
		w.publishOps(ctx, stale)
		if w.notif != nil {
			w.notif.Stale(ctx, stale...)
		}
	}
	posted, err2 := w.st.CompleteFinancePosted(ctx, w.scope)
	live.PublishAll(ctx, w.bus, live.EntityBills, posted.Workspaces)
	if len(posted.Review) > 0 {
		w.publishOps(ctx, posted.Review)
		if w.notif != nil {
			w.notif.Stale(ctx, posted.Review...)
		}
	}
	if posted.Done > 0 {
		w.log.Info("posted operations completed", zap.Int("count", posted.Done))
	}
	return errors.Join(err1, err2)
}

func (w *Worker) publishOps(ctx context.Context, ops []store.StaleOperation) {
	wss := make([]string, 0, len(ops))
	for _, op := range ops {
		wss = append(wss, op.WorkspaceID)
	}
	live.PublishAll(ctx, w.bus, live.EntityBills, wss)
}

// ---- 7. purge ----

// Purge deletes the old idempotency keys, the old claims of the notification log and the old rows of the activity trail.
func (w *Worker) Purge(ctx context.Context) error {
	keys, err1 := w.st.PurgeIdempotencyKeys(ctx)
	logs, err2 := w.st.PurgeNotificationLog(ctx, NotificationLogRetention)
	var trail int64
	var err3 error
	if w.cfg.AuditRetention > 0 {
		trail, err3 = w.st.PurgeAudit(ctx, w.cfg.AuditRetention)
	}
	if keys+logs+trail > 0 {
		w.log.Info("purged", zap.Int64("idempotency_keys", keys), zap.Int64("notification_log", logs), zap.Int64("audit", trail))
	}
	return errors.Join(err1, err2, err3)
}

// ---- 2. notifications ----

// phase says which reminder a bill is due for on `today`: due_soon in the three days before the due date, due_today on
// it, overdue in the seven days after it, nothing otherwise (a bill due before today never gets due_soon or due_today,
// one overdue for longer than a week is only shown in the app).
func phase(due, today time.Time) string {
	d := int(due.Sub(today).Hours() / 24)
	switch {
	case d >= 1 && d <= DueSoonDays:
		return "due_soon"
	case d == 0:
		return "due_today"
	case d < 0 && d >= -OverdueDays:
		return "overdue"
	}
	return ""
}

// Notify sends the reminders of the bills that are due: per workspace, from 08:00 local time (the first run after it),
// to the owner and, for a shared bill, the assignee (members only). Each alert is claimed before it is sent
// (key billing:<workspace>:<bill>:<due>:<state>), so the second run, another replica or a restart sends nothing again.
func (w *Worker) Notify(ctx context.Context) error {
	if w.notif == nil {
		return nil
	}
	now := w.now()
	wss, err := w.st.NotifyWorkspaces(ctx, w.scope, now)
	if err != nil {
		return err
	}
	var errs []error
	for _, ws := range wss {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !w.notif.Enabled(ctx, ws, notify.KindDue) {
			continue
		}
		tz, err := w.st.Timezone(ctx, ws)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		loc, err := time.LoadLocation(tz)
		if err != nil {
			loc, _ = time.LoadLocation(store.DefaultTimezone)
		}
		if now.In(loc).Hour() < NotifyFrom {
			continue
		}
		today, err := w.st.TodayOf(ctx, ws)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		bills, err := w.st.DueBills(ctx, ws, today)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, b := range bills {
			if err := w.notifyBill(ctx, b, today); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (w *Worker) notifyBill(ctx context.Context, b store.DueBill, today time.Time) error {
	ph := phase(b.DueOn, today)
	if ph == "" || len(b.Recipients) == 0 {
		return nil
	}
	event, state := map[string]string{"due_soon": notify.TypeDueSoon, "due_today": notify.TypeDueToday, "overdue": notify.TypeOverdue}[ph], ph
	data := map[string]string{
		"workspace": b.WorkspaceName, "bill": b.Name, "direction": b.Direction, "amount": notify.Money(b.Amount, b.Currency),
		"due_on": b.DueOn.Format("2006-01-02"), "link": w.notif.Link(b.WorkspaceID, "/bills/"+b.ID),
		"amount_minor": strconv.FormatInt(b.Amount, 10), "currency": b.Currency,
	}
	if b.Counterparty != "" {
		data["counterparty"] = b.Counterparty
	}
	if b.Paid > 0 {
		// partly paid: remind of what is left, once per phase
		event, state = notify.TypePartiallyPaid, "partially_paid"
		data["remaining"] = notify.Money(b.Amount-b.Paid, b.Currency)
		data["remaining_minor"] = strconv.FormatInt(b.Amount-b.Paid, 10)
		data["paid"] = notify.Money(b.Paid, b.Currency)
	}
	key := "billing:" + b.WorkspaceID + ":" + b.ID + ":" + b.DueOn.Format("2006-01-02") + ":" + state
	// Locale is left empty: courier uses the language of each recipient (the override is for raw addresses only)
	return w.notif.Send(ctx, b.WorkspaceID, key, ph, notifyclient.Request{EventType: event, UserIDs: b.Recipients, Data: data})
}

// announceHandOver tells the devices what the hand-over of the work of departed members changed and the new holders
// that it is theirs now (no actor: a job did it).
func (w *Worker) announceHandOver(ctx context.Context, r store.OwnerHandOver) {
	var bills, templates []string
	for _, h := range r.Handed {
		if h.Bill {
			bills = append(bills, h.WorkspaceID)
		} else {
			templates = append(templates, h.WorkspaceID)
		}
	}
	live.PublishAll(ctx, w.bus, live.EntityBills, bills)
	// a paused personal template shows in the list of templates too
	live.PublishAll(ctx, w.bus, live.EntityTemplates, append(templates, r.Workspaces...))
	if w.notif == nil {
		return
	}
	for _, h := range r.Handed {
		to := []string{h.Owner}
		if h.Owner == h.OldOwner {
			to = nil // only the assignee was gone: the owner has it already
		}
		if h.Assignee != h.OldAssignee {
			to = append(to, h.Assignee)
		}
		w.notif.Assigned(ctx, notify.Assignment{WorkspaceID: h.WorkspaceID, Template: !h.Bill, ID: h.ID, Name: h.Name, Direction: h.Direction,
			Currency: h.Currency, Amount: h.Amount, Version: h.Version, To: to})
	}
}

// ---- 3. the Finance poll ----

// Poll reads the events of Finance after the cursor and applies them (only those of a BILL_PAYMENT source). When the
// cursor cannot be trusted (events purged after it, or a Finance database that was reset) it runs the full
// reconciliation instead. Only one replica polls at a time.
func (w *Worker) Poll(ctx context.Context) error {
	if w.fin == nil {
		return nil
	}
	return w.exclusive(ctx, lockPoll, "finance_poll", w.poll)
}

func (w *Worker) poll(ctx context.Context) error {
	cursor, err := w.st.FinanceCursor(ctx)
	if err != nil {
		return err
	}
	for {
		resp, err := w.fin.ListTransactionEvents(ctx, cursor, eventPage)
		if err != nil {
			return err
		}
		if cursor < resp.GetMinAvailableId()-1 || cursor > resp.GetMaxAvailableId() {
			w.log.Warn("finance cursor lost: full reconciliation", zap.Int64("cursor", cursor),
				zap.Int64("min_available_id", resp.GetMinAvailableId()), zap.Int64("max_available_id", resp.GetMaxAvailableId()))
			// the maximum is remembered BEFORE the pages are read: what happens meanwhile is read by the next poll
			return w.fullReconcile(ctx, resp.GetMaxAvailableId(), true)
		}
		for _, ev := range resp.GetEvents() {
			if err := w.applyEvent(ctx, ev); err != nil {
				return err
			}
			cursor = ev.GetId()
			if err := w.st.SetFinanceCursor(ctx, cursor); err != nil {
				return err
			}
		}
		if len(resp.GetEvents()) < eventPage {
			return nil
		}
	}
}

func (w *Worker) applyEvent(ctx context.Context, ev *financev1.TransactionEvent) error {
	var kind store.FinanceKind
	switch ev.GetKind() {
	case financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_CREATED:
		kind = store.FinanceCreated
	case financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_VOIDED:
		kind = store.FinanceVoided
	case financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_RESTORED:
		kind = store.FinanceRestored
	default:
		return nil
	}
	if ev.GetSource().GetType() != store.SourceBillPayment {
		return nil
	}
	ap, err := w.st.ApplyFinance(ctx, kind, ev.GetSource(), ev.GetSnapshot())
	if err != nil {
		w.fails[ev.GetId()]++
		if w.fails[ev.GetId()] >= poisonAttempts {
			w.log.Error("finance event skipped after repeated failures", zap.Int64("event", ev.GetId()), zap.Error(err))
			delete(w.fails, ev.GetId())
			return nil
		}
		return fmt.Errorf("event %d: %w", ev.GetId(), err)
	}
	delete(w.fails, ev.GetId())
	w.logOutcome(ev.GetId(), kind, ap.Outcome)
	w.announce(ctx, ap)
	if ap.Outcome == store.OutcomeOrphan {
		w.reportOrphan(ctx, ev.GetSource().GetId(), ev.GetSnapshot())
	}
	return nil
}

// announce tells what ApplyFinance changed: the devices of the workspace read again, and the people of the bill hear of a
// payment that needs a decision (or was removed in Finance).
func (w *Worker) announce(ctx context.Context, ap store.Applied) {
	if ap.Outcome == store.OutcomeNoop || ap.Outcome == store.OutcomeOrphan {
		return // an orphan changes nothing of ours
	}
	live.Publish(ctx, w.bus, ap.WorkspaceID, live.EntityBills)
	if w.notif != nil {
		w.notif.Applied(ctx, ap)
	}
}

func (w *Worker) logOutcome(id int64, kind store.FinanceKind, out store.Outcome) {
	if out != store.OutcomeNoop {
		w.log.Info("finance state applied", zap.Int64("event", id), zap.String("kind", string(kind)), zap.String("outcome", string(out)))
	}
}

// reportOrphan records (once) a Finance transaction of a BILL_PAYMENT source that billing has no payment or operation
// for. It never changes anything in Finance.
func (w *Worker) reportOrphan(ctx context.Context, paymentID string, snap *financev1.TransactionSnapshot) {
	w.log.Warn("orphan finance transaction", zap.String("payment_id", paymentID), zap.String("transaction_id", snap.GetTransactionId()), zap.String("workspace", snap.GetWorkspaceId()))
	if snap.GetWorkspaceId() == "" {
		return
	}
	if _, err := w.st.AuditOrphanOnce(ctx, snap.GetWorkspaceId(), paymentID, snap.GetTransactionId()); err != nil {
		w.log.Warn("audit orphan", zap.String("payment_id", paymentID), zap.Error(err))
	}
}

// ---- full reconciliation ----

// fullReconcile pages through every valid payment (and those waiting for a review) and every open operation of the
// scope, asks Finance for the transactions of their sources in batches of 100, and applies what it says with the same
// ApplyFinanceState the events use. With setCursor it then moves the cursor to maxID, the maximum read BEFORE the pages
// (the daily run leaves the cursor alone). Applying is idempotent, so an event the poll applies meanwhile changes nothing.
func (w *Worker) fullReconcile(ctx context.Context, maxID int64, setCursor bool) error {
	after := ""
	applied := 0
	for {
		ids, err := w.st.ReconcileTargetsIn(ctx, w.scope, after, reconcilePage)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		list, err := w.fin.ListTransactionsBySource(ctx, store.SourceBillPayment, ids)
		if err != nil {
			return fmt.Errorf("list transactions by source: %w", err) // never apply "missing" for a Finance that did not answer
		}
		snaps := map[string]*financev1.TransactionSnapshot{}
		for _, t := range list {
			snaps[t.GetSource().GetId()] = t.GetSnapshot()
		}
		for _, id := range ids {
			ap, err := w.st.ApplyFinance(ctx, store.FinanceState, &financev1.TransactionSource{Type: store.SourceBillPayment, Id: id}, snaps[id])
			if err != nil {
				return fmt.Errorf("reconcile payment %s: %w", id, err)
			}
			if ap.Outcome != store.OutcomeNoop {
				applied++
				w.logOutcome(0, store.FinanceState, ap.Outcome)
				w.announce(ctx, ap)
			}
		}
		after = ids[len(ids)-1]
		if len(ids) < reconcilePage {
			break
		}
	}
	if setCursor {
		if err := w.st.SetFinanceCursor(ctx, maxID); err != nil {
			return err
		}
	}
	w.log.Info("finance reconciled", zap.Int("changed", applied), zap.Bool("cursor_set", setCursor), zap.Int64("max_available_id", maxID))
	return nil
}

// ---- 4. the daily reconciliation ----

// Reconcile is the safety net, run once a day: a full reconciliation (cursor untouched), the detection of orphan
// transactions (audit and warning only, nothing is deleted) and the repair of paid_minor against the SUM of the payments.
func (w *Worker) Reconcile(ctx context.Context) error {
	var errs []error
	if w.fin != nil {
		err := w.exclusive(ctx, lockReconcile, "finance_reconcile", func(ctx context.Context) error {
			top, err := w.maxEventID(ctx)
			if err != nil {
				return err
			}
			if err := w.fullReconcile(ctx, top, false); err != nil {
				return err
			}
			return w.detectOrphans(ctx)
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	n, err := w.st.RepairPaid(ctx, w.scope)
	if n > 0 {
		w.log.Warn("paid_minor repaired", zap.Int("bills", n))
	}
	errs = append(errs, err)
	return errors.Join(errs...)
}

func (w *Worker) maxEventID(ctx context.Context) (int64, error) {
	resp, err := w.fin.ListTransactionEvents(ctx, 0, 1)
	if err != nil {
		return 0, err
	}
	return resp.GetMaxAvailableId(), nil
}

// detectOrphans reads the events Finance still has and reports the transactions of a BILL_PAYMENT source that billing
// knows nothing about (no payment, no operation) and that are still active.
func (w *Worker) detectOrphans(ctx context.Context) error {
	resp, err := w.fin.ListTransactionEvents(ctx, 0, 1)
	if err != nil {
		return err
	}
	cursor := resp.GetMinAvailableId() - 1
	if cursor < 0 {
		cursor = 0
	}
	suspects := map[string]*financev1.TransactionSnapshot{}
	for {
		resp, err := w.fin.ListTransactionEvents(ctx, cursor, eventPage)
		if err != nil {
			return err
		}
		for _, ev := range resp.GetEvents() {
			cursor = ev.GetId()
			id := ev.GetSource().GetId()
			if ev.GetKind() != financev1.TransactionEventKind_TRANSACTION_EVENT_KIND_CREATED || ev.GetSource().GetType() != store.SourceBillPayment || id == "" {
				continue
			}
			known, err := w.st.HasPaymentOrOperation(ctx, id)
			if err != nil {
				return err
			}
			if !known {
				suspects[id] = ev.GetSnapshot()
			}
		}
		if len(resp.GetEvents()) < eventPage {
			break
		}
	}
	ids := make([]string, 0, len(suspects))
	for id := range suspects {
		ids = append(ids, id)
	}
	for len(ids) > 0 {
		n := min(len(ids), reconcilePage)
		batch := ids[:n]
		ids = ids[n:]
		list, err := w.fin.ListTransactionsBySource(ctx, store.SourceBillPayment, batch)
		if err != nil {
			return err
		}
		for _, t := range list {
			if !t.GetSnapshot().GetActive() {
				continue // voided since: no money is there to be lost
			}
			snap := t.GetSnapshot()
			if snap.GetWorkspaceId() == "" {
				snap.WorkspaceId = suspects[t.GetSource().GetId()].GetWorkspaceId()
			}
			w.reportOrphan(ctx, t.GetSource().GetId(), snap)
		}
	}
	return nil
}

// ---- 7. data of workspaces that no longer exist ----

// SweepOrphans removes what billing still holds for workspaces the workspace service does not know any more (a page
// that was open when its workspace was deleted, a delete that stopped half way). Without a workspace directory it does
// nothing. Safe on several replicas (idempotent deletes).
func (w *Worker) SweepOrphans(ctx context.Context) error {
	res, err := w.st.SweepOrphans(ctx, w.scope)
	if len(res.Removed) > 0 {
		w.log.Warn("data of deleted workspaces removed", zap.Int("checked", res.Checked), zap.Strings("workspaces", res.Removed))
	} else if err == nil {
		w.log.Info("orphan sweep done", zap.Int("checked", res.Checked), zap.Int("removed", 0))
	}
	return err
}
