// Package service is the gRPC implementation of BillingService. It is thin: it takes the user of the token, checks the
// membership of the workspace with the workspace service (gocommon/workspaceclient) and hands the request to the store,
// which holds the rules. A write that succeeded is published to the devices of the workspace.
package service

import (
	"context"

	"github.com/google/uuid"
	"github.com/huponx/billing/internal/live"
	"github.com/huponx/billing/internal/notify"
	"github.com/huponx/billing/internal/store"
	"github.com/huponx/gocommon/apperror"
	"github.com/huponx/gocommon/authn"
	"github.com/huponx/gocommon/grpcserver"
	"github.com/huponx/gocommon/realtime"
	"github.com/huponx/gocommon/workspaceclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
)

// Permissions is the rule of every method, read from the authz.v1.rule options of billing.proto. It is deny by default:
// an RPC without a rule is closed, and TestCoverage fails the build for it.
var Permissions = grpcserver.PermissionsFromProto(billingv1.File_billing_v1_billing_proto, billingv1.File_billing_v1_permissions_proto)

// Service implements billingv1.BillingServiceServer.
type Service struct {
	billingv1.UnimplementedBillingServiceServer
	st      *store.Store
	members workspaceclient.Requirer
	bus     *realtime.Bus    // nil: no realtime, the service works as before
	notif   *notify.Notifier // nil: no notifications
}

// Option changes the service.
type Option func(*Service)

// WithBus makes the service publish every committed change of a workspace.
func WithBus(b *realtime.Bus) Option { return func(s *Service) { s.bus = b } }

// WithNotifier makes the service tell people what happened to them (a bill given to them), after the commit.
func WithNotifier(n *notify.Notifier) Option { return func(s *Service) { s.notif = n } }

// New builds the service.
func New(st *store.Store, members workspaceclient.Requirer, opts ...Option) *Service {
	s := &Service{st: st, members: members}
	for _, o := range opts {
		o(s)
	}
	return s
}

// actor checks the caller is a member of the workspace.
func (s *Service) actor(ctx context.Context, workspaceID string) (store.Actor, error) {
	user, err := authn.RequireUser(ctx)
	if err != nil {
		return store.Actor{}, err
	}
	m, err := s.members.Require(ctx, workspaceID)
	if err != nil {
		return store.Actor{}, err
	}
	return store.Actor{WorkspaceID: workspaceID, UserID: user, Role: m.Role, Kind: m.Kind}, nil
}

// withWorkspace is what every read RPC does: the actor, then the store method of the same name.
func withWorkspace[Req interface{ GetWorkspaceId() string }, Resp any](ctx context.Context, s *Service, req Req,
	fn func(context.Context, store.Actor, Req) (Resp, error)) (Resp, error) {
	a, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		var zero Resp
		return zero, err
	}
	return fn(ctx, a, req)
}

// What a change touched (the hint of an event; the message lives in package live, the worker publishes it too).
const (
	EntityBills     = live.EntityBills
	EntityTemplates = live.EntityTemplates
	EntitySettings  = live.EntitySettings
)

// publish tells the devices of a workspace that something changed. It runs after the commit.
func (s *Service) publish(ctx context.Context, workspaceID, entity string) {
	live.Publish(ctx, s.bus, workspaceID, entity)
}

// withWorkspaceWrite is withWorkspace for a write RPC: when it succeeds, the store has committed and the workspace is
// told what changed.
func withWorkspaceWrite[Req interface{ GetWorkspaceId() string }, Resp any](ctx context.Context, s *Service, req Req, entity string,
	fn func(context.Context, store.Actor, Req) (Resp, error)) (Resp, error) {
	a, err := s.actor(ctx, req.GetWorkspaceId())
	if err != nil {
		var zero Resp
		return zero, err
	}
	resp, err := fn(ctx, a, req)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), entity)
	}
	return resp, err
}

