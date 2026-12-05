package tallysight

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/fletchhq/sight"
	"github.com/fletchhq/tally"
)

// none is the input of an action with no form.
type none struct{}

// fieldErr shows a tally error the operator can act on beside field;
// anything else fails the run.
func fieldErr(field string, err error) error {
	for _, e := range []error{tally.ErrUnsupported, tally.ErrNoSubscription, tally.ErrUnknownPlan,
		tally.ErrPriceNotSynced, tally.ErrIneligible, tally.ErrQuantity, tally.ErrAlreadySubscribed, tally.ErrForbidden, tally.ErrCreditAmount} {
		if errors.Is(err, e) {
			return sight.FieldError(field, strings.TrimPrefix(err.Error(), "tally: "))
		}
	}
	return err
}

func (p *plugin) live(r *subRow) bool { return !r.Ended(p.now()) }

func (p *plugin) subscriptionActions() []sight.ActionDef[subRow, string] {
	acts := []sight.ActionDef[subRow, string]{
		p.compAction(), p.extendTrialAction(), p.seatsAction(), p.cancelAction(), p.resumeAction(), p.syncAction(),
	}
	if _, ok := p.svc.Provider().(tally.Pauser); ok {
		acts = append(acts, p.pauseAction(), p.unpauseAction())
	}
	return acts
}

type compInput struct {
	Until  time.Time
	Reason string
}

// compAction comps the subscription's own plan; tally.GrantComp keeps the
// plan of an existing subscription.
func (p *plugin) compAction() sight.ActionDef[subRow, string] {
	return sight.Action[subRow, string, compInput]("comp", "Grant comp").Row().Can(PermComp).
		When(func(_ context.Context, r *subRow) bool { return p.live(r) && !r.Comped(p.now()) }).
		Form(
			sight.InDate("until", func(in *compInput) *time.Time { return &in.Until }).Label("Free until").Required().AuditValue(),
			sight.InTextarea("reason", func(in *compInput) *string { return &in.Reason }).Required().MaxLen(200).AuditValue(),
		).
		Validate(func(_ context.Context, _ []*subRow, in *compInput) error {
			if !in.Until.After(p.now()) {
				return sight.FieldError("until", "must be in the future")
			}
			return nil
		}).
		Confirm("Grant a comp?", "The billable keeps its plan free until the date you chose. Nothing is charged.").
		Run(func(ctx context.Context, rows []*subRow, in compInput, _ sight.RunInfo) (sight.Result, error) {
			r := rows[0]
			if _, err := p.svc.GrantComp(ctx, r.Billable, r.Plan, in.Until, sight.Actor(ctx)); err != nil {
				return nil, fieldErr("until", err)
			}
			p.record(ctx, "comp", kindSubscription+"/"+r.ID, map[string]any{"plan": r.Plan, "until": in.Until, "reason": strings.TrimSpace(in.Reason)})
			return sight.Toastf("Comped %s on %s until %s.", r.title(), r.Plan, in.Until.Format("Jan 2, 2006")), nil
		})
}

type trialInput struct {
	Until  time.Time
	Reason string
}

func (p *plugin) extendTrialAction() sight.ActionDef[subRow, string] {
	return sight.Action[subRow, string, trialInput]("extend_trial", "Extend trial").Row().Can(PermExtendTrial).
		When(func(_ context.Context, r *subRow) bool { return r.OnTrial(p.now()) }).
		Form(
			sight.InDate("until", func(in *trialInput) *time.Time { return &in.Until }).Label("Trial ends").Required().AuditValue(),
			sight.InTextarea("reason", func(in *trialInput) *string { return &in.Reason }).MaxLen(200).AuditValue(),
		).
		Validate(func(_ context.Context, rows []*subRow, in *trialInput) error {
			if !in.Until.After(rows[0].TrialEndsAt) {
				return sight.FieldError("until", "must be after the current trial end")
			}
			return nil
		}).
		Confirm("Extend the trial?", "The first charge moves to the new trial end.").
		Run(func(ctx context.Context, rows []*subRow, in trialInput, _ sight.RunInfo) (sight.Result, error) {
			r := rows[0]
			if _, err := p.svc.ExtendTrial(ctx, r.Billable, in.Until, tally.Named(r.Name)); err != nil {
				return nil, fieldErr("until", err)
			}
			p.record(ctx, "extend_trial", kindSubscription+"/"+r.ID, map[string]any{"until": in.Until, "reason": strings.TrimSpace(in.Reason)})
			return sight.Toastf("Trial extended to %s.", in.Until.Format("Jan 2, 2006")), nil
		})
}

