package tally

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// MaxWebhookBody caps the webhook body WebhookHandler reads.
const MaxWebhookBody = 1 << 20

// errUnknownCustomer marks provider objects whose customer tally does not
// know: created outside tally, with no billable in their metadata. Their
// events are recorded as processed with a note, not retried.
var errUnknownCustomer = errors.New("tally: skipped: provider customer is not linked to a billable")

func (s *Service) fire(ctx context.Context, tx any, events []DomainEvent) error {
	for _, e := range events {
		for _, l := range s.listeners {
			if err := l(ctx, tx, e); err != nil {
				return fmt.Errorf("tally: listener for %s: %w", e.EventName(), err)
			}
		}
	}
	return nil
}

func (s *Service) customerFor(ctx context.Context, providerCustomerID string, meta map[string]string) (Customer, error) {
	c, err := s.store.CustomerByProviderID(ctx, s.provider.Name(), providerCustomerID)
	if !errors.Is(err, ErrNotFound) {
		return c, err
	}
	ref, perr := ParseBillableRef(meta[MetaBillable])
	if perr != nil || providerCustomerID == "" {
		return Customer{}, errUnknownCustomer
	}
	if _, err := s.store.CustomerByBillable(ctx, ref, s.provider.Name()); err == nil {
		return Customer{}, fmt.Errorf("%w: %s already has another %s customer", errUnknownCustomer, ref, s.provider.Name())
	}
	now := s.now()
	c = Customer{Billable: ref, Provider: s.provider.Name(), ProviderID: providerCustomerID, CreatedAt: now, UpdatedAt: now}
	return c, s.store.SaveCustomer(ctx, &c)
}

func (s *Service) planOf(ctx context.Context, sub Subscription, prev *Subscription) (string, error) {
	var mappings map[string]string
	var addon string
	for _, it := range sub.Items {
		key := it.PriceLookupKey
		if key == "" && it.ProviderPriceID != "" {
			if mappings == nil {
				ms, err := s.store.PriceMappings(ctx, s.provider.Name())
				if err != nil {
					return "", err
				}
				mappings = map[string]string{}
				for _, m := range ms {
					mappings[m.ProviderPriceID] = m.LookupKey
				}
			}
			key = mappings[it.ProviderPriceID]
		}
		p, ok := s.catalog.Price(key)
		if !ok {
			continue
		}
		if d, _ := s.catalog.Plan(p.Plan); d != nil && d.Addon {
			addon = p.Plan
			continue
		}
		return p.Plan, nil
	}
	switch {
	case sub.Metadata[MetaPlan] != "":
		return sub.Metadata[MetaPlan], nil
	case prev != nil && prev.Plan != "":
		return prev.Plan, nil
	}
	return addon, nil
}

// mirror stores a subscription fetched from the provider and returns the
// domain events of the change. Call it inside InTx.
func (s *Service) mirror(ctx context.Context, remote Subscription, eventType string) (Subscription, []DomainEvent, error) {
	cust, err := s.customerFor(ctx, remote.ProviderCustomerID, remote.Metadata)
	if err != nil {
		return Subscription{}, nil, err
	}
	var prev *Subscription
	old, err := s.store.SubscriptionByProviderID(ctx, s.provider.Name(), remote.ProviderID)
	switch {
	case err == nil:
		prev = &old
	case !errors.Is(err, ErrNotFound):
		return Subscription{}, nil, err
	}
	now := s.now()
	next := remote.Clone()
	next.Provider, next.Billable, next.CustomerID = s.provider.Name(), cust.Billable, cust.ID
	if prev != nil {
		next.ID, next.Name, next.CompedUntil, next.CreatedAt = prev.ID, prev.Name, prev.CompedUntil, prev.CreatedAt
	} else {
		next.ID, next.Name = "", remote.Metadata[MetaName]
		if next.Name == "" {
			next.Name = DefaultSubscriptionName
		}
		if next.CreatedAt.IsZero() {
			next.CreatedAt = now
		}
	}
	if next.Plan, err = s.planOf(ctx, next, prev); err != nil {
		return Subscription{}, nil, err
	}
	switch {
	case !next.PastDue():
		next.PastDueSince = time.Time{}
	case prev != nil && prev.PastDue() && !prev.PastDueSince.IsZero():
		next.PastDueSince = prev.PastDueSince
	default:
		next.PastDueSince = now
	}
	next.UpdatedAt = now
	if err := s.store.SaveSubscription(ctx, &next); err != nil {
		return Subscription{}, nil, err
	}
	events := Apply(prev, next)
	if eventType == EventTrialWillEnd && next.Status == StatusTrialing {
		events = append(events, TrialWillEnd{SubscriptionEvent{next.Clone(), now}, next.TrialEndsAt})
	}
	return next, events, nil
}

