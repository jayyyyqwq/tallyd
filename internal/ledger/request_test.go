package ledger

import (
	"errors"
	"math"
	"strings"
	"testing"
)

func valid() Request {
	return Request{
		IdempotencyKey: "k-1",
		Currency:       "USD",
		Description:    "rent",
		Legs: []Leg{
			{AccountID: "alice", Amount: -500},
			{AccountID: "bob", Amount: 500},
		},
	}
}

func TestValidateAcceptsBalancedRequest(t *testing.T) {
	if err := valid().Validate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateRejects(t *testing.T) {
	tests := map[string]func(*Request){
		"empty key":          func(r *Request) { r.IdempotencyKey = "" },
		"long key":           func(r *Request) { r.IdempotencyKey = strings.Repeat("k", 201) },
		"lowercase currency": func(r *Request) { r.Currency = "usd" },
		"long currency":      func(r *Request) { r.Currency = "USDX" },
		"long description":   func(r *Request) { r.Description = strings.Repeat("d", 501) },
		"one leg":            func(r *Request) { r.Legs = r.Legs[:1] },
		"no legs":            func(r *Request) { r.Legs = nil },
		"zero amount":        func(r *Request) { r.Legs[0].Amount, r.Legs[1].Amount = 0, 0 },
		"empty account":      func(r *Request) { r.Legs[0].AccountID = "" },
		"duplicate account":  func(r *Request) { r.Legs[1].AccountID = "alice" },
		"does not sum to 0":  func(r *Request) { r.Legs[1].Amount = 499 },
		"too many legs":      func(r *Request) { r.Legs = manyLegs(MaxLegs + 1) },
		"NUL in key":         func(r *Request) { r.IdempotencyKey = "a\x00b" },
		"bad UTF-8 in key":   func(r *Request) { r.IdempotencyKey = "\xff\xfe" },
		"NUL in description": func(r *Request) { r.Description = "x\x00y" },
		"NUL in account id":  func(r *Request) { r.Legs[0].AccountID = "al\x00ice" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			r := valid()
			mutate(&r)
			err := r.Validate()
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("want ErrInvalid, got %v", err)
			}
		})
	}
}

func TestValidateRejectsOverflowThatWrapsToZero(t *testing.T) {
	// MaxInt64 + 1 wraps to MinInt64, and MinInt64 + MinInt64 wraps to 0.
	// A naive running sum would call this balanced.
	r := valid()
	r.Legs = []Leg{
		{AccountID: "a", Amount: math.MaxInt64},
		{AccountID: "b", Amount: 1},
		{AccountID: "c", Amount: math.MinInt64},
		{AccountID: "d", Amount: math.MinInt64},
	}
	if err := r.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
}

func TestFingerprintIgnoresLegOrderAndKey(t *testing.T) {
	a := valid()
	b := valid()
	b.IdempotencyKey = "k-2"
	b.Legs[0], b.Legs[1] = b.Legs[1], b.Legs[0]
	if a.Fingerprint() != b.Fingerprint() {
		t.Fatal("same payload must give the same fingerprint")
	}
}

func TestFingerprintChangesWithPayload(t *testing.T) {
	base := valid().Fingerprint()
	tests := map[string]func(*Request){
		"amount":      func(r *Request) { r.Legs[0].Amount, r.Legs[1].Amount = -501, 501 },
		"account":     func(r *Request) { r.Legs[1].AccountID = "carol" },
		"currency":    func(r *Request) { r.Currency = "EUR" },
		"description": func(r *Request) { r.Description = "other" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			r := valid()
			mutate(&r)
			if r.Fingerprint() == base {
				t.Fatal("fingerprint did not change")
			}
		})
	}
}

func manyLegs(n int) []Leg {
	legs := make([]Leg, n)
	for i := range legs {
		legs[i] = Leg{AccountID: string(rune('a'+i%26)) + strings.Repeat("x", i/26), Amount: 1}
	}
	legs[n-1].Amount = -int64(n - 1)
	return legs
}