type seatsInput struct{ Seats int64 }

func (p *plugin) seatsAction() sight.ActionDef[subRow, string] {
	return sight.Action[subRow, string, seatsInput]("seats", "Change seats").Row().Can(PermSeats).
		When(func(_ context.Context, r *subRow) bool { return p.live(r) && !r.Comped(p.now()) }).
		Form(sight.InNumber("seats", func(in *seatsInput) *int64 { return &in.Seats }).Min(1).Required().AuditValue()).
		Validate(func(_ context.Context, rows []*subRow, in *seatsInput) error {
			if in.Seats == rows[0].Quantity {
				return sight.FieldError("seats", "is the current seat count")
			}
			return nil
		}).
		Confirm("Change the seat count?", "The provider prorates the change on the next invoice.").
		Run(func(ctx context.Context, rows []*subRow, in seatsInput, _ sight.RunInfo) (sight.Result, error) {
			r := rows[0]
			if _, err := p.svc.UpdateQuantity(ctx, r.Billable, in.Seats, tally.Named(r.Name)); err != nil {
				return nil, fieldErr("seats", err)
			}
			p.record(ctx, "seats", kindSubscription+"/"+r.ID, map[string]any{"from": r.Quantity, "to": in.Seats})
			return sight.Toastf("Seats changed from %d to %d.", r.Quantity, in.Seats), nil
		})
}

type cancelInput struct {
	Now    bool
	Reason string
}

func (p *plugin) cancelAction() sight.ActionDef[subRow, string] {
	return sight.Action[subRow, string, cancelInput]("cancel", "Cancel").Row().Can(PermCancel).
		When(func(_ context.Context, r *subRow) bool { return p.live(r) && !r.OnGracePeriod(p.now()) }).
		Form(
			sight.InToggle("now", func(in *cancelInput) *bool { return &in.Now }).Label("End access now").
				Help("Off cancels at the end of the paid period.").AuditValue(),
			sight.InTextarea("reason", func(in *cancelInput) *string { return &in.Reason }).Required().MaxLen(200).AuditValue(),
		).
		Confirm("Cancel this subscription?", "At period end the billable keeps access until the paid period ends.").Destructive().
		Run(func(ctx context.Context, rows []*subRow, in cancelInput, _ sight.RunInfo) (sight.Result, error) {
			r := rows[0]
			cancel := p.svc.Cancel
			if in.Now {
				cancel = p.svc.CancelNow
			}
			if _, err := cancel(ctx, r.Billable, tally.Named(r.Name)); err != nil {
				return nil, fieldErr("reason", err)
			}
			p.record(ctx, "cancel", kindSubscription+"/"+r.ID, map[string]any{"now": in.Now, "reason": strings.TrimSpace(in.Reason)})
			if in.Now {
				return sight.Toast("Subscription canceled."), nil
			}
			return sight.Toast("Subscription cancels at the end of the period."), nil
		})
}

func (p *plugin) resumeAction() sight.ActionDef[subRow, string] {
	return sight.Action[subRow, string, none]("resume", "Resume").Row().Can(PermCancel).
		When(func(_ context.Context, r *subRow) bool { return r.OnGracePeriod(p.now()) }).
		Confirm("Resume this subscription?", "Billing continues at the next renewal.").
		Run(func(ctx context.Context, rows []*subRow, _ none, _ sight.RunInfo) (sight.Result, error) {
			r := rows[0]
			if _, err := p.svc.Resume(ctx, r.Billable, tally.Named(r.Name)); err != nil {
				return nil, err
			}
			p.record(ctx, "resume", kindSubscription+"/"+r.ID, nil)
			return sight.Toast("Subscription resumed."), nil
		})
}

func (p *plugin) syncAction() sight.ActionDef[subRow, string] {
	return sight.Action[subRow, string, none]("sync", "Sync from provider").Row().Can(PermSync).
		When(func(_ context.Context, r *subRow) bool { return r.ProviderID != "" }).
		Confirm("Sync from the provider?", "The local copy is replaced by the provider's.").
		Run(func(ctx context.Context, rows []*subRow, _ none, _ sight.RunInfo) (sight.Result, error) {
			r := rows[0]
			s, err := p.svc.SyncSubscription(ctx, r.ID)
			if err != nil {
				return nil, err
			}
			p.record(ctx, "sync", kindSubscription+"/"+r.ID, map[string]any{"status": string(s.Status)})
			return sight.Toastf("Synced: %s.", s.Status), nil
		})
}

