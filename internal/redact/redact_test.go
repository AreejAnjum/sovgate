package redact

import (
	"strings"
	"testing"
)

func TestRedactKinds(t *testing.T) {
	tests := []struct {
		name string
		in   string
		kind Kind
		want bool
	}{
		{"email", "write to anna.schmidt@example.de please", Email, true},
		{"iban de spaced", "IBAN DE89 3704 0044 0532 0130 00 for the refund", IBAN, true},
		{"iban de compact", "DE89370400440532013000", IBAN, true},
		{"iban bad checksum", "DE00 3704 0044 0532 0130 00", IBAN, false},
		{"visa test card", "card 4111 1111 1111 1111 exp 12/29", Card, true},
		{"card fails luhn", "order 4111 1111 1111 1112", Card, false},
		{"phone international", "call +49 7131 123456", Phone, true},
		{"phone german local", "Tel. 07131 9876543", Phone, true},
		{"ip", "login from 203.0.113.42 failed", IPv4, true},
		{"ip out of range", "value 300.1.2.3", IPv4, false},
		{"loopback ignored", "server on 127.0.0.1", IPv4, false},
		{"plain text", "the quarterly report looks fine", Email, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Detect(tt.in)[tt.kind] > 0
			if got != tt.want {
				t.Fatalf("Detect(%q)[%s] = %v, want %v (all: %v)", tt.in, tt.kind, got, tt.want, Detect(tt.in))
			}
		})
	}
}

func TestSameValueSamePlaceholder(t *testing.T) {
	r := New()
	out := r.Redact("mail a@b.de, then A@B.DE again, and c@d.de")
	if strings.Count(out, "[EMAIL_1]") != 2 || !strings.Contains(out, "[EMAIL_2]") {
		t.Fatalf("unexpected output %q", out)
	}
	if r.Counts()[Email] != 2 || r.Total() != 2 {
		t.Fatalf("counts = %v", r.Counts())
	}
}

func TestPlaceholdersSurviveSecondPass(t *testing.T) {
	r := New()
	once := r.Redact("card 4111111111111111 and +49 170 1234567")
	twice := r.Redact(once)
	if once != twice {
		t.Fatalf("second pass changed placeholders: %q -> %q", once, twice)
	}
	if strings.Contains(once, "4111") || strings.Contains(once, "1234567") {
		t.Fatalf("value leaked: %q", once)
	}
}

func TestParseMode(t *testing.T) {
	for _, s := range []string{"off", "redact", "block"} {
		if _, err := ParseMode(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if m, _ := ParseMode(""); m != ModeRedact {
		t.Fatalf("default mode = %s", m)
	}
	if _, err := ParseMode("loud"); err == nil {
		t.Fatal("expected error")
	}
}

func FuzzRedactNeverLeaksValidCard(f *testing.F) {
	f.Add("pay with 4111111111111111 today")
	f.Add("nothing here")
	f.Fuzz(func(t *testing.T, s string) {
		out := New().Redact(s)
		// Whatever Redact leaves behind must not contain a Luhn-valid card number
		// that the card detector would still find.
		if Detect(out)[Card] != 0 {
			t.Fatalf("card left in output: %q", out)
		}
	})
}

func BenchmarkRedact(b *testing.B) {
	text := strings.Repeat("Hello, my name is Anna and my mail is anna@example.de. ", 40)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		New().Redact(text)
	}
}
