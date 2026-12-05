package tally

import (
	"fmt"
	"strconv"
	"strings"
)

// Money is an amount in a currency's minor unit (cents for USD) with an
// ISO 4217 code in upper case. There are no floats anywhere in tally.
type Money struct {
	Amount   int64
	Currency string
}

// NewMoney returns amount minor units of currency.
func NewMoney(amount int64, currency string) Money {
	return Money{Amount: amount, Currency: strings.ToUpper(currency)}
}

// USD returns cents US dollars.
func USD(cents int64) Money { return Money{Amount: cents, Currency: "USD"} }

// EUR returns cents euros.
func EUR(cents int64) Money { return Money{Amount: cents, Currency: "EUR"} }

// GBP returns pence pounds sterling.
func GBP(pence int64) Money { return Money{Amount: pence, Currency: "GBP"} }

// IsZero reports whether the amount is zero.
func (m Money) IsZero() bool { return m.Amount == 0 }

// Add returns m + o. Both must share a currency, or one must be the zero
// Money.
func (m Money) Add(o Money) (Money, error) {
	switch {
	case m.Currency == "":
		return o, nil
	case o.Currency == "" || o.Currency == m.Currency:
		return Money{Amount: m.Amount + o.Amount, Currency: m.Currency}, nil
	}
	return Money{}, fmt.Errorf("tally: cannot add %s to %s", o.Currency, m.Currency)
}

// Mul returns m times n.
func (m Money) Mul(n int64) Money { return Money{Amount: m.Amount * n, Currency: m.Currency} }

// zeroDecimal lists currencies whose minor unit is the major unit.
var zeroDecimal = map[string]bool{
	"BIF": true, "CLP": true, "DJF": true, "GNF": true, "JPY": true, "KMF": true, "KRW": true,
	"MGA": true, "PYG": true, "RWF": true, "UGX": true, "VND": true, "VUV": true, "XAF": true,
	"XOF": true, "XPF": true,
}

var symbols = map[string]string{"USD": "$", "EUR": "€", "GBP": "£", "JPY": "¥", "CAD": "CA$", "AUD": "A$"}

// Format renders m for people: "$49.00", "€12.50", "¥500", "12.00 CHF".
// Negative amounts get a leading minus.
func (m Money) Format() string {
	amt := m.Amount
	sign := ""
	if amt < 0 {
		sign, amt = "-", -amt
	}
	var num string
	if zeroDecimal[m.Currency] {
		num = groupThousands(strconv.FormatInt(amt, 10))
	} else {
		num = groupThousands(strconv.FormatInt(amt/100, 10)) + fmt.Sprintf(".%02d", amt%100)
	}
	if s, ok := symbols[m.Currency]; ok {
		return sign + s + num
	}
	return sign + num + " " + m.Currency
}

// String is Format.
func (m Money) String() string { return m.Format() }

func groupThousands(s string) string {
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	head := len(s) % 3
	if head > 0 {
		b.WriteString(s[:head])
	}
	for i := head; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// ProviderName names a billing provider.
type ProviderName string

// The known providers. ProviderFake is tallytest's in-memory provider.
const (
	ProviderStripe ProviderName = "stripe"
	ProviderPaddle ProviderName = "paddle"
	ProviderPolar  ProviderName = "polar"
	ProviderFake   ProviderName = "fake"
)