type pauseInput struct{ ResumesAt time.Time }

func (p *plugin) pauseAction() sight.ActionDef[subRow, string] {
	return sight.Action[subRow, string, pauseInput]("pause", "Pause").Row().Can(PermPause).
		When(func(_ context.Context, r *subRow) bool { return p.live(r) && r.Status != tally.StatusPaused }).
		Form(sight.InDate("resumes_at", func(in *pauseInput) *time.Time { return &in.ResumesAt }).Label("Resumes on").
			Help("Leave empty to pause until unpaused.").AuditValue()).
		Confirm("Pause collection?", "No invoices are collected while paused.").
		Run(func(ctx context.Context, rows []*subRow, in pauseInput, _ sight.RunInfo) (sight.Result, error) {
			r := rows[0]
			if _, err := p.svc.Pause(ctx, r.Billable, in.ResumesAt, tally.Named(r.Name)); err != nil {
				return nil, fieldErr("resumes_at", err)
			}
			p.record(ctx, "pause", kindSubscription+"/"+r.ID, map[string]any{"resumes_at": in.ResumesAt})
			return sight.Toast("Subscription paused."), nil
		})
}

func (p *plugin) unpauseAction() sight.ActionDef[subRow, string] {
	return sight.Action[subRow, string, none]("unpause", "Unpause").Row().Can(PermPause).
		When(func(_ context.Context, r *subRow) bool { return r.Status == tally.StatusPaused }).
		Confirm("Unpause collection?", "Invoices are collected again from the next renewal.").
		Run(func(ctx context.Context, rows []*subRow, _ none, _ sight.RunInfo) (sight.Result, error) {
			r := rows[0]
			if _, err := p.svc.Unpause(ctx, r.Billable, tally.Named(r.Name)); err != nil {
				return nil, err
			}
			p.record(ctx, "unpause", kindSubscription+"/"+r.ID, nil)
			return sight.Toast("Subscription unpaused."), nil
		})
}

func (p *plugin) invoiceActions() []sight.ActionDef[invoiceRow, string] {
	if _, ok := p.svc.Provider().(tally.Refunder); !ok {
		return nil
	}
	return []sight.ActionDef[invoiceRow, string]{p.refundAction()}
}

type refundInput struct {
	Amount int64
	Reason string
}

// checkRefund enforces what is left to refund and the large-refund
// permission.
func (p *plugin) checkRefund(ctx context.Context, r *invoiceRow, amount int64) error {
	left := r.refundable()
	switch {
	case amount <= 0:
		return sight.FieldError("amount", "must be more than zero")
	case amount > left:
		return sight.FieldError("amount", "is more than the "+sight.FormatMoney(r.AmountPaid.Currency)(left)+" left to refund")
	case p.refundLimit > 0 && amount > p.refundLimit && p.refundLarge != "":
		if sight.Require(ctx, p.refundLarge) != nil {
			return sight.FieldError("amount", "is over the "+sight.FormatMoney(p.currency)(p.refundLimit)+" refund limit; "+string(p.refundLarge)+" is needed")
		}
	}
	return nil
}

func (p *plugin) refundAction() sight.ActionDef[invoiceRow, string] {
	return sight.Action[invoiceRow, string, refundInput]("refund", "Refund").Row().Can(PermRefund).
		When(func(_ context.Context, r *invoiceRow) bool { return r.ProviderID != "" && r.refundable() > 0 }).
		Form(
			sight.InMoney("amount", func(in *refundInput) *int64 { return &in.Amount }, p.currency).Required().AuditValue(),
			sight.InTextarea("reason", func(in *refundInput) *string { return &in.Reason }).Required().MaxLen(200).AuditValue(),
		).
		Validate(func(ctx context.Context, rows []*invoiceRow, in *refundInput) error {
			return p.checkRefund(ctx, rows[0], in.Amount)
		}).
		Confirm("Refund this invoice?", "The provider returns the money to the customer's payment method.").Destructive().
		Run(func(ctx context.Context, rows []*invoiceRow, in refundInput, run sight.RunInfo) (sight.Result, error) {
			r := rows[0]
			if err := p.checkRefund(ctx, r, in.Amount); err != nil {
				return nil, err
			}
			amt := tally.Money{Amount: in.Amount, Currency: r.AmountPaid.Currency}
			rf, err := p.svc.Refund(ctx, r.ID, amt, strings.TrimSpace(in.Reason), sight.Actor(ctx), tally.IdempotencyKey("sight-"+run.ID))
			if err != nil {
				return nil, fieldErr("amount", err)
			}
			p.record(ctx, "refund", kindInvoice+"/"+r.ID, map[string]any{
				"amount": in.Amount, "currency": amt.Currency, "reason": strings.TrimSpace(in.Reason), "refund": rf.ID,
			})
			return sight.Toastf("Refunded %s.", sight.FormatMoney(amt.Currency)(in.Amount)), nil
		})
}

