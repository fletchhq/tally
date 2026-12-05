package tally

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// BillableRef names the paying entity. (Type, ID) is its storage key:
// {"user", "u_1"}, {"team", "t_9"}, {"bakery", "b_3"}.
type BillableRef struct {
	Type string
	ID   string
}

// Ref returns a BillableRef.
func Ref(typ, id string) BillableRef { return BillableRef{Type: typ, ID: id} }

// String renders the ref as "type:id".
func (r BillableRef) String() string { return r.Type + ":" + r.ID }

// IsZero reports whether r is empty.
func (r BillableRef) IsZero() bool { return r.Type == "" && r.ID == "" }

// ParseBillableRef reads "type:id".
func ParseBillableRef(s string) (BillableRef, error) {
	t, id, ok := strings.Cut(s, ":")
	if !ok || t == "" || id == "" {
		return BillableRef{}, fmt.Errorf("tally: billable ref %q is not type:id", s)
	}
	return BillableRef{Type: t, ID: id}, nil
}

// Billable is an entity that pays: a user, a team, an organization.
type Billable interface {
	BillableRef() BillableRef
	BillingEmail() string
	BillingName() string
}

// BillingLocaler is an optional Billable capability. Its time zone sets
// where a trial ends: at the end of the last trial day, local time.
type BillingLocaler interface {
	BillingLocale() string
	BillingTimeZone() *time.Location
}

// BillingAddresser is an optional Billable capability for tax.
type BillingAddresser interface {
	BillingAddress() Address
}

// Address is a postal address for tax.
type Address struct {
	Line1      string
	Line2      string
	City       string
	State      string
	PostalCode string
	// Country is an ISO 3166-1 alpha-2 code.
	Country string
}

// Resolver loads the Billable for a ref. It returns ErrNotFound when there
// is none.
type Resolver func(ctx context.Context, ref BillableRef) (Billable, error)

// Authorizer decides whether the caller in ctx (the signed-in user, put
// there by the app's auth) may manage ref's billing. A nil error allows.
type Authorizer func(ctx context.Context, ref BillableRef) error

// EligibilityFunc decides whether b may move to plan, such as "you have 45
// listings; Seller allows 40". A non-nil error refuses, and is returned to
// the caller wrapped in ErrIneligible.
type EligibilityFunc func(ctx context.Context, b Billable, plan *PlanDef) error

// KindDef registers one billable type with a Service.
type KindDef struct {
	Name      string
	Resolver  Resolver
	authorize Authorizer
	eligible  EligibilityFunc
}

// KindOption configures a KindDef.
type KindOption func(*KindDef)

// Authorize sets who may manage billables of the kind.
func Authorize(fn Authorizer) KindOption { return func(k *KindDef) { k.authorize = fn } }

// Eligible sets the plan eligibility check of the kind.
func Eligible(fn EligibilityFunc) KindOption { return func(k *KindDef) { k.eligible = fn } }

// Kind declares a billable type, such as Kind("team", resolveTeam,
// Authorize(isTeamOwner)).
func Kind(name string, resolver Resolver, opts ...KindOption) KindDef {
	k := KindDef{Name: name, Resolver: resolver}
	for _, o := range opts {
		o(&k)
	}
	return k
}
