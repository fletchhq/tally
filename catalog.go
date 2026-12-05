package tally

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
)

// Interval is how often a recurring price bills.
type Interval string

// The billing intervals.
const (
	IntervalMonth Interval = "month"
	IntervalYear  Interval = "year"
)

func (i Interval) word() string {
	if i == IntervalYear {
		return "yearly"
	}
	return "monthly"
}

// PriceDef is one price of a plan in the catalog. Prices are immutable: a
// new amount is a new Version with a new lookup key, and subscribers on the
// old version keep it.
type PriceDef struct {
	Plan     string
	Interval Interval
	// Amount is the price per period, per seat when PerSeat. Zero for
	// metered prices.
	Amount  Money
	PerSeat bool
	Metered bool
	// MeterKey names a metered price's usage, as passed to ReportUsage.
	MeterKey string
	// MeterEvent is the provider's meter event name; it defaults to MeterKey.
	MeterEvent string
	// UnitAmount is the price of one unit of metered usage.
	UnitAmount Money
	Version    int
	// Legacy is true when a newer version of the same price exists: the
	// price stays active for existing subscribers and is not offered.
	Legacy bool
}

// LookupKey is the price's stable key: "seller.monthly.v1" for a licensed
// price, "api.api_calls.v1" for a metered one. Providers store it on the
// price so the catalog in code stays the source of truth.
func (p *PriceDef) LookupKey() string {
	slot := p.Interval.word()
	if p.Metered {
		slot = p.MeterKey
	}
	return p.Plan + "." + slot + ".v" + strconv.Itoa(p.Version)
}

func (p *PriceDef) slot() string {
	if p.Metered {
		return "metered:" + p.MeterKey
	}
	return string(p.Interval)
}

// Currency is the price's currency.
func (p *PriceDef) Currency() string {
	if p.Metered {
		return p.UnitAmount.Currency
	}
	return p.Amount.Currency
}

func (p *PriceDef) applyPlan(d *PlanDef) {
	p.Plan = d.Key
	d.Prices = append(d.Prices, p)
}

// PlanDef is a plan or an add-on in the catalog.
type PlanDef struct {
	Key         string
	Name        string
	Description string
	Addon       bool
	Prices      []*PriceDef
	TrialDays   int
	Features    []string
	Limits      map[string]int64
	MinSeats    int64
	MaxSeats    int64
	Popular     bool
	Hidden      bool
	// Version is the default version of the plan's prices.
	Version int
	perSeat bool
}

// HasFeature reports whether the plan grants feature.
func (d *PlanDef) HasFeature(feature string) bool { return slices.Contains(d.Features, feature) }

// LimitValue returns the plan's limit for key.
func (d *PlanDef) LimitValue(key string) (int64, bool) {
	v, ok := d.Limits[key]
	return v, ok
}

// Price returns the current (newest, non-legacy) licensed price for an
// interval.
func (d *PlanDef) Price(interval Interval) (*PriceDef, bool) {
	for _, p := range d.Prices {
		if !p.Metered && !p.Legacy && p.Interval == interval {
			return p, true
		}
	}
	return nil, false
}

// MeteredPrices returns the current metered prices.
func (d *PlanDef) MeteredPrices() []*PriceDef {
	var out []*PriceDef
	for _, p := range d.Prices {
		if p.Metered && !p.Legacy {
			out = append(out, p)
		}
	}
	return out
}

// SubscribePrices returns what a new subscription to the plan gets: the
// current licensed price for interval, if any, and every current metered
// price.
func (d *PlanDef) SubscribePrices(interval Interval) []*PriceDef {
	var out []*PriceDef
	if p, ok := d.Price(interval); ok {
		out = append(out, p)
	}
	return append(out, d.MeteredPrices()...)
}

// PlanOption configures a plan.
type PlanOption interface{ applyPlan(*PlanDef) }

// PriceOption configures a price.
type PriceOption interface{ applyPrice(*PriceDef) }

type planFunc func(*PlanDef)