func (s *Service) mirrorInvoice(ctx context.Context, remote Invoice, eventType string) ([]DomainEvent, error) {
	cust, err := s.customerFor(ctx, remote.ProviderCustomerID, nil)
	if err != nil {
		return nil, err
	}
	next := remote
	next.Provider, next.CustomerID, next.Billable = s.provider.Name(), cust.ID, cust.Billable
	if remote.ProviderSubscriptionID != "" {
		sub, err := s.store.SubscriptionByProviderID(ctx, s.provider.Name(), remote.ProviderSubscriptionID)
		switch {
		case err == nil:
			next.SubscriptionID = sub.ID
		case !errors.Is(err, ErrNotFound):
			return nil, err
		}
	}
	var prev *Invoice
	old, err := s.store.InvoiceByProviderID(ctx, s.provider.Name(), remote.ProviderID)
	switch {
	case err == nil:
		prev = &old
		next.ID = old.ID
		if old.AmountRefunded.Amount > next.AmountRefunded.Amount {
			next.AmountRefunded = old.AmountRefunded
		}
	case !errors.Is(err, ErrNotFound):
		return nil, err
	}
	if next.CreatedAt.IsZero() {
		next.CreatedAt = s.now()
	}
	if next.Status == InvoiceOpen && (eventType == EventInvoiceActionRequired || (prev != nil && prev.ActionRequired)) {
		next.ActionRequired = true
	}
	if err := s.store.SaveInvoice(ctx, &next); err != nil {
		return nil, err
	}
	events := ApplyInvoice(prev, next, s.now())
	if eventType == EventInvoicePaymentFailed {
		events = append(events, InvoicePaymentFailed{InvoiceEvent{next, s.now()}})
	}
	return events, nil
}

// recordSubscription mirrors one provider subscription in its own
// transaction and fires its events.
func (s *Service) recordSubscription(ctx context.Context, remote Subscription, eventType string) (Subscription, error) {
	var out Subscription
	err := s.store.InTx(ctx, func(ctx context.Context, tx any) error {
		sub, events, err := s.mirror(ctx, remote, eventType)
		if err != nil {
			return err
		}
		out = sub
		return s.fire(ctx, tx, events)
	})
	return out, err
}

// WebhookHandler returns the provider webhook endpoint. It reads the raw
// body (413 over MaxWebhookBody), verifies it (400 on failure), stores the
// event once per (provider, event ID) and hands it to the Dispatcher in the
// same transaction, then answers 200. A duplicate delivery is a no-op 200.
// With no Dispatcher the event is processed before answering, and a
// failure is a 500 so the provider retries.
func (s *Service) WebhookHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxWebhookBody))
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		de, err := s.provider.Webhook().Decode(r.Header, body)
		if err != nil {
			http.Error(w, "invalid webhook", http.StatusBadRequest)
			return
		}
		id, inline, err := s.receive(r.Context(), de, body)
		if err != nil {
			http.Error(w, "could not record event", http.StatusInternalServerError)
			return
		}
		if inline {
			if err := s.ProcessWebhookEvent(r.Context(), id); err != nil {
				http.Error(w, "processing failed", http.StatusInternalServerError)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	})
}

