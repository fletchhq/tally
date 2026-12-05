// Package quiver runs tally's background work on a Fletch Quiver queue:
// webhook events enqueued in the transaction that stored them, a nightly
// Reconcile, and the usage outbox drain.
//
//	svc := tally.New(provider, store, tally.WithDispatcher(tallyquiver.Dispatcher(q)))
//	tallyquiver.Register(q, svc)
//	err := tallyquiver.Schedule(q, svc)
package quiver

import (
	"context"
	"errors"
	"time"

	qv "github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/tally"
)

// ProcessEventArgs processes one stored webhook event.
type ProcessEventArgs struct {
	// EventID is the local webhook event ID.
	EventID         string `json:"event_id"`
	Provider        string `json:"provider"`
	ProviderEventID string `json:"provider_event_id"`
	Type            string `json:"type"`
}

// Kind implements quiver.JobArgs.
func (ProcessEventArgs) Kind() string { return "tally.process_event" }

// Defaults implements quiver.JobArgsWithDefaults.
func (ProcessEventArgs) Defaults() qv.JobDefaults { return qv.JobDefaults{MaxAttempts: 12} }

// ReconcileArgs repairs drift against the provider.
type ReconcileArgs struct {
	// Since is the earliest creation time of provider subscriptions to
	// look for; zero means all.
	Since time.Time `json:"since"`
}

// Kind implements quiver.JobArgs.
func (ReconcileArgs) Kind() string { return "tally.reconcile" }

// Defaults implements quiver.JobArgsWithDefaults.
func (ReconcileArgs) Defaults() qv.JobDefaults {
	return qv.JobDefaults{MaxAttempts: 3, UniqueKey: "tally:reconcile"}
}

// DrainUsageArgs sends pending usage to the provider.
type DrainUsageArgs struct {
	// Limit caps the records sent per run; zero means 100.
	Limit int `json:"limit"`
}

// Kind implements quiver.JobArgs.
func (DrainUsageArgs) Kind() string { return "tally.drain_usage" }

// Defaults implements quiver.JobArgsWithDefaults.
func (DrainUsageArgs) Defaults() qv.JobDefaults {
	return qv.JobDefaults{MaxAttempts: 5, UniqueKey: "tally:drain_usage"}
}

// Dispatcher returns a tally.Dispatcher that enqueues a ProcessEventArgs
// job inside the store transaction that recorded the event, unique per
// provider event while it is pending or running. opts apply to every job,
// such as quiver.OnQueue("billing").
func Dispatcher(q qv.Queue, opts ...qv.EnqueueOption) tally.Dispatcher {
	return func(ctx context.Context, tx any, ref tally.EventRef) error {
		args := ProcessEventArgs{EventID: ref.ID, Provider: string(ref.Provider), ProviderEventID: ref.EventID, Type: ref.Type}
		o := append([]qv.EnqueueOption{qv.Unique("tally:evt:" + string(ref.Provider) + ":" + ref.EventID)}, opts...)
		_, err := qv.EnqueueTx(ctx, q, tx, args, o...)
		return err
	}
}

// Register adds the workers for the three job kinds. A job whose event no
// longer exists, or whose capability the provider lacks, is discarded
// rather than retried.
func Register(q qv.Queue, svc *tally.Service) {
	qv.Handle(q, func(ctx context.Context, job *qv.Job[ProcessEventArgs]) error {
		return final(svc.ProcessWebhookEvent(ctx, job.Args.EventID))
	})
	qv.Handle(q, func(ctx context.Context, job *qv.Job[ReconcileArgs]) error {
		_, err := svc.Reconcile(ctx, job.Args.Since)
		return final(err)
	})
	qv.Handle(q, func(ctx context.Context, job *qv.Job[DrainUsageArgs]) error {
		_, err := svc.DrainUsage(ctx, job.Args.Limit)
		return final(err)
	})
}

func final(err error) error {
	if errors.Is(err, tally.ErrNotFound) || errors.Is(err, tally.ErrUnsupported) {
		return qv.Discard(err)
	}
	return err
}

type scheduleConfig struct {
	reconcile qv.Spec
	lookback  time.Duration
	drain     qv.Spec
	opts      []qv.EnqueueOption
}

// ScheduleOption configures Schedule.
type ScheduleOption func(*scheduleConfig)

// ReconcileOn sets when Reconcile runs; the default is daily at 03:17 UTC.
func ReconcileOn(spec qv.Spec) ScheduleOption { return func(c *scheduleConfig) { c.reconcile = spec } }

// ReconcileLookback sets how far back each Reconcile looks for provider
// subscriptions missing locally; the default is 48 hours, which overlaps
// the previous run.
func ReconcileLookback(d time.Duration) ScheduleOption {
	return func(c *scheduleConfig) { c.lookback = d }
}

// DrainUsageOn sets when the usage outbox drains; the default is every
// minute.
func DrainUsageOn(spec qv.Spec) ScheduleOption { return func(c *scheduleConfig) { c.drain = spec } }

// WithEnqueueOptions adds options to the scheduled jobs, such as
// quiver.OnQueue("billing").
func WithEnqueueOptions(opts ...qv.EnqueueOption) ScheduleOption {
	return func(c *scheduleConfig) { c.opts = append(c.opts, opts...) }
}

// Schedule registers the nightly Reconcile and the usage drain as typed
// Quiver schedules. Each Reconcile looks back from svc's clock at enqueue
// time.
func Schedule(q qv.Queue, svc *tally.Service, opts ...ScheduleOption) error {
	daily, err := qv.Cron("17 3 * * *")
	if err != nil {
		return err
	}
	c := scheduleConfig{reconcile: daily, lookback: 48 * time.Hour, drain: qv.Interval(time.Minute)}
	for _, o := range opts {
		o(&c)
	}
	if err := qv.Schedule(q, "tally.reconcile", c.reconcile, func() ReconcileArgs {
		return ReconcileArgs{Since: svc.Now().Add(-c.lookback)}
	}, c.opts...); err != nil {
		return err
	}
	return qv.Schedule(q, "tally.drain_usage", c.drain, func() DrainUsageArgs { return DrainUsageArgs{} }, c.opts...)
}
