// Package store is the PostgreSQL access of the billing service and the home of its business rules. The schema lives
// in the db-migration repository (billing_* tables, V74). Every rule that must hold together (the amount of a bill, its
// payments, the adjustments, the reservation of a payment in flight) is written in ONE database transaction under the
// lock of the bill row; the calls to Finance are made outside any transaction and never while a lock is held.
//
// The store reads only billing_* tables: who belongs to a workspace and how it is called come from the workspace
// service (workspaceclient.Directory), names of users from identity (identityclient.Directory). It returns the protobuf messages of billing.v1 directly
// and apperror errors (gRPC codes with stable reasons, see reasons.go).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/financeclient"
	"github.com/huponx/gocommon/idempotency"
	"github.com/huponx/gocommon/identityclient"
	"github.com/huponx/gocommon/recurrence"
	"github.com/huponx/gocommon/workspaceclient"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
)

// Limits and the sizes of things.
const (
	// IdempotencyTTL is how long an idempotency key is kept.
	IdempotencyTTL = 7 * 24 * time.Hour
	// DefaultTimezone is the time zone of a workspace nobody configured.
	DefaultTimezone = "Asia/Ho_Chi_Minh"
	// SourceBillPayment is the source type of the Finance transaction of a payment.
	SourceBillPayment = "BILL_PAYMENT"
	// StaleOperationAfter is how long an operation may stay PENDING before it needs reconciliation.
	StaleOperationAfter = 15 * time.Minute
	// MaxBackfillMonths is how far back a template may start.
	MaxBackfillMonths = 24
	// GenerateHorizonDays is how far ahead the periods of a template are generated.
	GenerateHorizonDays = 30
	// GenerateBatch is the most periods generated for one template in one run.
	GenerateBatch = 500
)

// openOps are the operation states that hold a reservation on a bill.
const openOps = `('PENDING', 'FINANCE_POSTED', 'RECONCILIATION_REQUIRED')`

// payNamespace derives the idempotency key Finance sees from the id of an operation (UUIDv5).
var payNamespace = uuid.MustParse("6f1c3a52-9d0e-4b8e-8f0a-5a1c2b7d9e41")

// Actor is the caller inside a workspace: who, with which role. The service fills it from the token and the
// membership check.
type Actor struct {
	WorkspaceID string
	UserID      string
	Role        workspaceclient.Role
	Kind        workspaceclient.Kind
}

// Manager reports whether the caller is the owner or an admin of the workspace.
func (a Actor) Manager() bool {
	return a.Role == workspaceclient.Owner || a.Role == workspaceclient.Admin
}

// Store wraps the pool.
type Store struct {
	pool *pgxpool.Pool
	now  func() time.Time
	idem *idempotency.Store
	fin  financeclient.Finance
	// dir reads workspaces and their members; users reads names of identity users (nil: names are unknown).
	dir   workspaceclient.Directory
	users identityclient.Directory
}

// New connects and pings.
func New(ctx context.Context, url string) (*Store, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: %w", err)
	}
	return NewFromPool(pool), nil
}

// NewFromPool wraps an existing pool (tests).
func NewFromPool(pool *pgxpool.Pool) *Store {
	idem, err := idempotency.New(pool, "billing_idempotency_keys")
	if err != nil {
		panic(err) // the table name is a constant
	}
	return &Store{pool: pool, now: time.Now, idem: idem}
}

// SetFinance sets the client of Finance: the calls of the user (accounts, categories, the transaction of a payment)
// use the token of the request, the events and the reconciliation the token of the service.
func (s *Store) SetFinance(f financeclient.Finance) { s.fin = f }

// SetDirectory sets the client that reads workspaces (name, members) from the workspace service (service token, role
// workspace_directory_reader).
func (s *Store) SetDirectory(d workspaceclient.Directory) { s.dir = d }

// SetUsers sets the client that reads users from identity (service token, role user_directory).
func (s *Store) SetUsers(u identityclient.Directory) { s.users = u }

// SetClock replaces the clock (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Ping is the readiness check.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

// Close releases the pool.
func (s *Store) Close() { s.pool.Close() }

// Pool returns the pool (tests and the worker).
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// Now is the clock of the store.
func (s *Store) Now() time.Time { return s.now() }

