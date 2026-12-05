package portal

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/alpine"
)

var (
	//go:embed assets/portal.css
	portalCSS []byte
	//go:embed assets/portal.js
	portalJS []byte
)

const (
	assetCSS   = "portal.css"
	assetJS    = "portal.js"
	assetTheme = "theme.css"
)

type asset struct {
	body  []byte
	ctype string
	etag  string
}

func newAsset(body []byte, ctype string) *asset {
	sum := sha256.Sum256(body)
	return &asset{body: body, ctype: ctype, etag: hex.EncodeToString(sum[:6])}
}

// assetSet is what the portal serves under /assets: its stylesheet and
// script, the theme overrides, and the @alpinejs/csp build.
type assetSet struct {
	byName     map[string]*asset
	theme      *asset
	alpine     http.Handler
	alpineName string
	alpinePath string
}

func newAssetSet(theme []byte, b *alpine.Bundle) *assetSet {
	s := &assetSet{byName: map[string]*asset{
		assetCSS: newAsset(portalCSS, "text/css; charset=utf-8"),
		assetJS:  newAsset(portalJS, "text/javascript; charset=utf-8"),
	}}
	if theme != nil {
		s.theme = newAsset(theme, "text/css; charset=utf-8")
		s.byName[assetTheme] = s.theme
	}
	for _, path := range b.Paths() {
		if name := strings.TrimPrefix(path, alpine.Prefix); strings.HasPrefix(name, "alpine-csp.") {
			s.alpine, s.alpineName, s.alpinePath = b.Handler(), "alpine/"+name, path
		}
	}
	return s
}

func (s *assetSet) serve(w http.ResponseWriter, r *http.Request, name string) {
	if name == s.alpineName && s.alpine != nil {
		r2 := r.Clone(r.Context())
		r2.URL.Path, r2.URL.RawPath = s.alpinePath, ""
		w.Header().Set("X-Content-Type-Options", "nosniff")
		s.alpine.ServeHTTP(w, r2)
		return
	}
	a := s.byName[name]
	if a == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	h := w.Header()
	h.Set("Content-Type", a.ctype)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("ETag", `"`+a.etag+`"`)
	if r.URL.Query().Get("v") == a.etag {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "public, max-age=300")
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(a.body))
}

// assetURL is the versioned URL of a portal asset.
func (p *Portal) assetURL(base, name string) string {
	prefix := p.static
	if prefix == "" {
		prefix = base + "/assets"
	}
	v := ""
	if a := p.assets.byName[name]; a != nil {
		v = "?v=" + a.etag
	}
	return prefix + "/" + name + v
}

var hexColor = regexp.MustCompile(`^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)

// themeCSS is the custom-property override for t, or nil for the default
// theme. Text on the accent is picked for contrast, never configured.
func themeCSS(t Theme) ([]byte, error) {
	switch t.Scheme {
	case "", "light", "dark":
	default:
		return nil, fmt.Errorf("theme scheme %q must be light, dark, or empty", t.Scheme)
	}
	if t.Accent == "" && t.AccentDark == "" {
		return nil, nil
	}
	light, dark := t.Accent, t.AccentDark
	if light == "" {
		light = "#18181b"
	}
	if dark == "" {
		dark = light
		if t.Accent == "" {
			dark = "#fafafa"
		}
	}
	for _, c := range []string{light, dark} {
		if !hexColor.MatchString(c) {
			return nil, fmt.Errorf("theme color %q must be #rgb or #rrggbb", c)
		}
	}
	return fmt.Appendf(nil, ":root{--tally-accent:light-dark(%s,%s);--tally-on-accent:light-dark(%s,%s)}\n",
		light, dark, onColor(light), onColor(dark)), nil
}

// onColor is near-black or white, whichever reads better on c by WCAG
// relative luminance.
func onColor(c string) string {
	h := strings.TrimPrefix(c, "#")
	if len(h) == 3 {
		h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
	}
	lum := 0.0
	for i, w := range []float64{0.2126, 0.7152, 0.0722} {
		v, _ := strconv.ParseUint(h[i*2:i*2+2], 16, 8)
		s := float64(v) / 255
		if s <= 0.04045 {
			s /= 12.92
		} else {
			s = math.Pow((s+0.055)/1.055, 2.4)
		}
		lum += w * s
	}
	// Contrast with white is 1.05/(L+0.05); with #18181b about (L+0.05)/0.06.
	if 1.05/(lum+0.05) >= (lum+0.05)/0.0597 {
		return "#ffffff"
	}
	return "#18181b"
}
