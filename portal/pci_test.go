package portal_test

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/fletchhq/tally"
)

// The portal is PCI SAQ A: it never collects card data and never loads a
// provider's payment script. These guards fail the build when a template,
// an asset, or a rendered page breaks that.
var (
	cardField = regexp.MustCompile(`(?i)\b(name|id|autocomplete|x-model|data-stripe)\s*=\s*"[^"]*(cc-number|cc-exp|cc-csc|cc-name|cardnumber|card-number|card_number|card\[|cvv|cvc|security[-_ ]?code|exp[-_]?(month|year|date))`)
	payScript = regexp.MustCompile(`(?i)(js\.stripe\.com|stripe\.js|stripe-js|paddle\.js|cdn\.paddle\.com|\bStripe\s*\(|\bPaddle\.(Setup|Initialize|Checkout)|elements\.create|<iframe)`)
	scriptSrc = regexp.MustCompile(`(?i)<script\b[^>]*>`)
)

// pciViolations scans body. Rendered pages also get the script check:
// every <script> must load a same-origin file; templates only name their
// src through an expression, so source files skip it.
func pciViolations(body string, rendered bool) []string {
	var out []string
	for _, m := range cardField.FindAllString(body, -1) {
		out = append(out, "card field: "+m)
	}
	for _, m := range payScript.FindAllString(body, -1) {
		out = append(out, "payment script: "+m)
	}
	if !rendered {
		return out
	}
	for _, tag := range scriptSrc.FindAllString(body, -1) {
		src := regexp.MustCompile(`\ssrc="([^"]*)"`).FindStringSubmatch(tag)
		if src == nil || !strings.HasPrefix(src[1], "/") || strings.HasPrefix(src[1], "//") {
			out = append(out, "script that is not a same-origin file: "+tag)
		}
	}
	return out
}

func TestPCIGuardCatchesViolations(t *testing.T) {
	for _, bad := range []string{
		`<input name="cardnumber">`, `<input autocomplete="cc-number">`, `<input name="cc-exp">`,
		`<input id="card-cvc" name="cvc">`, `<input autocomplete="cc-csc">`, `<input name="card[number]">`,
		`<input name="exp_month">`, `<script src="https://js.stripe.com/v3/"></script>`,
		`<script nonce="x">Stripe("pk_live")</script>`, `<script src="https://cdn.paddle.com/paddle/v2/paddle.js"></script>`,
		`<iframe src="https://checkout.stripe.com"></iframe>`, `<script>alert(1)</script>`,
	} {
		if len(pciViolations(bad, true)) == 0 {
			t.Errorf("the PCI guard misses %s", bad)
		}
	}
	if v := pciViolations(`<script defer src="/billing/assets/portal.js" nonce="n"></script><input name="seats">`, true); len(v) != 0 {
		t.Errorf("the PCI guard flags a clean page: %v", v)
	}
}

func TestNoTemplateOrAssetCollectsCardData(t *testing.T) {
	var files []string
	for _, pat := range []string{"internal/views/*.crest", "internal/views/*.go", "assets/*", "*.go"} {
		m, err := filepath.Glob(pat)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	if len(files) < 15 {
		t.Fatalf("scanned only %d files: %v", len(files), files)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if v := pciViolations(string(b), false); len(v) > 0 {
			t.Errorf("%s: %v", f, v)
		}
	}
}

func TestNoRenderedPageCollectsCardData(t *testing.T) {
	w := newWorld(t)
	t1, t3 := tally.Ref("team", "t1"), tally.Ref("team", "t3")
	w.subscribe(t1, "pro", tally.Seats(4), tally.SkipTrial())
	w.fake.RequireAction()
	w.subscribe(t3, "business", tally.Seats(2))
	ada := w.as("ada")
	pages := []string{
		"/billing/team/t1", "/billing/team/t1/plans", "/billing/team/t1/plans?interval=year",
		"/billing/team/t1/preview?plan=business", "/billing/team/t1/preview?seats=7", "/billing/team/t1/cancel",
		"/billing/team/t1/invoices", "/billing/team/t1/details", "/billing/team/t3", "/billing/user/ada",
		"/billing/user/ada/plans", "/billing/user/ada/invoices", "/billing/assets/portal.js", "/billing/assets/portal.css",
	}
	for _, p := range pages {
		r := ada.get(p)
		if r.status >= 400 {
			t.Errorf("%s: %d", p, r.status)
		}
		if v := pciViolations(r.body, true); len(v) > 0 {
			t.Errorf("%s: %v", p, v)
		}
	}
	r := ada.post("/billing/team/t1/cancel", "/billing/team/t1", url.Values{})
	if v := pciViolations(r.body, true); len(v) > 0 {
		t.Errorf("cancel answer: %v", v)
	}
}
