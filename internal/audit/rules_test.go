package audit

import (
	"testing"

	"github.com/huponx/gocommon/auditclient"
	billingv1 "github.com/huponx/protogen/go/billing/v1"
)

func TestRulesAreValid(t *testing.T) {
	if err := auditclient.Validate(Rules, billingv1.File_billing_v1_billing_proto); err != nil {
		t.Fatal(err)
	}
}
