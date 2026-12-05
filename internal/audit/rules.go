// Package audit says which calls of the billing API are audit events: who creates, cancels or adjusts a bill, who
// records or voids a payment, and who changes a template or the settings.
package audit

import (
	"github.com/huponx/gocommon/auditclient"
	auditv1 "github.com/huponx/protogen/go/audit/v1"
)

const (
	info     = auditv1.Severity_SEVERITY_INFO
	warn     = auditv1.Severity_SEVERITY_WARN
	critical = auditv1.Severity_SEVERITY_CRITICAL

	vInternal  = auditv1.Visibility_VISIBILITY_INTERNAL
	vWorkspace = auditv1.Visibility_VISIBILITY_WORKSPACE
	vSelf      = auditv1.Visibility_VISIBILITY_SELF

	svc = "/billing.v1.BillingService/"
)

// Rules are the audited calls (see the package comment).
var Rules = auditclient.Rules{
	svc + "CreateBill": {Category: "billing", Action: "billing.bill_created", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("bill", "resp.bill.id"), Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("direction", "direction", "currency", "currency", "amount_minor", "amount_minor", "visibility", "visibility"), SuccessOnly: true},
	svc + "UpdateBillItems": {Category: "billing", Action: "billing.bill_items_changed", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("bill", "bill_id"), Workspace: auditclient.WorkspaceOf("workspace_id"), SuccessOnly: true},
	svc + "UpdateBill": {Category: "billing", Action: "billing.bill_updated", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("bill", "bill_id"), Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("visibility", "visibility"), SuccessOnly: true},
	svc + "SkipBill": {Category: "billing", Action: "billing.bill_skipped", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("bill", "bill_id"), Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("undo", "undo"), SuccessOnly: true},
	svc + "CancelBill": {Category: "billing", Action: "billing.bill_cancelled", Severity: critical, Visibility: vWorkspace,
		Target: auditclient.TargetOf("bill", "bill_id"), Workspace: auditclient.WorkspaceOf("workspace_id")},
	svc + "TransferBillOwner": {Category: "billing", Action: "billing.bill_owner_transferred", Severity: critical, Visibility: vWorkspace,
		Target: auditclient.TargetOf("bill", "bill_id"), Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("new_owner_id", "new_owner_id")},
	svc + "RecordPayment": {Category: "billing", Action: "billing.payment_recorded", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("bill", "bill_id"), Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("amount_minor", "amount_minor", "method", "method", "account_id", "account_id"), SuccessOnly: true},
	svc + "VoidPayment": {Category: "billing", Action: "billing.payment_voided", Severity: critical, Visibility: vWorkspace,
		Target: auditclient.TargetOf("payment", "payment_id"), Workspace: auditclient.WorkspaceOf("workspace_id")},
	svc + "ResolvePayment": {Category: "billing", Action: "billing.payment_resolved", Severity: critical, Visibility: vWorkspace,
		Target: auditclient.TargetOf("payment", "payment_id"), Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("decision", "decision")},
	svc + "AdjustBill": {Category: "billing", Action: "billing.bill_adjusted", Severity: critical, Visibility: vWorkspace,
		Target: auditclient.TargetOf("bill", "bill_id"), Workspace: auditclient.WorkspaceOf("workspace_id")},
	svc + "ReverseAdjustment": {Category: "billing", Action: "billing.adjustment_reversed", Severity: critical, Visibility: vWorkspace,
		Target: auditclient.TargetOf("adjustment", "adjustment_id"), Workspace: auditclient.WorkspaceOf("workspace_id")},
	svc + "CreateTemplate": {Category: "billing", Action: "billing.template_created", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("template", "resp.template.id"), Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("direction", "direction", "currency", "currency", "amount_minor", "amount_minor", "visibility", "visibility"), SuccessOnly: true},
	svc + "UpdateTemplate": {Category: "billing", Action: "billing.template_updated", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("template", "template_id"), Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("regenerate_future", "regenerate_future", "reprice_open_instances", "reprice_open_instances"), SuccessOnly: true},
	svc + "PauseTemplate": {Category: "billing", Action: "billing.template_paused", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("template", "template_id"), Workspace: auditclient.WorkspaceOf("workspace_id"), SuccessOnly: true},
	svc + "ResumeTemplate": {Category: "billing", Action: "billing.template_resumed", Severity: info, Visibility: vSelf,
		Target: auditclient.TargetOf("template", "template_id"), Workspace: auditclient.WorkspaceOf("workspace_id"), SuccessOnly: true},
	svc + "EndTemplate": {Category: "billing", Action: "billing.template_ended", Severity: warn, Visibility: vSelf,
		Target: auditclient.TargetOf("template", "template_id"), Workspace: auditclient.WorkspaceOf("workspace_id")},
	svc + "TransferTemplateOwner": {Category: "billing", Action: "billing.template_owner_transferred", Severity: critical, Visibility: vWorkspace,
		Target: auditclient.TargetOf("template", "template_id"), Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("new_owner_id", "new_owner_id")},
	svc + "UpdateSettings": {Category: "billing", Action: "billing.settings_changed", Severity: warn, Visibility: vWorkspace, Workspace: auditclient.WorkspaceOf("workspace_id"),
		Metadata: auditclient.MetaOf("timezone", "timezone")},
}