// InTx runs fn in a database transaction (for the worker, which locks the rows it works on itself).
func (s *Store) InTx(ctx context.Context, fn func(tx pgx.Tx) error) error { return s.tx(ctx, fn) }

// tx runs fn in a database transaction.
func (s *Store) tx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return wrapDB(pgx.BeginFunc(ctx, s.pool, fn))
}

// querier is what pgx.Tx and the pool share.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// wrapDB turns the errors of the database that mean something to a client into apperror errors.
func wrapDB(err error) error {
	if err == nil {
		return nil
	}
	var ae *apperror.Error
	if errors.As(err, &ae) {
		return err
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return apperror.AlreadyExists("already exists").WithReason(ReasonConflict)
		case "23514":
			return apperror.InvalidArgument(pe.Message).WithReason(ReasonInvalidField, "field", pe.ConstraintName, "rule", "check")
		case "40001", "40P01":
			return apperror.Wrap(codes.Aborted, "conflicting update, retry", err)
		}
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return apperror.NotFound("not found")
	}
	return err
}

func isUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// ---- errors ----

// fieldErr is the error of a field that is missing or out of range.
func fieldErr(field, rule string) *apperror.Error {
	return apperror.InvalidArgument(field+": "+rule).WithReason(ReasonInvalidField, "field", field, "rule", rule)
}

func invalidR(reason, msg string, kv ...string) *apperror.Error {
	return apperror.InvalidArgument(msg).WithReason(reason, kv...)
}

func precond(reason, msg string, kv ...string) *apperror.Error {
	return apperror.FailedPrecondition(msg).WithReason(reason, kv...)
}

func notFoundR(reason, msg string) *apperror.Error {
	return apperror.NotFound(msg).WithReason(reason)
}

func denied(reason, msg string, kv ...string) *apperror.Error {
	return apperror.PermissionDenied(msg).WithReason(reason, kv...)
}

// stale is the error of an update whose expected_version is not the current one.
func stale(current int64) *apperror.Error {
	return apperror.Wrap(codes.Aborted, "changed by someone else", errors.New("stale version")).
		WithReason(ReasonStale, "current_version", fmt.Sprint(current))
}

func checkVersion(expected, current int64) error {
	if expected <= 0 {
		return fieldErr("expected_version", "required")
	}
	if expected != current {
		return stale(current)
	}
	return nil
}

// ---- small helpers ----

const dateLayout = "2006-01-02"

func parseDate(field, v string) (time.Time, error) {
	t, err := time.Parse(dateLayout, v)
	if err != nil {
		return time.Time{}, fieldErr(field, "must be a date YYYY-MM-DD")
	}
	return t, nil
}

func fmtDate(t time.Time) string { return t.Format(dateLayout) }

// nz is the NULL of an empty string.
func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func checkUUID(field, v string) error {
	if _, err := uuid.Parse(v); err != nil {
		return fieldErr(field, "must be a UUID")
	}
	return nil
}

func maxLen(field, v string, n int) error {
	if len([]rune(v)) > n {
		return fieldErr(field, fmt.Sprintf("at most %d characters", n))
	}
	return nil
}

// ---- idempotency ----

// Result is what an idempotent write keeps to answer a replay: the ids it made.
type Result map[string]string

// idem runs a write at most once per (workspace, user, key); an empty key runs it once without recording anything (for
// the writes that are naturally repeatable). fn gets the transaction and returns the ids to keep.
func (s *Store) idempotent(ctx context.Context, a Actor, key, rpc string, req proto.Message, required bool,
	fn func(tx pgx.Tx) (Result, error)) (Result, bool, error) {
	if key == "" {
		if required {
			return nil, false, fieldErr("idempotency_key", "required")
		}
		var res Result
		err := s.tx(ctx, func(tx pgx.Tx) error {
			var err error
			res, err = fn(tx)
			return err
		})
		return res, false, err
	}
	hash, err := idempotency.HashProto(req)
	if err != nil {
		return nil, false, err
	}
	k := idempotency.Key{WorkspaceID: a.WorkspaceID, UserID: a.UserID, Key: key, RPC: rpc, RequestHash: hash}
	if err := k.Validate(); err != nil {
		return nil, false, fieldErr("idempotency_key", "must be a UUID")
	}
	res, replayed, err := idempotency.DoJSON(ctx, s.idem, k, func(tx pgx.Tx) (Result, error) { return fn(tx) })
	return res, replayed, wrapDB(err)
}

