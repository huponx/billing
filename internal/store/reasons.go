package store

// The stable reasons of the errors of billing. A client translates by reason (the message is only the English
// fallback), so a reason never changes its meaning and is listed in internal/service/reasons.go (and from there in
// reasons.json); a test keeps the three in step. Every error that is a business rule carries one.
const (
	// ReasonInvalidField: a field is missing or out of range. Params: field, rule.
	ReasonInvalidField = "invalid_field"
	// ReasonConflict: a write met the same row another one just wrote (a unique key).
	ReasonConflict = "conflict"
	// ReasonInvalidPageToken: the page token is not one this list gave.
	ReasonInvalidPageToken = "invalid_page_token"
	// ReasonStale: the object changed since the caller read it. Params: current_version.
	ReasonStale = "stale_version"

	ReasonBillNotFound       = "bill_not_found"
	ReasonPaymentNotFound    = "payment_not_found"
	ReasonAdjustmentNotFound = "adjustment_not_found"
	ReasonTemplateNotFound   = "template_not_found"

	// ReasonNotAllowed: the caller may see the object but not change it. Params: what (bill, template).
	ReasonNotAllowed = "not_allowed"
	// ReasonOwnerOnly: only the owner may do it.
	ReasonOwnerOnly = "owner_only"
	// ReasonManagerOnly: only an owner or an admin of the workspace may do it (the notification switches).
	ReasonManagerOnly = "manager_only"
	// ReasonNotMember: the assignee or the new owner is not a member of the workspace. Params: user_id.
	ReasonNotMember = "not_a_member"

	// ReasonBillNotActive: the bill is skipped or cancelled. Params: lifecycle.
	ReasonBillNotActive = "bill_not_active"
	// ReasonBillHasPayments: a valid payment stands in the way (skip, cancel).
	ReasonBillHasPayments = "bill_has_payments"
	// ReasonOperationInFlight: a payment operation is still open (skip, cancel, re-price).
	ReasonOperationInFlight = "operation_in_flight"
	// ReasonVisibilityChange: the visibility cannot change that way. Params: why.
	ReasonVisibilityChange = "visibility_change_not_allowed"
	// ReasonPersonalNotTransferable: a personal bill or template has no one to hand it to.
	ReasonPersonalNotTransferable = "personal_not_transferable"

	// ReasonUnknownCurrency: the currency is not one the apps know. Params: currency.
	ReasonUnknownCurrency = "unknown_currency"
	// ReasonCurrencyMismatch: the account is in another currency than the bill. Params: bill_currency, account_currency.
	ReasonCurrencyMismatch = "currency_mismatch"

	ReasonCategoryNotFound  = "category_not_found"
	ReasonCategoryArchived  = "category_archived"
	ReasonCategoryKind      = "category_kind_mismatch"
	ReasonCategoryProtected = "category_protected"

	// ReasonOverRemaining: amount (and discount) exceed what is left to pay. Params: remaining_minor.
	ReasonOverRemaining = "payment_exceeds_remaining"
	// ReasonNothingToPay: the bill has nothing left to pay (settled or fully reserved).
	ReasonNothingToPay = "nothing_to_pay"
	// ReasonItemsTotalMismatch: the amount sent is not the total of the items.
	ReasonItemsTotalMismatch = "items_total_mismatch"
	// ReasonTooManyItems: more line items than Finance has splits.
	ReasonTooManyItems = "too_many_items"
	// ReasonItemInvalid: a line item breaks a rule. Params: field, rule.
	ReasonItemInvalid = "item_invalid"
	// ReasonDiscountInvalid: the discount kind or value is out of range. Params: kind.
	ReasonDiscountInvalid = "discount_invalid"
	// ReasonDiscountZero: a percent discount that rounds to nothing.
	ReasonDiscountZero = "discount_zero"
	// ReasonAmountBelowPaid: the new amount would be below what is paid or reserved. Params: min_minor.
	ReasonAmountBelowPaid = "amount_below_paid"
	// ReasonAdjustmentDirection: a surcharge must raise the amount and a discount must lower it. Params: type.
	ReasonAdjustmentDirection = "adjustment_wrong_direction"
	// ReasonAmountUnchanged: the adjustment would not change the amount.
	ReasonAmountUnchanged = "amount_unchanged"
	// ReasonAmountZero: only a waiver takes an amount to zero.
	ReasonAmountZero = "amount_zero"
	// ReasonAdjustmentNotReversible: a payment discount, a reversal, a waiver, an actual_billed or a correction cannot be reversed.
	ReasonAdjustmentNotReversible = "adjustment_not_reversible"
	ReasonAlreadyReversed         = "adjustment_already_reversed"
	// ReasonAdjustmentSuperseded: an actual billed amount replaced it.
	ReasonAdjustmentSuperseded = "adjustment_superseded"

	// ReasonPaymentNotInReview: the payment waits for no decision.
	ReasonPaymentNotInReview = "payment_not_in_review"
	// ReasonCannotRestore: the payment still cannot be taken back. Params: review_reason.
	ReasonCannotRestore = "payment_cannot_restore"
	// ReasonInvalidDecision: ResolvePayment takes accept or reject.
	ReasonInvalidDecision = "invalid_decision"
	// ReasonFinanceRejected: Finance refused the transaction of the payment for good. Params: finance_reason, message.
	ReasonFinanceRejected = "finance_rejected"
	// ReasonFinanceUnavailable: the outcome at Finance is unknown; retry with the same key.
	ReasonFinanceUnavailable = "finance_unavailable"
	// ReasonOperationAbandoned: the operation was closed (Finance voided the transaction before it completed).
	ReasonOperationAbandoned = "operation_abandoned"

	ReasonTemplateNotActive = "template_not_active"
	ReasonTemplateEnded     = "template_ended"
	// ReasonInvalidRecurrence: the rule is not valid. Params: message.
	ReasonInvalidRecurrence = "invalid_recurrence"
	// ReasonStartTooOld: start_on is further back than the backfill limit. Params: max_months.
	ReasonStartTooOld = "start_too_old"
	// ReasonEndBeforeStart: end_on is before start_on.
	ReasonEndBeforeStart = "end_before_start"
	// ReasonInvalidTimezone: not an IANA zone. Params: timezone.
	ReasonInvalidTimezone = "invalid_timezone"
	// ReasonInvalidFilter: a list filter is not valid (tab, sort, month). Params: field, value.
	ReasonInvalidFilter = "invalid_filter"
)