func (s *Service) receive(ctx context.Context, de DecodedEvent, body []byte) (id string, inline bool, err error) {
	ev := WebhookEvent{
		Provider: s.provider.Name(), EventID: de.ID, Type: de.Type, ObjectType: de.ObjectType,
		ObjectID: de.ObjectID, Payload: body, ReceivedAt: s.now(),
	}
	err = s.store.InTx(ctx, func(ctx context.Context, tx any) error {
		inserted, err := s.store.InsertWebhookEvent(ctx, &ev)
		if err != nil {
			return err
		}
		if s.dispatch != nil {
			if inserted {
				return s.dispatch(ctx, tx, eventRef(ev))
			}
			return nil
		}
		if inserted {
			inline = true
			return nil
		}
		cur, err := s.store.WebhookEvent(ctx, ev.ID)
		inline = err == nil && cur.ProcessedAt.IsZero()
		return err
	})
	return ev.ID, inline, err
}

func eventRef(ev WebhookEvent) EventRef {
	return EventRef{ID: ev.ID, Provider: ev.Provider, EventID: ev.EventID, Type: ev.Type}
}

func (s *Service) fetchEventObjects(ctx context.Context, ev WebhookEvent) (*Subscription, *Invoice, error) {
	var subID string
	var inv *Invoice
	switch ev.ObjectType {
	case ObjectSubscription:
		subID = ev.ObjectID
	case ObjectCheckoutSession:
		res, err := s.provider.CheckoutSession(ctx, ev.ObjectID)
		if err != nil {
			return nil, nil, err
		}
		subID = res.SubscriptionID
	case ObjectInvoice:
		iv, ok := s.provider.(Invoicer)
		if !ok {
			return nil, nil, nil
		}
		got, err := iv.Invoice(ctx, ev.ObjectID)
		if err != nil {
			return nil, nil, err
		}
		inv, subID = &got, got.ProviderSubscriptionID
	}
	if subID == "" {
		return nil, inv, nil
	}
	sub, err := s.provider.Subscription(ctx, subID)
	if err != nil {
		return nil, nil, err
	}
	return &sub, inv, nil
}

// ProcessWebhookEvent applies a stored event: it re-fetches the event's
// object from the provider, so stale and out-of-order payloads are
// harmless, mirrors it, fires the domain events, and marks the event
// processed, all in one transaction. A failure increments Attempts and
// records LastError. An event already processed is a no-op.
func (s *Service) ProcessWebhookEvent(ctx context.Context, id string) error {
	ev, err := s.store.WebhookEvent(ctx, id)
	if err != nil {
		return err
	}
	if !ev.ProcessedAt.IsZero() {
		return nil
	}
	sub, inv, err := s.fetchEventObjects(ctx, ev)
	if err == nil {
		err = s.store.InTx(ctx, func(ctx context.Context, tx any) error {
			cur, err := s.store.WebhookEvent(ctx, id)
			if err != nil || !cur.ProcessedAt.IsZero() {
				return err
			}
			var events []DomainEvent
			note := ""
			if sub != nil {
				_, evs, err := s.mirror(ctx, *sub, ev.Type)
				switch {
				case errors.Is(err, errUnknownCustomer):
					note = err.Error()
				case err != nil:
					return err
				}
				events = append(events, evs...)
			}
			if inv != nil && note == "" {
				evs, err := s.mirrorInvoice(ctx, *inv, ev.Type)
				switch {
				case errors.Is(err, errUnknownCustomer):
					note = err.Error()
				case err != nil:
					return err
				}
				events = append(events, evs...)
			}
			if err := s.fire(ctx, tx, events); err != nil {
				return err
			}
			cur.ProcessedAt, cur.Attempts, cur.LastError = s.now(), cur.Attempts+1, note
			return s.store.UpdateWebhookEvent(ctx, cur)
		})
	}
	if err != nil {
		ev.Attempts++
		ev.LastError = err.Error()
		if uerr := s.store.UpdateWebhookEvent(ctx, ev); uerr != nil {
			err = errors.Join(err, uerr)
		}
		return fmt.Errorf("tally: process %s event %s: %w", ev.Provider, ev.EventID, err)
	}
	return nil
}

