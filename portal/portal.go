// Package portal is tally's self-serve customer billing portal: current
// plan and lifecycle banner, plan picker with proration preview, seats,
// cancel and resume, invoices, and hand-offs to the provider's hosted pages.
//
// It is PCI SAQ A by construction: no page collects a card number, expiry,
// or CVV, and no page loads a provider script. Payment capture and payment
// method changes always leave for the provider's own page.
//
// Every response carries a strict nonce CSP (no 'unsafe-inline', no
// 'unsafe-eval'), every POST is CSRF-checked, every billable route runs the
// kind's tally Authorizer and fails closed, and every interactive piece is a
// registered @alpinejs/csp component over a plain HTML form that works with
// JavaScript off.
//
//	p := portal.New(svc, portal.WithBrand(portal.Brand{Name: "Homelytics"}),
//		portal.WithActorFunc(currentUser))
//	mux.Handle("/billing/", http.StripPrefix("/billing", p))
package portal

import (
	"context"
	"crypto/rand"
	"net/http"
	"net/url"
	"strings"

	"github.com/fletchhq/fletch/alpine"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/router/secure"
	"github.com/fletchhq/tally"
)

// Mode is how much of billing the portal does in-app.
type Mode int

const (
	// Hybrid is the default: plans, seats, cancel, resume, and invoices are
	// in-app; checkout and payment methods go to the provider's hosted pages.
	Hybrid Mode = iota
	// Hosted shows the plan read-only and sends every change to the
	// provider's customer portal.
	Hosted
	// Native is Hybrid without the provider portal footer, and starts new
	// subscriptions in-app when a payment method is already on file.
	Native
)

// Brand is the app's name and logo in the portal's bar.
type Brand struct {
	Name    string
	LogoURL string
}

// Theme restyles the portal. The default is monochrome. Colors are hex
// (#rgb or #rrggbb); text on the accent is derived for contrast.
type Theme struct {
	// Accent is the light-mode accent, such as "#0f766e".
	Accent string
	// AccentDark is the dark-mode accent. Default: Accent, or near-white
	// when Accent is unset.
	AccentDark string
	// Scheme forces "light" or "dark"; empty follows the system.
	Scheme string
}

// Actor is the signed-in user, as the app knows them.
type Actor struct {
	ID   string
	Name string
	// Billables are the entities the user may switch between, in menu
	// order. Each is still checked with its kind's Authorizer.
	Billables []tally.BillableRef
}

// ActorFunc returns the signed-in user of a request.
type ActorFunc func(r *http.Request) (Actor, bool)

// ReceiptRenderer renders a branded receipt for a paid invoice, such as a
// PDF made with fletch/pdf. The provider's invoice PDF stays the legal
// invoice; the receipt is optional.
type ReceiptRenderer func(ctx context.Context, b tally.Billable, inv tally.Invoice) ([]byte, error)

// Option configures a Portal.
type Option func(*Portal)

// WithBrand sets the name and logo.
func WithBrand(b Brand) Option { return func(p *Portal) { p.brand = b } }

// WithTheme sets the accent and color scheme. New panics on a color that is
// not hex.
func WithTheme(t Theme) Option { return func(p *Portal) { p.theme = t } }

// WithMode sets Hybrid, Hosted, or Native.
func WithMode(m Mode) Option { return func(p *Portal) { p.mode = m } }

// WithKinds limits the portal to some billable kinds of the service.
func WithKinds(kinds ...string) Option {
	return func(p *Portal) { p.kinds = append(p.kinds, kinds...) }
}

// WithActorFunc tells the portal who is signed in, for the entity switcher
// and for the kind and root redirects. Authorization never depends on it:
// it is always the kind's Authorizer.
func WithActorFunc(fn ActorFunc) Option { return func(p *Portal) { p.actor = fn } }

// WithCSRF sets the CSRF signing secret, at least 32 bytes. Without it
// each process signs with a random secret, which suits a single node.
func WithCSRF(secret []byte) Option {
	return func(p *Portal) { p.secret = append([]byte(nil), secret...) }
}

// WithReceiptRenderer adds a receipt link to paid invoices.
func WithReceiptRenderer(fn ReceiptRenderer) Option { return func(p *Portal) { p.receipt = fn } }