// StreamEvents tells a device when anything of the workspace changes: `ready` first (the subscription is in place, so
// nothing between it and the device's reads is lost), then an event per change and a heartbeat.
func (s *Service) StreamEvents(req *billingv1.StreamEventsRequest, stream billingv1.BillingService_StreamEventsServer) error {
	ctx := stream.Context()
	if _, err := s.actor(ctx, req.GetWorkspaceId()); err != nil {
		return err
	}
	events, err := realtime.Subscribe[live.Event](ctx, s.bus, live.Topic(req.GetWorkspaceId()))
	if err != nil {
		return realtime.ErrUnavailable()
	}
	if err := stream.Send(&billingv1.StreamEventsResponse{Ready: true}); err != nil {
		return err
	}
	return realtime.Relay(ctx, events,
		func(ev live.Event) error { return stream.Send(&billingv1.StreamEventsResponse{Entity: ev.Entity}) },
		func() error { return stream.Send(&billingv1.StreamEventsResponse{Heartbeat: true}) })
}

// ---- bills ----

func (s *Service) ListBills(ctx context.Context, req *billingv1.ListBillsRequest) (*billingv1.ListBillsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListBills)
}

func (s *Service) GetBill(ctx context.Context, req *billingv1.GetBillRequest) (*billingv1.GetBillResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetBill)
}

func (s *Service) CreateBill(ctx context.Context, req *billingv1.CreateBillRequest) (*billingv1.CreateBillResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBills, s.st.CreateBill)
}

// UpdateBill tells the new assignee when the assignee changed.
func (s *Service) UpdateBill(ctx context.Context, req *billingv1.UpdateBillRequest) (*billingv1.UpdateBillResponse, error) {
	var before string
	if s.notif != nil && req.GetAssigneeId() != "" {
		before = s.assigneeOfBill(ctx, req.GetWorkspaceId(), req.GetBillId())
	}
	resp, err := withWorkspaceWrite(ctx, s, req, EntityBills, s.st.UpdateBill)
	if err == nil && before != "" && resp.GetBill().GetAssigneeId() != before {
		s.assigned(ctx, req.GetWorkspaceId(), billAssignment(resp.GetBill()), resp.GetBill().GetAssigneeId())
	}
	return resp, err
}

func (s *Service) UpdateBillItems(ctx context.Context, req *billingv1.UpdateBillItemsRequest) (*billingv1.UpdateBillItemsResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBills, s.st.UpdateBillItems)
}

func (s *Service) SkipBill(ctx context.Context, req *billingv1.SkipBillRequest) (*billingv1.SkipBillResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBills, s.st.SkipBill)
}

func (s *Service) CancelBill(ctx context.Context, req *billingv1.CancelBillRequest) (*billingv1.CancelBillResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBills, s.st.CancelBill)
}

func (s *Service) TransferBillOwner(ctx context.Context, req *billingv1.TransferBillOwnerRequest) (*billingv1.TransferBillOwnerResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityBills, s.st.TransferBillOwner)
	if err == nil {
		s.assigned(ctx, req.GetWorkspaceId(), billAssignment(resp.GetBill()), resp.GetBill().GetOwnerId())
	}
	return resp, err
}

// CountOwnedBills is asked by the workspace service as itself (the role billing_member_reader), not on behalf of a user,
// so there is no membership to check: the permission billing:member:read is the guard.
func (s *Service) CountOwnedBills(ctx context.Context, req *billingv1.CountOwnedBillsRequest) (*billingv1.CountOwnedBillsResponse, error) {
	if req.GetWorkspaceId() == "" || req.GetUserId() == "" {
		return nil, apperror.InvalidArgument("workspace_id and user_id are required").WithReason(store.ReasonInvalidField, "field", "workspace_id", "rule", "required")
	}
	return s.st.CountOwnedBills(ctx, req.GetWorkspaceId(), req.GetUserId())
}

// ResetWorkspaceData is called by the workspace service as itself (the role billing_workspace_resetter), outside any
// workspace: the workspace service has checked that the caller owns a personal workspace, and the permission
// billing:workspace:reset is the guard. Idempotent.
func (s *Service) ResetWorkspaceData(ctx context.Context, req *billingv1.ResetWorkspaceDataRequest) (*billingv1.ResetWorkspaceDataResponse, error) {
	id := req.GetWorkspaceId()
	if _, err := uuid.Parse(id); err != nil {
		return nil, apperror.InvalidArgument("workspace_id must be a uuid").WithReason(store.ReasonInvalidField, "field", "workspace_id", "rule", "uuid")
	}
	clear := s.st.ResetWorkspace
	if req.GetRemove() { // the workspace is being deleted: the settings go too
		clear = s.st.DeleteWorkspace
	}
	if err := clear(ctx, id); err != nil {
		return nil, err
	}
	s.publish(ctx, id, EntityBills)
	s.publish(ctx, id, EntityTemplates)
	return &billingv1.ResetWorkspaceDataResponse{}, nil
}

