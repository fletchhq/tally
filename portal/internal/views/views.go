// Package views holds the portal's Crest templates and the data they render.
// Every type here is plain data: the portal package fills it, the generated
// _crest.go files render it.
package views

import "github.com/fletchhq/fletch/crest"

// Layout is the page chrome: head, brand bar, heading, tabs, and flash.
type Layout struct {
	Title        string
	Nonce        string
	StyleHref    string
	ThemeHref    string
	ScriptHref   string
	AlpineHref   string
	Scheme       string
	BrandName    string
	BrandLogo    string
	BrandInitial string
	BackHref     string
	Heading      string
	Lead         string
	Switcher     Switcher
	Tabs         []Tab
	Flash        string
	Error        string
	Children     crest.Component
}

// Tab is one section tab of a billable's portal.
type Tab struct {
	Key    string
	Label  string
	Short  string
	Href   string
	Count  string
	Active bool
}

// Switcher is the billing entity menu.
type Switcher struct {
	Name   string
	Ref    string
	Short  string
	Others []Entity
}

// Entity is one billable the signed-in user may switch to.
type Entity struct {
	Name string
	Ref  string
	Href string
}

// Hosted is a hand-off to a provider page: always an outlined button with
// an arrow and a caption naming the provider. Href is a GET link to a URL
// the provider already gave us; otherwise the button posts Action.
type Hosted struct {
	Label   string
	Href    string
	Action  string
	CSRF    string
	Caption string
	Tone    string
	Wide    bool
}

// Banner is the one lifecycle notice above the plan card. Hosted are the
// provider hand-offs; Action is the one in-app step, such as resuming.
type Banner struct {
	Tone         string
	Title        string
	Message      string
	Hosted       []Hosted
	ActionLabel  string
	ActionHref   string
	ActionTarget string
}

// KV is one labelled row of a card.
type KV struct {
	Label string
	Value string
	Note  string
}

// Seats is the seats-in-use panel of the plan card.
type Seats struct {
	Quantity  int64
	Max       int64
	Unit      string
	Available string
	Segments  []bool
}

// PlanCard is the current plan on the overview.
type PlanCard struct {
	Name        string
	LookupKey   string
	StatusLabel string
	StatusTone  string
	Price       string
	Per         string
	EndsNote    string
	Rows        []KV
	Seats       *Seats
}

// UsageRow is one metered price's usage this period.
type UsageRow struct {
	Name     string
	Meter    string
	Quantity string
	Amount   string
}

// Usage is the metered usage section.
type Usage struct {
	Period   string
	Estimate string
	Rows     []UsageRow
}

// Payment is the default payment method summary. No card data is ever
// collected: Brand, Last4, and expiry are read back from the provider. An
// empty Last4 means there is no payment method on file.
type Payment struct {
	Brand    string
	Last4    string
	Expiry   string
	BilledTo string
	Provider string
	Update   Hosted
}

// Overview is the billing overview of one billable.
type Overview struct {
	Banner       *Banner
	Plan         *PlanCard
	PlansHref    string
	SeatsHref    string
	CancelHref   string
	PastDue      bool
	CanChange    bool
	CanCancel    bool
	Hosted       bool
	Manage       *Hosted
	Usage        *Usage
	Payment      *Payment
	PortalFooter *Hosted
	Provider     string
	Cancel       *CancelModal
	Resume       *ResumeModal
	Empty        *Empty
}

// CancelModal confirms a cancellation at period end.
type CancelModal struct {
	Open      bool
	Plan      string
	Entity    string
	AccessEnd string
	DaysLeft  string
	EndDay    string
	Bullets   []string
	Action    string
	CSRF      string
	BackHref  string
}

// ResumeModal confirms resuming a canceled subscription on its grace
// period.
type ResumeModal struct {
	Open     bool
	Plan     string
	Message  string
	Action   string
	CSRF     string
	BackHref string
}

// PlanColumn is one plan lane of the picker.
type PlanColumn struct {
	Key        string
	Name       string
	Monthly    string
	Yearly     string
	Per        string
	Current    bool
	Popular    bool
	Ineligible string
	Trial      string
	CTA        string
	CTAKind    string
	Action     string
	Method     string
	CSRF       string
	Seats      int64
	Summary    string
	Hosted     *Hosted
}

// CompareRow is one feature or limit row of the picker.
type CompareRow struct {
	Label  string
	Values []CompareCell
}

// CompareCell is one value of a CompareRow.
type CompareCell struct {
	Text    string
	Check   bool
	None    bool
	Current bool
}

// SeatStepper is the seat adjuster below the picker.
type SeatStepper struct {
	Action    string
	Plan      string
	Interval  string
	Current   int64
	Min       int64
	Max       int64
	Unit      string
	UnitMinor int64
	Currency  string
	Base      int64
	Bounds    string
	Summary   string
	Detail    string
}

// Plans is the plan picker.
type Plans struct {
	Yearly       bool
	MonthlyHref  string
	YearlyHref   string
	Saves        string
	Columns      []PlanColumn
	Rows         []CompareRow
	Ineligible   []string
	PastDue      bool
	Stepper      *SeatStepper
	Confirm      *Confirm
	ProviderNote string
	// ProviderCaption sits under checkout hand-offs.
	ProviderCaption string
}

// Line is one line of a proration preview.
type Line struct {
	Label  string
	Amount string
	Credit bool
}

// Confirm is the proration confirm modal.
type Confirm struct {
	Title    string
	Sub      string
	Lines    []Line
	Total    string
	Then     string
	Payment  string
	Note     string
	Action   string
	CSRF     string
	Plan     string
	Interval string
	Seats    int64
	Submit   string
	BackHref string
}

// InvoiceRow is one invoice of the list.
type InvoiceRow struct {
	Date       string
	Number     string
	Status     string
	StatusTone string
	Period     string
	Amount     string
	PayURL     string
	PDFURL     string
	ReceiptURL string
	Open       bool
	Void       bool
}

// StatusOption is one choice of the invoice status filter.
type StatusOption struct {
	Value    string
	Label    string
	Selected bool
}

// Invoices is the invoice list.
type Invoices struct {
	Action   string
	Statuses []StatusOption
	Rows     []InvoiceRow
	Showing  string
	PageText string
	PrevHref string
	NextHref string
	Empty    string
	Email    string
}

// Details is the billing details tab.
type Details struct {
	Rows []KV
	Edit *Hosted
}

// Sca is the "confirm your payment" hand-off after a change that needs
// customer authentication.
type Sca struct {
	Plan    string
	Confirm Hosted
	Back    string
}

// Empty is the overview of a billable with no plan.
type Empty struct {
	Title     string
	Message   string
	PlansHref string
}

// HostedButton renders one Hosted hand-off.
type HostedButton struct{ H Hosted }

// BannerView renders the lifecycle banner.
type BannerView struct{ B *Banner }

// CancelDialog renders the cancel modal.
type CancelDialog struct{ M *CancelModal }

// ResumeDialog renders the resume modal.
type ResumeDialog struct{ M *ResumeModal }

// ConfirmDialog renders the proration confirm modal.
type ConfirmDialog struct{ M *Confirm }
