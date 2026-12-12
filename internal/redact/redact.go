// Package redact finds personal data in prompts before they leave the network.
//
// The detectors are deliberately simple regular expressions with a checksum
// where one exists (IBAN mod 97, card numbers via Luhn). A checksum turns a
// noisy pattern into a precise one: a random 16 digit order number almost never
// passes Luhn, a real card number always does.
package redact

import (
	"fmt"
	"math/big"
	"net/netip"
	"regexp"
	"strings"
)

// Kind names a category of personal data.
type Kind string

// The categories the gateway detects.
const (
	Email Kind = "EMAIL"
	IBAN  Kind = "IBAN"
	Card  Kind = "CARD"
	Phone Kind = "PHONE"
	IPv4  Kind = "IP"
)

// Mode is a team's policy for personal data.
type Mode string

// Supported policies.
const (
	ModeOff    Mode = "off"    // forward as is
	ModeRedact Mode = "redact" // replace with placeholders, then forward
	ModeBlock  Mode = "block"  // reject the request
)

// ParseMode validates a mode string from config or the admin API.
func ParseMode(s string) (Mode, error) {
	switch Mode(s) {
	case ModeOff, ModeRedact, ModeBlock:
		return Mode(s), nil
	case "":
		return ModeRedact, nil
	}
	return "", fmt.Errorf("unknown redaction mode %q (want off, redact or block)", s)
}

type detector struct {
	kind  Kind
	re    *regexp.Regexp
	valid func(string) bool
}

// Order matters: IBANs and card numbers contain digit runs that the phone
// pattern would otherwise claim.
var detectors = []detector{
	{Email, regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}`), nil},
	{IBAN, regexp.MustCompile(`\b[A-Z]{2}[0-9]{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,3})?\b`), validIBAN},
	{Card, regexp.MustCompile(`\b(?:[0-9][ \-]?){12,18}[0-9]\b`), validCard},
	{Phone, regexp.MustCompile(`(?:\+[0-9]{1,3}[ \-]?(?:\(0\)[ \-]?)?[0-9]{2,4}[ \-/]?[0-9]{3,}(?:[ \-][0-9]{2,})?|\b0[0-9]{2,4}[ \-/]?[0-9]{5,8}\b)`), nil},
	{IPv4, regexp.MustCompile(`\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}\b`), validIPv4},
}

// Redactor rewrites text for one request. The same value always maps to the
// same placeholder, so "mail [EMAIL_1] and cc [EMAIL_1]" still reads sensibly
// to the model and the answer can be mapped back by the caller if needed.
type Redactor struct {
	seen   map[string]string
	counts map[Kind]int
}

// New returns a Redactor with empty state.
func New() *Redactor {
	return &Redactor{seen: map[string]string{}, counts: map[Kind]int{}}
}

// Redact replaces every detected value in s with a placeholder.
func (r *Redactor) Redact(s string) string {
	for _, d := range detectors {
		s = d.re.ReplaceAllStringFunc(s, func(match string) string {
			if d.valid != nil && !d.valid(match) {
				return match
			}
			key := string(d.kind) + "\x00" + normalize(match)
			if p, ok := r.seen[key]; ok {
				return p
			}
			r.counts[d.kind]++
			p := fmt.Sprintf("[%s_%d]", d.kind, r.counts[d.kind])
			r.seen[key] = p
			return p
		})
	}
	return s
}

// Counts returns how many distinct values of each kind were replaced.
func (r *Redactor) Counts() map[Kind]int {
	out := make(map[Kind]int, len(r.counts))
	for k, v := range r.counts {
		out[k] = v
	}
	return out
}

// Total is the number of distinct values replaced across all kinds.
func (r *Redactor) Total() int {
	n := 0
	for _, v := range r.counts {
		n += v
	}
	return n
}

// Detect reports what Redact would replace without keeping the result.
func Detect(s string) map[Kind]int {
	r := New()
	r.Redact(s)
	return r.Counts()
}

func normalize(s string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, strings.ToLower(s))
}

func digitsOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// validCard applies the Luhn checksum.
func validCard(s string) bool {
	d := digitsOnly(s)
	if len(d) < 13 || len(d) > 19 {
		return false
	}
	sum := 0
	double := false
	for i := len(d) - 1; i >= 0; i-- {
		n := int(d[i] - '0')
		if double {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
		double = !double
	}
	return sum%10 == 0
}

// validIBAN checks the ISO 13616 mod 97 checksum.
func validIBAN(s string) bool {
	s = strings.ReplaceAll(strings.ToUpper(s), " ", "")
	if len(s) < 15 || len(s) > 34 {
		return false
	}
	rearranged := s[4:] + s[:4]
	var b strings.Builder
	for _, r := range rearranged {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			fmt.Fprintf(&b, "%d", r-'A'+10)
		default:
			return false
		}
	}
	n, ok := new(big.Int).SetString(b.String(), 10)
	if !ok {
		return false
	}
	return new(big.Int).Mod(n, big.NewInt(97)).Int64() == 1
}

func validIPv4(s string) bool {
	addr, err := netip.ParseAddr(s)
	if err != nil || !addr.Is4() {
		return false
	}
	// Version numbers like 1.2.3.4 are rare in prompts, but loopback and
	// unspecified addresses carry no personal information at all.
	return !addr.IsLoopback() && !addr.IsUnspecified()
}