func (f planFunc) applyPlan(d *PlanDef) { f(d) }

type priceFunc func(*PriceDef)

func (f priceFunc) applyPrice(p *PriceDef) { f(p) }

// Plan declares a plan.
func Plan(key, name string, opts ...PlanOption) *PlanDef {
	d := &PlanDef{Key: key, Name: name}
	for _, o := range opts {
		o.applyPlan(d)
	}
	return d
}

// Addon declares an add-on: a plan sold on top of another.
func Addon(key, name string, opts ...PlanOption) *PlanDef {
	d := Plan(key, name, opts...)
	d.Addon = true
	return d
}

func recurring(i Interval, m Money, opts []PriceOption) *PriceDef {
	p := &PriceDef{Interval: i, Amount: NewMoney(m.Amount, m.Currency)}
	for _, o := range opts {
		o.applyPrice(p)
	}
	return p
}

// Monthly adds a monthly price.
func Monthly(m Money, opts ...PriceOption) *PriceDef { return recurring(IntervalMonth, m, opts) }

// Yearly adds a yearly price.
func Yearly(m Money, opts ...PriceOption) *PriceDef { return recurring(IntervalYear, m, opts) }

// Metered adds a monthly usage price for meterKey. Give it PerUnit.
func Metered(meterKey string, opts ...PriceOption) *PriceDef {
	p := &PriceDef{Interval: IntervalMonth, Metered: true, MeterKey: meterKey}
	for _, o := range opts {
		o.applyPrice(p)
	}
	return p
}

// PerUnit sets a metered price's amount per unit of usage.
func PerUnit(m Money) PriceOption {
	return priceFunc(func(p *PriceDef) { p.UnitAmount = NewMoney(m.Amount, m.Currency) })
}

// Meter sets a metered price's provider event name.
func Meter(name string) PriceOption { return priceFunc(func(p *PriceDef) { p.MeterEvent = name }) }

type perSeatOption struct{}

func (perSeatOption) applyPlan(d *PlanDef)   { d.perSeat = true }
func (perSeatOption) applyPrice(p *PriceDef) { p.PerSeat = true }

// PerSeat bills a licensed price per seat. On a plan it applies to all of
// the plan's licensed prices.
func PerSeat() interface {
	PlanOption
	PriceOption
} {
	return perSeatOption{}
}

type versionOption int

func (v versionOption) applyPlan(d *PlanDef)   { d.Version = int(v) }
func (v versionOption) applyPrice(p *PriceDef) { p.Version = int(v) }

// Version sets the version of a price, or on a plan the default version of
// its prices. Raising it mints new lookup keys; list the old prices with
// their old version to keep them for grandfathered subscribers:
//
//	Plan("seller", "Seller", Version(2),
//		Monthly(USD(5900)),
//		Monthly(USD(4900), Version(1)))
func Version(v int) interface {
	PlanOption
	PriceOption
} {
	return versionOption(v)
}

// MinSeats sets the smallest quantity.
func MinSeats(n int64) PlanOption { return planFunc(func(d *PlanDef) { d.MinSeats = n }) }

// MaxSeats sets the largest quantity.
func MaxSeats(n int64) PlanOption { return planFunc(func(d *PlanDef) { d.MaxSeats = n }) }

// TrialDays sets the length of the plan's trial.
func TrialDays(n int) PlanOption { return planFunc(func(d *PlanDef) { d.TrialDays = n }) }

// Features grants named features.
func Features(names ...string) PlanOption {
	return planFunc(func(d *PlanDef) { d.Features = append(d.Features, names...) })
}

// Limit sets a numeric entitlement, such as Limit("active_listings", 40).
func Limit(key string, v int64) PlanOption {
	return planFunc(func(d *PlanDef) {
		if d.Limits == nil {
			d.Limits = map[string]int64{}
		}
		d.Limits[key] = v
	})
}

// Description sets the plan's description.
func Description(s string) PlanOption { return planFunc(func(d *PlanDef) { d.Description = s }) }