// ---- payments ----

func (s *Service) RecordPayment(ctx context.Context, req *billingv1.RecordPaymentRequest) (*billingv1.RecordPaymentResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBills, s.st.RecordPayment)
}

func (s *Service) VoidPayment(ctx context.Context, req *billingv1.VoidPaymentRequest) (*billingv1.VoidPaymentResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBills, s.st.VoidPayment)
}

func (s *Service) ResolvePayment(ctx context.Context, req *billingv1.ResolvePaymentRequest) (*billingv1.ResolvePaymentResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBills, s.st.ResolvePayment)
}

func (s *Service) ListPayments(ctx context.Context, req *billingv1.ListPaymentsRequest) (*billingv1.ListPaymentsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListPayments)
}

func (s *Service) ListPaymentOperations(ctx context.Context, req *billingv1.ListPaymentOperationsRequest) (*billingv1.ListPaymentOperationsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListPaymentOperations)
}

func (s *Service) ListReviews(ctx context.Context, req *billingv1.ListReviewsRequest) (*billingv1.ListReviewsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListReviews)
}

// ---- adjustments ----

func (s *Service) AdjustBill(ctx context.Context, req *billingv1.AdjustBillRequest) (*billingv1.AdjustBillResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBills, s.st.AdjustBill)
}

func (s *Service) ReverseAdjustment(ctx context.Context, req *billingv1.ReverseAdjustmentRequest) (*billingv1.ReverseAdjustmentResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityBills, s.st.ReverseAdjustment)
}

func (s *Service) ListAdjustments(ctx context.Context, req *billingv1.ListAdjustmentsRequest) (*billingv1.ListAdjustmentsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListAdjustments)
}

// ---- templates ----

func (s *Service) ListTemplates(ctx context.Context, req *billingv1.ListTemplatesRequest) (*billingv1.ListTemplatesResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListTemplates)
}

func (s *Service) GetTemplate(ctx context.Context, req *billingv1.GetTemplateRequest) (*billingv1.GetTemplateResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetTemplate)
}

func (s *Service) CreateTemplate(ctx context.Context, req *billingv1.CreateTemplateRequest) (*billingv1.CreateTemplateResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityTemplates, s.st.CreateTemplate)
}

// UpdateTemplate publishes bills as well as templates: reprice and regenerate change the bills. A preview writes nothing
// and publishes nothing.
func (s *Service) UpdateTemplate(ctx context.Context, req *billingv1.UpdateTemplateRequest) (*billingv1.UpdateTemplateResponse, error) {
	if req.GetPreview() {
		a, err := s.actor(ctx, req.GetWorkspaceId())
		if err != nil {
			return nil, err
		}
		return s.st.UpdateTemplate(ctx, a, req)
	}
	var before string
	if s.notif != nil && req.GetAssigneeId() != "" {
		before = s.assigneeOfTemplate(ctx, req.GetWorkspaceId(), req.GetTemplateId())
	}
	resp, err := withWorkspaceWrite(ctx, s, req, EntityTemplates, s.st.UpdateTemplate)
	if err == nil && before != "" && resp.GetTemplate().GetAssigneeId() != before {
		s.assigned(ctx, req.GetWorkspaceId(), templateAssignment(resp.GetTemplate()), resp.GetTemplate().GetAssigneeId())
	}
	if err == nil && (req.GetRegenerateFuture() || req.GetRepriceOpenInstances()) {
		s.publish(ctx, req.GetWorkspaceId(), EntityBills)
	}
	return resp, err
}

func (s *Service) PauseTemplate(ctx context.Context, req *billingv1.PauseTemplateRequest) (*billingv1.PauseTemplateResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityTemplates, s.st.PauseTemplate)
}