// WithStaticPrefix sets the URL path the pages load the portal's CSS and
// JavaScript from. The default is the portal's own /assets route. Serve
// AssetHandler there when you change it.
func WithStaticPrefix(prefix string) Option {
	return func(p *Portal) { p.static = strings.TrimRight(prefix, "/") }
}

// WithPublicURL sets the portal's external URL, such as
// "https://app.example.com/billing", for the return URLs given to the
// provider. Without it they are built from the request.
func WithPublicURL(u string) Option { return func(p *Portal) { p.publicRaw = u } }

// Portal is the billing portal. It is an http.Handler; mount it on a path
// with http.StripPrefix or on its own host.
type Portal struct {
	svc       *tally.Service
	brand     Brand
	theme     Theme
	mode      Mode
	kinds     []string
	actor     ActorFunc
	secret    []byte
	receipt   ReceiptRenderer
	static    string
	publicRaw string
	public    *url.URL

	assets  *assetSet
	csrfTLS func(http.Handler) http.Handler
	csrfRaw func(http.Handler) http.Handler
	handler http.Handler
}

// New returns a portal over svc. It panics on an invalid theme color, an
// unparsable public URL, or a CSRF secret shorter than 32 bytes.
func New(svc *tally.Service, opts ...Option) *Portal {
	p := &Portal{svc: svc}
	for _, o := range opts {
		o(p)
	}
	if p.secret == nil {
		p.secret = make([]byte, 32)
		if _, err := rand.Read(p.secret); err != nil {
			panic("portal: no randomness: " + err.Error())
		}
	}
	if p.publicRaw != "" {
		u, err := url.Parse(p.publicRaw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			panic("portal: WithPublicURL needs an absolute http(s) URL, got " + p.publicRaw)
		}
		u.Path = strings.TrimRight(u.Path, "/")
		p.public = u
	}
	theme, err := themeCSS(p.theme)
	if err != nil {
		panic("portal: " + err.Error())
	}
	p.assets = newAssetSet(theme, alpine.New())
	csrf := func(secure bool) func(http.Handler) http.Handler {
		mw, err := auth.CSRF(p.secret, auth.WithCSRFCookie("tally_csrf"), auth.WithCSRFSecure(secure))
		if err != nil {
			panic("portal: " + err.Error())
		}
		return mw
	}
	p.csrfTLS, p.csrfRaw = csrf(true), csrf(false)
	p.handler = secure.New(securityHeaders())(http.HandlerFunc(p.dispatch))
	return p
}

// securityHeaders is secure.Default with form-action widened to https:, so
// a form that answers with a redirect to the provider's hosted page is
// not blocked. Scripts and styles stay 'self' plus the request's nonce.
func securityHeaders() secure.Config {
	c := secure.Default()
	c.CSP["form-action"] = []string{"'self'", "https:"}
	return c
}

// ServeHTTP implements http.Handler.
func (p *Portal) ServeHTTP(w http.ResponseWriter, r *http.Request) { p.handler.ServeHTTP(w, r) }

// AssetHandler serves the portal's CSS and JavaScript under any prefix,
// for WithStaticPrefix.
func (p *Portal) AssetHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.assets.serve(w, r, strings.Trim(r.URL.Path, "/"))
	})
}

func (p *Portal) dispatch(w http.ResponseWriter, r *http.Request) {
	rel := strings.Trim(r.URL.Path, "/")
	if name, ok := strings.CutPrefix(rel, "assets/"); ok {
		p.assets.serve(w, r, name)
		return
	}
	mw := p.csrfRaw
	if r.TLS != nil || (p.public != nil && p.public.Scheme == "https") {
		mw = p.csrfTLS
	}
	mw(http.HandlerFunc(p.route)).ServeHTTP(w, r)
}

// mountBase is the path the portal is mounted under: the request URI's path
// less the path the portal sees, so http.StripPrefix and host mounts both
// produce correct links.
func mountBase(r *http.Request) string {
	full := r.URL.Path
	if r.RequestURI != "" {
		if u, err := url.ParseRequestURI(r.RequestURI); err == nil {
			full = u.Path
		}
	}
	base, ok := strings.CutSuffix(full, r.URL.Path)
	if !ok {
		return ""
	}
	return strings.TrimRight(base, "/")
}