// PurgeIdempotencyKeys deletes the keys older than IdempotencyTTL and returns how many.
func (s *Store) PurgeIdempotencyKeys(ctx context.Context) (int64, error) {
	n, err := s.idem.Purge(ctx, IdempotencyTTL)
	return n, wrapDB(err)
}

// ---- audit ----

// audit writes one row of the activity trail inside the transaction of the change.
func audit(ctx context.Context, q querier, workspaceID, actorID, billID, templateID, action string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	raw, _ := json.Marshal(detail)
	_, err := q.Exec(ctx, `INSERT INTO billing_audit (workspace_id, bill_id, template_id, actor_id, action, detail)
		VALUES ($1, $2, $3, $4, $5, $6)`, workspaceID, nz(billID), nz(templateID), nz(actorID), action, raw)
	return err
}

// ---- workspace ----

// isMember reports whether the user belongs to the workspace.
// The workspace service is asked (never a table of it).
func (s *Store) isMember(ctx context.Context, workspaceID, userID string) (bool, error) {
	if s.dir == nil {
		return false, errors.New("billing store: the workspace directory is not set")
	}
	ok, _, err := s.dir.IsMember(ctx, workspaceID, userID)
	return ok, err
}

// requireMember refuses a user who is not a member (an assignee, a new owner).
func (s *Store) requireMember(ctx context.Context, workspaceID, userID string) error {
	if err := checkUUID("user_id", userID); err != nil {
		return err
	}
	ok, err := s.isMember(ctx, workspaceID, userID)
	if err != nil {
		return err
	}
	if !ok {
		return invalidR(ReasonNotMember, "the user is not a member of the workspace", "user_id", userID)
	}
	return nil
}

// ---- settings and the date of today ----

// Timezone returns the time zone of a workspace. The first read stores the default one.
func (s *Store) Timezone(ctx context.Context, workspaceID string) (string, error) {
	return s.timezone(ctx, s.pool, workspaceID)
}

func (s *Store) timezone(ctx context.Context, q querier, workspaceID string) (string, error) {
	var tz string
	err := q.QueryRow(ctx, `SELECT timezone FROM billing_workspace_settings WHERE workspace_id = $1`, workspaceID).Scan(&tz)
	if err == nil {
		return tz, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", wrapDB(err)
	}
	if _, err := q.Exec(ctx, `INSERT INTO billing_workspace_settings (workspace_id, timezone) VALUES ($1, $2) ON CONFLICT DO NOTHING`, workspaceID, DefaultTimezone); err != nil {
		return "", wrapDB(err)
	}
	if err := q.QueryRow(ctx, `SELECT timezone FROM billing_workspace_settings WHERE workspace_id = $1`, workspaceID).Scan(&tz); err != nil {
		return "", wrapDB(err)
	}
	return tz, nil
}

// TodayOf is the civil date today in the time zone of the workspace.
func (s *Store) TodayOf(ctx context.Context, workspaceID string) (time.Time, error) {
	return s.todayOf(ctx, s.pool, workspaceID)
}

func (s *Store) todayOf(ctx context.Context, q querier, workspaceID string) (time.Time, error) {
	tz, err := s.timezone(ctx, q, workspaceID)
	if err != nil {
		return time.Time{}, err
	}
	d, err := recurrence.Today(s.now(), tz)
	if err != nil {
		d, _ = recurrence.Today(s.now(), DefaultTimezone)
	}
	return d, nil
}

// monthBounds returns the first day of a month "YYYY-MM" and of the next one.
func monthBounds(month string) (from, to time.Time, err error) {
	t, e := time.Parse("2006-01", month)
	if e != nil {
		return from, to, invalidR(ReasonInvalidFilter, "month must be YYYY-MM", "field", "month", "value", month)
	}
	return t, t.AddDate(0, 1, 0), nil
}

func trim(s string) string { return strings.TrimSpace(s) }