func (p *plugin) customerActions() []sight.ActionDef[tally.Customer, string] {
	if _, ok := p.svc.Store().(tally.CreditStore); !ok {
		return nil
	}
	return []sight.ActionDef[tally.Customer, string]{p.grantCreditsAction()}
}

type creditsInput struct {
	Amount    int64
	Reason    string
	ExpiresAt time.Time
}

func (p *plugin) grantCreditsAction() sight.ActionDef[tally.Customer, string] {
	return sight.Action[tally.Customer, string, creditsInput]("grant_credits", "Grant credits").Row().Can(PermGrantCredits).
		Form(
			sight.InNumber("amount", func(in *creditsInput) *int64 { return &in.Amount }).Label("Credits").Min(1).Required().AuditValue(),
			sight.InTextarea("reason", func(in *creditsInput) *string { return &in.Reason }).Required().MaxLen(200).AuditValue(),
			sight.InDate("expires_at", func(in *creditsInput) *time.Time { return &in.ExpiresAt }).Label("Expires on").
				Help("Leave empty for credits that never expire.").AuditValue(),
		).
		Validate(func(_ context.Context, _ []*tally.Customer, in *creditsInput) error {
			if in.Amount <= 0 {
				return sight.FieldError("amount", "must be more than zero")
			}
			if !in.ExpiresAt.IsZero() && !in.ExpiresAt.After(p.now()) {
				return sight.FieldError("expires_at", "must be in the future")
			}
			return nil
		}).
		Confirm("Grant prepaid credits?", "The credits are added to the billable's balance at once. Nothing is charged.").
		Run(func(ctx context.Context, rows []*tally.Customer, in creditsInput, run sight.RunInfo) (sight.Result, error) {
			c := rows[0]
			params := tally.CreditGrantParams{
				Amount: in.Amount, Reason: strings.TrimSpace(in.Reason), Ref: "sight:" + sight.Actor(ctx),
				IdempotencyKey: "sight-" + run.ID,
			}
			if !in.ExpiresAt.IsZero() {
				params.ExpiresAt = &in.ExpiresAt
			}
			e, err := p.svc.GrantCredits(ctx, c.Billable, params)
			if err != nil {
				return nil, fieldErr("amount", err)
			}
			meta := map[string]any{"amount": in.Amount, "reason": params.Reason, "balance": e.BalanceAfter, "entry": e.ID}
			if params.ExpiresAt != nil {
				meta["expires_at"] = in.ExpiresAt
			}
			p.record(ctx, "grant_credits", kindCustomer+"/"+c.ID, meta)
			return sight.Toastf("Granted %d credits to %s. Balance: %d.", in.Amount, c.Name, e.BalanceAfter), nil
		})
}

func (p *plugin) replayAction() sight.ActionDef[tally.WebhookEvent, string] {
	return sight.Action[tally.WebhookEvent, string, none]("replay", "Replay").Row().Can(PermReplay).
		Confirm("Replay this event?", "Tally fetches the event's object from the provider again and applies it.").
		Run(func(ctx context.Context, rows []*tally.WebhookEvent, _ none, _ sight.RunInfo) (sight.Result, error) {
			e := rows[0]
			if err := p.svc.ReplayWebhookEvent(ctx, e.ID, sight.Actor(ctx)); err != nil {
				return nil, err
			}
			p.record(ctx, "replay", kindWebhook+"/"+e.ID, map[string]any{"event": e.EventID, "type": e.Type})
			return sight.Toast("Event replayed."), nil
		})
}