func (p *Portal) allowsKind(kind string) bool {
	if len(p.kinds) > 0 {
		found := false
		for _, k := range p.kinds {
			found = found || k == kind
		}
		if !found {
			return false
		}
	}
	for _, k := range p.svc.Kinds() {
		if k.Name == kind {
			return true
		}
	}
	return false
}

func (p *Portal) route(w http.ResponseWriter, r *http.Request) {
	var segs []string
	if rel := strings.Trim(r.URL.Path, "/"); rel != "" {
		for _, s := range strings.Split(rel, "/") {
			u, err := url.PathUnescape(s)
			if err != nil || u == "" {
				http.NotFound(w, r)
				return
			}
			segs = append(segs, u)
		}
	}
	base := mountBase(r)
	switch len(segs) {
	case 0:
		p.redirectToActor(w, r, base, "")
		return
	case 1:
		if !p.allowsKind(segs[0]) {
			http.NotFound(w, r)
			return
		}
		p.redirectToActor(w, r, base, segs[0])
		return
	}
	if !p.allowsKind(segs[0]) {
		http.NotFound(w, r)
		return
	}
	rc, ok := p.open(w, r, base, tally.Ref(segs[0], segs[1]))
	if !ok {
		return
	}
	page := ""
	if len(segs) > 2 {
		page = segs[2]
	}
	if len(segs) == 4 && page == "receipt" {
		if !onlyMethods(w, r, http.MethodGet, http.MethodHead) {
			return
		}
		p.serveReceipt(rc, segs[3])
		return
	}
	if len(segs) > 3 {
		http.NotFound(w, r)
		return
	}
	p.serveBillable(rc, page)
}

func onlyMethods(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	for _, m := range methods {
		if r.Method == m {
			return true
		}
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

func (p *Portal) serveBillable(rc *reqCtx, page string) {
	get := []string{http.MethodGet, http.MethodHead}
	inApp := p.mode != Hosted
	switch {
	case page == "" && onlyMethods(rc.w, rc.r, get...):
		p.overview(rc, "")
	case page == "plans" && onlyMethods(rc.w, rc.r, get...):
		p.plans(rc, nil, "", http.StatusOK)
	case page == "invoices" && onlyMethods(rc.w, rc.r, get...):
		p.invoices(rc)
	case page == "details" && onlyMethods(rc.w, rc.r, get...):
		p.details(rc)
	case page == "return" && onlyMethods(rc.w, rc.r, get...):
		p.checkoutReturn(rc)
	case page == "checkout" && onlyMethods(rc.w, rc.r, http.MethodPost):
		p.checkout(rc)
	case page == "provider-portal" && onlyMethods(rc.w, rc.r, http.MethodPost):
		p.providerPortal(rc)
	case inApp && page == "preview" && onlyMethods(rc.w, rc.r, get...):
		p.preview(rc)
	case inApp && page == "swap" && onlyMethods(rc.w, rc.r, http.MethodPost):
		p.swap(rc)
	case inApp && page == "seats" && onlyMethods(rc.w, rc.r, http.MethodPost):
		p.seats(rc)
	case inApp && (page == "cancel" || page == "resume"):
		switch rc.r.Method {
		case http.MethodGet, http.MethodHead:
			p.overview(rc, page)
		case http.MethodPost:
			p.cancelOrResume(rc, page)
		default:
			onlyMethods(rc.w, rc.r, http.MethodGet, http.MethodHead, http.MethodPost)
		}
	case !isPage(page, inApp):
		http.NotFound(rc.w, rc.r)
	}
}

func isPage(page string, inApp bool) bool {
	switch page {
	case "", "plans", "invoices", "details", "return", "checkout", "provider-portal":
		return true
	case "preview", "swap", "seats", "cancel", "resume":
		return inApp
	}
	return false
}

func (p *Portal) redirectToActor(w http.ResponseWriter, r *http.Request, base, kind string) {
	if p.actor != nil {
		if a, ok := p.actor(r); ok {
			for _, ref := range a.Billables {
				if (kind == "" || ref.Type == kind) && p.allowsKind(ref.Type) && p.svc.Authorize(r.Context(), ref) == nil {
					http.Redirect(w, r, base+"/"+url.PathEscape(ref.Type)+"/"+url.PathEscape(ref.ID), http.StatusSeeOther)
					return
				}
			}
		}
	}
	http.NotFound(w, r)
}
