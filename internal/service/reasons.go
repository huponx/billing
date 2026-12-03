package service

import (
	"github.com/huponx/billing/internal/store"
	"github.com/huponx/gocommon/idempotency"
)

// ReasonSpec is a stable reason of an error and the names of the params it carries (the web translates by reason and
// fills the placeholders with the params).
type ReasonSpec struct {
	Reason string   `json:"reason"`
	Params []string `json:"params,omitempty"`
}

// Reasons lists every reason a client of billing may meet: the ones of the store (reasons.go there), the idempotency
// reason of gocommon and the ones of pagination. billing/reasons.json is generated from it (UPDATE_REASONS=1 go test
// ./internal/service -run TestReasonsFile) and a test keeps the two, and the constants of the store, in step.
var Reasons = []ReasonSpec{
	{store.ReasonInvalidField, []string{"field", "rule"}},
	{store.ReasonConflict, nil},
	{store.ReasonStale, []string{"current_version"}},
	{idempotency.ReasonKeyReused, nil},
	{store.ReasonInvalidPageToken, nil},
	{"page_size_negative", nil},
	{store.ReasonBillNotFound, nil},
	{store.ReasonPaymentNotFound, nil},
	{store.ReasonAdjustmentNotFound, nil},
	{store.ReasonTemplateNotFound, nil},
	{store.ReasonNotAllowed, []string{"what"}},
	{store.ReasonOwnerOnly, nil},
	{store.ReasonManagerOnly, nil},
	{store.ReasonNotMember, []string{"user_id"}},
	{store.ReasonBillNotActive, []string{"lifecycle"}},
	{store.ReasonBillHasPayments, nil},
	{store.ReasonOperationInFlight, nil},
	{store.ReasonVisibilityChange, []string{"why"}},
	{store.ReasonPersonalNotTransferable, nil},
	{store.ReasonUnknownCurrency, []string{"currency"}},
	{store.ReasonCurrencyMismatch, []string{"bill_currency", "account_currency"}},
	{store.ReasonCategoryNotFound, nil},
	{store.ReasonCategoryArchived, nil},
	{store.ReasonCategoryKind, []string{"direction"}},
	{store.ReasonCategoryProtected, nil},
	{store.ReasonOverRemaining, []string{"remaining_minor"}},
	{store.ReasonNothingToPay, nil},
	{store.ReasonItemsTotalMismatch, nil},
	{store.ReasonTooManyItems, nil},
	{store.ReasonItemInvalid, []string{"field", "rule"}},
	{store.ReasonDiscountInvalid, []string{"kind"}},
	{store.ReasonDiscountZero, nil},
	{store.ReasonAmountBelowPaid, []string{"min_minor"}},
	{store.ReasonAdjustmentDirection, []string{"type"}},
	{store.ReasonAmountUnchanged, nil},
	{store.ReasonAmountZero, nil},
	{store.ReasonAdjustmentNotReversible, []string{"type"}},
	{store.ReasonAlreadyReversed, nil},
	{store.ReasonAdjustmentSuperseded, nil},
	{store.ReasonPaymentNotInReview, nil},
	{store.ReasonCannotRestore, []string{"review_reason"}},
	{store.ReasonInvalidDecision, nil},
	{store.ReasonFinanceRejected, []string{"finance_reason", "message", "code"}},
	{store.ReasonFinanceUnavailable, nil},
	{store.ReasonOperationAbandoned, nil},
	{store.ReasonTemplateNotActive, []string{"status"}},
	{store.ReasonTemplateEnded, nil},
	{store.ReasonInvalidRecurrence, []string{"message"}},
	{store.ReasonStartTooOld, []string{"max_months"}},
	{store.ReasonEndBeforeStart, nil},
	{store.ReasonInvalidTimezone, []string{"timezone"}},
	{store.ReasonInvalidFilter, []string{"field", "value"}},
}