// ReplayWebhookEvent marks a stored event unprocessed, records who replayed
// it, and processes it again: through the Dispatcher when there is one,
// otherwise at once.
func (s *Service) ReplayWebhookEvent(ctx context.Context, id, actor string) error {
	err := s.store.InTx(ctx, func(ctx context.Context, tx any) error {
		ev, err := s.store.WebhookEvent(ctx, id)
		if err != nil {
			return err
		}
		ev.ProcessedAt, ev.ReplayedBy = time.Time{}, actor
		if err := s.store.UpdateWebhookEvent(ctx, ev); err != nil {
			return err
		}
		if s.dispatch != nil {
			return s.dispatch(ctx, tx, eventRef(ev))
		}
		return nil
	})
	if err != nil || s.dispatch != nil {
		return err
	}
	return s.ProcessWebhookEvent(ctx, id)
}

// SyncCheckout mirrors the outcome of a finished checkout at once, for the
// success URL, so the app is correct before the webhook arrives. It returns
// the zero Subscription for a checkout that made none.
func (s *Service) SyncCheckout(ctx context.Context, sessionID string) (Subscription, error) {
	res, err := s.provider.CheckoutSession(ctx, sessionID)
	if err != nil {
		return Subscription{}, err
	}
	if res.SubscriptionID == "" {
		return Subscription{}, nil
	}
	remote, err := s.provider.Subscription(ctx, res.SubscriptionID)
	if err != nil {
		return Subscription{}, err
	}
	return s.recordSubscription(ctx, remote, "")
}

// ReconcileReport is what Reconcile did.
type ReconcileReport struct {
	// Checked counts local subscriptions re-fetched from the provider.
	Checked int
	// Created counts provider subscriptions that were missing locally.
	Created int
	// Events counts the domain events the repairs fired.
	Events int
}

// Reconcile repairs drift between the local mirror and the provider: it
// re-fetches every local subscription that has not ended and, when the
// provider can list, mirrors provider subscriptions created since that are
// missing locally. Errors on single subscriptions are joined and the walk
// goes on.
func (s *Service) Reconcile(ctx context.Context, since time.Time) (ReconcileReport, error) {
	var rep ReconcileReport
	var ids []string
	for offset := 0; ; {
		page, _, err := s.store.ListSubscriptions(ctx, SubscriptionQuery{
			Status: []Status{StatusIncomplete, StatusTrialing, StatusActive, StatusPastDue, StatusUnpaid, StatusPaused},
			Limit:  200, Offset: offset,
		})
		if err != nil {
			return rep, err
		}
		for _, x := range page {
			if x.ProviderID != "" {
				ids = append(ids, x.ProviderID)
			}
		}
		if len(page) < 200 {
			break
		}
		offset += len(page)
	}
	var errs []error
	apply := func(remote Subscription) (mirrored bool, err error) {
		err = s.store.InTx(ctx, func(ctx context.Context, tx any) error {
			_, events, err := s.mirror(ctx, remote, "")
			if errors.Is(err, errUnknownCustomer) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := s.fire(ctx, tx, events); err != nil {
				return err
			}
			mirrored = true
			rep.Events += len(events)
			return nil
		})
		return mirrored, err
	}
	for _, id := range ids {
		remote, err := s.provider.Subscription(ctx, id)
		if err == nil {
			_, err = apply(remote)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("subscription %s: %w", id, err))
			continue
		}
		rep.Checked++
	}
	if l, ok := s.provider.(SubscriptionLister); ok {
		err := l.ListSubscriptionsSince(ctx, since, func(remote Subscription) error {
			_, err := s.store.SubscriptionByProviderID(ctx, s.provider.Name(), remote.ProviderID)
			if err == nil {
				return nil
			}
			if !errors.Is(err, ErrNotFound) {
				return err
			}
			mirrored, err := apply(remote)
			if err != nil {
				errs = append(errs, fmt.Errorf("subscription %s: %w", remote.ProviderID, err))
			} else if mirrored {
				rep.Created++
			}
			return nil
		})
		if err != nil {
			errs = append(errs, err)
		}
	}
	return rep, errors.Join(errs...)
}