func (s *Service) ResumeTemplate(ctx context.Context, req *billingv1.ResumeTemplateRequest) (*billingv1.ResumeTemplateResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityTemplates, s.st.ResumeTemplate)
	if err == nil {
		s.publish(ctx, req.GetWorkspaceId(), EntityBills) // a resume generates the periods due now
	}
	return resp, err
}

func (s *Service) EndTemplate(ctx context.Context, req *billingv1.EndTemplateRequest) (*billingv1.EndTemplateResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntityTemplates, s.st.EndTemplate)
}

func (s *Service) TransferTemplateOwner(ctx context.Context, req *billingv1.TransferTemplateOwnerRequest) (*billingv1.TransferTemplateOwnerResponse, error) {
	resp, err := withWorkspaceWrite(ctx, s, req, EntityTemplates, s.st.TransferTemplateOwner)
	if err == nil {
		s.assigned(ctx, req.GetWorkspaceId(), templateAssignment(resp.GetTemplate()), resp.GetTemplate().GetOwnerId())
	}
	return resp, err
}

// ---- overview, activity, report, settings ----

func (s *Service) GetOverview(ctx context.Context, req *billingv1.GetOverviewRequest) (*billingv1.GetOverviewResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetOverview)
}

func (s *Service) ListActivity(ctx context.Context, req *billingv1.ListActivityRequest) (*billingv1.ListActivityResponse, error) {
	return withWorkspace(ctx, s, req, s.st.ListActivity)
}

func (s *Service) GetReport(ctx context.Context, req *billingv1.GetReportRequest) (*billingv1.GetReportResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetReport)
}

func (s *Service) GetSettings(ctx context.Context, req *billingv1.GetSettingsRequest) (*billingv1.GetSettingsResponse, error) {
	return withWorkspace(ctx, s, req, s.st.GetSettings)
}

func (s *Service) UpdateSettings(ctx context.Context, req *billingv1.UpdateSettingsRequest) (*billingv1.UpdateSettingsResponse, error) {
	return withWorkspaceWrite(ctx, s, req, EntitySettings, s.st.UpdateSettings)
}

// ---- notifications ----

// billAssignment and templateAssignment are what the notification of a given bill or template talks about.
func billAssignment(b *billingv1.Bill) notify.Assignment {
	return notify.Assignment{ID: b.GetId(), Name: b.GetName(), Direction: b.GetDirection(), Currency: b.GetCurrency(), Amount: b.GetAmountMinor(), Version: b.GetVersion()}
}

func templateAssignment(t *billingv1.Template) notify.Assignment {
	return notify.Assignment{Template: true, ID: t.GetId(), Name: t.GetName(), Direction: t.GetDirection(), Currency: t.GetCurrency(), Amount: t.GetAmountMinor(), Version: t.GetVersion()}
}

// assigned tells the new holder of a bill or template after the commit of the write; the caller of the RPC is never told.
func (s *Service) assigned(ctx context.Context, workspaceID string, as notify.Assignment, to ...string) {
	if s.notif == nil {
		return
	}
	actor, err := authn.RequireUser(ctx)
	if err != nil {
		return
	}
	as.WorkspaceID, as.ActorID, as.To = workspaceID, actor, to
	s.notif.Go(ctx, func(ctx context.Context) { s.notif.Assigned(ctx, as) })
}

// assigneeOfBill and assigneeOfTemplate read the assignee before an update, to know whether it changed ("" when the
// caller cannot see the item: the update itself then fails).
func (s *Service) assigneeOfBill(ctx context.Context, workspaceID, id string) string {
	a, err := s.actor(ctx, workspaceID)
	if err != nil {
		return ""
	}
	r, err := s.st.GetBill(ctx, a, &billingv1.GetBillRequest{WorkspaceId: workspaceID, BillId: id})
	if err != nil {
		return ""
	}
	return r.GetBill().GetAssigneeId()
}

func (s *Service) assigneeOfTemplate(ctx context.Context, workspaceID, id string) string {
	a, err := s.actor(ctx, workspaceID)
	if err != nil {
		return ""
	}
	r, err := s.st.GetTemplate(ctx, a, &billingv1.GetTemplateRequest{WorkspaceId: workspaceID, TemplateId: id})
	if err != nil {
		return ""
	}
	return r.GetTemplate().GetAssigneeId()
}