// The codes of the audit rows (billing_audit.action); the web translates them.
const (
	ActionBillCreated        = "bill.created"
	ActionBillGenerated      = "bill.generated"
	ActionBillUpdated        = "bill.updated"
	ActionBillItemsUpdated   = "bill.items_updated"
	ActionBillSkipped        = "bill.skipped"
	ActionBillUnskipped      = "bill.unskipped"
	ActionBillCancelled      = "bill.cancelled"
	ActionBillTransferred    = "bill.owner_transferred"
	ActionBillAdjusted       = "bill.adjusted"
	ActionAdjustmentReversed = "bill.adjustment_reversed"
	ActionBillRepriced       = "bill.repriced"
	ActionBillImported       = "bill.imported"

	ActionPaymentRecorded     = "payment.recorded"
	ActionPaymentVoided       = "payment.voided"
	ActionPaymentFinanceVoid  = "payment.finance_voided"
	ActionPaymentRestored     = "payment.restored"
	ActionPaymentReview       = "payment.review"
	ActionPaymentAccepted     = "payment.accepted"
	ActionPaymentRejected     = "payment.rejected"
	ActionOperationFailed     = "payment.operation_failed"
	ActionOperationReconcile  = "payment.operation_reconciliation"
	ActionOperationAbandoned  = "payment.operation_abandoned"
	ActionFinanceOrphan       = "finance.orphan_transaction"
	ActionTemplateCreated     = "template.created"
	ActionTemplateUpdated     = "template.updated"
	ActionTemplatePaused      = "template.paused"
	ActionTemplateResumed     = "template.resumed"
	ActionTemplateEnded       = "template.ended"
	ActionTemplateTransferred = "template.owner_transferred"
)
