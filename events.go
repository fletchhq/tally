package tally

import (
	"context"
	"time"
)

// DomainEvent is a billing change an app reacts to: mail, entitlement
// caches, analytics. Listeners get them inside the transaction that records
// the change.
type DomainEvent interface {
	// EventName is a stable name, such as "subscription.started".
	EventName() string
	// BillableRef is the billable the event is about.
	BillableRef() BillableRef
}

// Listener receives domain events inside the store transaction tx. An error
// rolls the transaction back; a webhook event is then retried.
type Listener func(ctx context.Context, tx any, e DomainEvent) error

// SubscriptionEvent is the common part of subscription events.
type SubscriptionEvent struct {
	Subscription Subscription
	At           time.Time
}

// BillableRef implements DomainEvent.
func (e SubscriptionEvent) BillableRef() BillableRef { return e.Subscription.Billable }

// SubscriptionStarted is sent when a subscription first becomes trialing,
// active, or past due.
type SubscriptionStarted struct{ SubscriptionEvent }

// TrialWillEnd is sent ahead of a trial's end (Stripe: three days before).
type TrialWillEnd struct {
	SubscriptionEvent
	TrialEndsAt time.Time
}

// PaymentFailed is sent when a subscription becomes past due or unpaid.
type PaymentFailed struct{ SubscriptionEvent }

// Swapped is sent when the plan changes.
type Swapped struct {
	SubscriptionEvent
	From, To string
}

// QuantityChanged is sent when the seat count changes.
type QuantityChanged struct {
	SubscriptionEvent
	From, To int64
}

// Canceled is sent when a subscription is canceled, at period end or now.
type Canceled struct {
	SubscriptionEvent
	AtPeriodEnd bool
	EndsAt      time.Time
}

// Resumed is sent when a cancellation at period end is undone, or a paused
// subscription resumes.
type Resumed struct{ SubscriptionEvent }

// Ended is sent when a subscription stops granting its plan for good.
type Ended struct{ SubscriptionEvent }

// Comped is sent when an operator grants a comp.
type Comped struct {
	SubscriptionEvent
	Until time.Time
}

// InvoiceEvent is the common part of invoice events.
type InvoiceEvent struct {
	Invoice Invoice
	At      time.Time
}

// BillableRef implements DomainEvent.
func (e InvoiceEvent) BillableRef() BillableRef { return e.Invoice.Billable }

// InvoicePaid is sent when an invoice is paid.
type InvoicePaid struct{ InvoiceEvent }

// InvoicePaymentFailed is sent when an invoice payment attempt fails.
type InvoicePaymentFailed struct{ InvoiceEvent }

// ActionRequiredEvent is sent when a payment waits for customer
// authentication (SCA). URL is where the customer confirms it.
type ActionRequiredEvent struct {
	InvoiceEvent
	URL string
}

// Refunded is sent when a refund is issued.
type Refunded struct {
	InvoiceEvent
	Amount Money
	Reason string
	// Actor names who issued it.
	Actor string
}

// EventName implements DomainEvent.
func (SubscriptionStarted) EventName() string { return "subscription.started" }

// EventName implements DomainEvent.
func (TrialWillEnd) EventName() string { return "subscription.trial_will_end" }

// EventName implements DomainEvent.
func (PaymentFailed) EventName() string { return "subscription.payment_failed" }

// EventName implements DomainEvent.
func (Swapped) EventName() string { return "subscription.swapped" }

// EventName implements DomainEvent.
func (QuantityChanged) EventName() string { return "subscription.quantity_changed" }

// EventName implements DomainEvent.
func (Canceled) EventName() string { return "subscription.canceled" }

// EventName implements DomainEvent.
func (Resumed) EventName() string { return "subscription.resumed" }

// EventName implements DomainEvent.
func (Ended) EventName() string { return "subscription.ended" }

// EventName implements DomainEvent.
func (Comped) EventName() string { return "subscription.comped" }

// EventName implements DomainEvent.
func (InvoicePaid) EventName() string { return "invoice.paid" }

// EventName implements DomainEvent.
func (InvoicePaymentFailed) EventName() string { return "invoice.payment_failed" }

// EventName implements DomainEvent.
func (ActionRequiredEvent) EventName() string { return "invoice.action_required" }

// EventName implements DomainEvent.
func (Refunded) EventName() string { return "invoice.refunded" }

func live(s Status) bool {
	return s == StatusTrialing || s == StatusActive || s == StatusPastDue || s == StatusUnpaid || s == StatusPaused
}

// Apply returns the domain events of moving a subscription from prev (nil
// when new) to next. It compares states only, so applying the same state
// twice yields nothing: duplicate and out-of-order provider events are
// harmless once next is re-fetched from the provider.
func Apply(prev *Subscription, next Subscription) []DomainEvent {
	at := next.UpdatedAt
	base := SubscriptionEvent{Subscription: next.Clone(), At: at}
	var out []DomainEvent
	wasLive := prev != nil && live(prev.Status)
	if !wasLive && live(next.Status) {
		out = append(out, SubscriptionStarted{base})
	}
	if prev == nil {
		if next.Status.Ended() && next.Status != StatusIncompleteExpired {
			out = append(out, Ended{base})
		}
		return out
	}
	if prev.Plan != "" && next.Plan != "" && prev.Plan != next.Plan {
		out = append(out, Swapped{base, prev.Plan, next.Plan})
	}
	if wasLive && prev.Quantity != next.Quantity {
		out = append(out, QuantityChanged{base, prev.Quantity, next.Quantity})
	}
	if !prev.PastDue() && next.PastDue() {
		out = append(out, PaymentFailed{base})
	}
	ended := next.Status.Ended()
	switch {
	case !prev.CancelAtPeriodEnd && next.CancelAtPeriodEnd && !ended:
		out = append(out, Canceled{base, true, next.EndsAt})
	case prev.CancelAtPeriodEnd && !next.CancelAtPeriodEnd && !ended:
		out = append(out, Resumed{base})
	case prev.Status == StatusPaused && next.Status == StatusActive:
		out = append(out, Resumed{base})
	}
	if !prev.Status.Ended() && ended {
		if !prev.CancelAtPeriodEnd && wasLive {
			out = append(out, Canceled{base, false, next.EndsAt})
		}
		out = append(out, Ended{base})
	}
	if next.CompedUntil.After(prev.CompedUntil) {
		out = append(out, Comped{base, next.CompedUntil})
	}
	return out
}

// ApplyInvoice returns the domain events of moving an invoice from prev
// (nil when new) to next.
func ApplyInvoice(prev *Invoice, next Invoice, at time.Time) []DomainEvent {
	base := InvoiceEvent{Invoice: next, At: at}
	var out []DomainEvent
	wasPaid := prev != nil && prev.Status == InvoicePaidStatus
	if !wasPaid && next.Status == InvoicePaidStatus {
		out = append(out, InvoicePaid{base})
	}
	wasAction := prev != nil && prev.ActionRequired
	if !wasAction && next.ActionRequired && next.Status == InvoiceOpen {
		out = append(out, ActionRequiredEvent{base, next.HostedURL})
	}
	return out
}