// Popular marks the plan as the one to highlight.
func Popular() PlanOption { return planFunc(func(d *PlanDef) { d.Popular = true }) }

// Hidden keeps the plan out of plan pickers; existing subscribers keep it.
func Hidden() PlanOption { return planFunc(func(d *PlanDef) { d.Hidden = true }) }

// Catalog is the set of plans, defined in code. Provider price IDs are not
// part of it: SyncCatalog maps lookup keys to them in the Store.
type Catalog struct {
	plans  []*PlanDef
	byKey  map[string]*PlanDef
	prices map[string]*PriceDef
}

var keyRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// NewCatalog builds a catalog. It panics on an invalid definition, since a
// catalog is a package-level value fixed at compile time; use BuildCatalog
// for one built at run time.
func NewCatalog(plans ...*PlanDef) *Catalog {
	c, err := BuildCatalog(plans...)
	if err != nil {
		panic(err)
	}
	return c
}

// BuildCatalog builds a catalog and reports an invalid definition.
func BuildCatalog(plans ...*PlanDef) (*Catalog, error) {
	c := &Catalog{byKey: map[string]*PlanDef{}, prices: map[string]*PriceDef{}}
	for _, d := range plans {
		if !keyRE.MatchString(d.Key) {
			return nil, fmt.Errorf("tally: plan key %q must match %s", d.Key, keyRE)
		}
		if _, dup := c.byKey[d.Key]; dup {
			return nil, fmt.Errorf("tally: duplicate plan %q", d.Key)
		}
		if d.MinSeats < 0 || (d.MaxSeats > 0 && d.MaxSeats < d.MinSeats) {
			return nil, fmt.Errorf("tally: plan %q has invalid seat bounds", d.Key)
		}
		if d.Version == 0 {
			d.Version = 1
		}
		newest := map[string]int{}
		for _, p := range d.Prices {
			if p.Version == 0 {
				p.Version = d.Version
			}
			if d.perSeat && !p.Metered {
				p.PerSeat = true
			}
			if p.Metered {
				if !keyRE.MatchString(p.MeterKey) {
					return nil, fmt.Errorf("tally: plan %q meter key %q must match %s", d.Key, p.MeterKey, keyRE)
				}
				if p.UnitAmount.Currency == "" || p.UnitAmount.Amount < 0 {
					return nil, fmt.Errorf("tally: metered price %s needs PerUnit", p.LookupKey())
				}
				if p.MeterEvent == "" {
					p.MeterEvent = p.MeterKey
				}
			} else if p.Amount.Currency == "" || p.Amount.Amount < 0 {
				return nil, fmt.Errorf("tally: price %s needs a non-negative amount with a currency", p.LookupKey())
			}
			key := p.LookupKey()
			if _, dup := c.prices[key]; dup {
				return nil, fmt.Errorf("tally: duplicate price %s", key)
			}
			c.prices[key] = p
			newest[p.slot()] = max(newest[p.slot()], p.Version)
		}
		for _, p := range d.Prices {
			p.Legacy = p.Version < newest[p.slot()]
		}
		c.byKey[d.Key] = d
		c.plans = append(c.plans, d)
	}
	return c, nil
}

// Plans returns every plan and add-on, in declaration order.
func (c *Catalog) Plans() []*PlanDef { return slices.Clone(c.plans) }

// Plan returns the plan called key.
func (c *Catalog) Plan(key string) (*PlanDef, bool) {
	d, ok := c.byKey[key]
	return d, ok
}

// Price returns the price with a lookup key, legacy versions included.
func (c *Catalog) Price(lookupKey string) (*PriceDef, bool) {
	p, ok := c.prices[lookupKey]
	return p, ok
}

// Prices returns every price, legacy versions included, ordered by plan
// declaration and then by declaration within the plan.
func (c *Catalog) Prices() []*PriceDef {
	var out []*PriceDef
	for _, d := range c.plans {
		out = append(out, d.Prices...)
	}
	return out
}
