package portal

import (
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/fletchhq/tally"
)

func fmtDate(t time.Time, loc *time.Location) string { return t.In(loc).Format("Jan 2, 2006") }

func fmtShort(t time.Time, loc *time.Location) string { return t.In(loc).Format("Jan 2") }

func fmtDateTime(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("Jan 2, 2006 at 3:04 PM MST")
}

// fmtRange is "Dec 4 – Jan 4, 2027", with the year once when both ends
// share it.
func fmtRange(a, b time.Time, loc *time.Location) string {
	a, b = a.In(loc), b.In(loc)
	if a.Year() == b.Year() {
		return a.Format("Jan 2") + " – " + b.Format("Jan 2, 2006")
	}
	return a.Format("Jan 2, 2006") + " – " + b.Format("Jan 2, 2006")
}

// daysText rounds d up to whole days: "1 day", "30 days".
func daysText(d time.Duration) string {
	n := int(math.Ceil(d.Hours() / 24))
	if n < 0 {
		n = 0
	}
	if n == 1 {
		return "1 day"
	}
	return strconv.Itoa(n) + " days"
}

func shortPer(i tally.Interval) string {
	if i == tally.IntervalYear {
		return "yr"
	}
	return "mo"
}

func adverb(i tally.Interval) string {
	if i == tally.IntervalYear {
		return "Yearly"
	}
	return "Monthly"
}

// wholeMoney drops ".00" from round amounts, for plan prices.
func wholeMoney(m tally.Money) string {
	return strings.TrimSuffix(m.Format(), ".00")
}

// groupInt is n with thousands separators: "18,420".
func groupInt(n int64) string {
	s := strconv.FormatInt(n, 10)
	sign := ""
	if n < 0 {
		sign, s = "-", s[1:]
	}
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return sign + s
}

// humanize turns a key such as "active_listings" into "Active listings".
func humanize(key string) string {
	return upperFirst(strings.NewReplacer("_", " ", "-", " ", ".", " ").Replace(key))
}

func upperFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}
