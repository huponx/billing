package service

import (
	"testing"

	"github.com/huponx/gocommon/grpcserver"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
)

// Every RPC of BillingService has exactly one rule and every name in them is declared in permissions.proto.
func TestCoverage(t *testing.T) {
	grpcserver.CheckCoverage(t, billingv1.File_billing_v1_billing_proto, billingv1.File_billing_v1_permissions_proto)
	for _, m := range billingv1.BillingService_ServiceDesc.Methods {
		full := "/" + billingv1.BillingService_ServiceDesc.ServiceName + "/" + m.MethodName
		if _, ok := Permissions[full]; !ok {
			t.Errorf("%s is not in Permissions", full)
		}
	}
}

func TestPermissionsOfTheMethods(t *testing.T) {
	cases := map[string]string{
		"ListBills": "billing:bill:read", "GetBill": "billing:bill:read", "ListPayments": "billing:bill:read", "ListAdjustments": "billing:bill:read",
		"ListPaymentOperations": "billing:bill:read", "ListReviews": "billing:bill:read", "ListTemplates": "billing:bill:read", "GetTemplate": "billing:bill:read",
		"GetOverview": "billing:bill:read", "ListActivity": "billing:bill:read", "GetReport": "billing:bill:read", "GetSettings": "billing:bill:read",
		"CreateBill": "billing:bill:write", "UpdateBill": "billing:bill:write", "UpdateBillItems": "billing:bill:write", "SkipBill": "billing:bill:write", "CancelBill": "billing:bill:write",
		"TransferBillOwner": "billing:bill:write", "RecordPayment": "billing:bill:write", "VoidPayment": "billing:bill:write", "ResolvePayment": "billing:bill:write",
		"AdjustBill": "billing:bill:write", "ReverseAdjustment": "billing:bill:write", "UpdateSettings": "billing:bill:write",
		"CreateTemplate": "billing:template:write", "UpdateTemplate": "billing:template:write", "PauseTemplate": "billing:template:write",
		"ResumeTemplate": "billing:template:write", "EndTemplate": "billing:template:write", "TransferTemplateOwner": "billing:template:write",
		// asked by the workspace service as itself (the role billing_member_reader), never by a user
		"CountOwnedBills": "billing:member:read",
		// the workspace service as itself (the role billing_workspace_resetter), for a personal workspace that starts again
		"ResetWorkspaceData": "billing:workspace:reset",
	}
	if len(cases) != len(billingv1.BillingService_ServiceDesc.Methods) {
		t.Errorf("the table lists %d methods of %d", len(cases), len(billingv1.BillingService_ServiceDesc.Methods))
	}
	for m, want := range cases {
		r := Permissions["/billing.v1.BillingService/"+m]
		if len(r.Any) != 1 || r.Any[0] != want || len(r.All) != 0 || r.Public {
			t.Errorf("%s: %+v, want %s", m, r, want)
		}
	}
}
