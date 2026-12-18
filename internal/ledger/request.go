package ledger

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Limits on a single request. They bound the work one call can cause.
const (
	MaxLegs           = 100
	maxKeyLen         = 200
	maxDescriptionLen = 500
	maxAccountIDLen   = 100
)

var currencyRE = regexp.MustCompile(`^[A-Z]{3}$`)

var (
	ErrInvalid           = errors.New("invalid request")
	ErrAccountNotFound   = errors.New("account not found")
	ErrAccountExists     = errors.New("account already exists")
	ErrInsufficientFunds = errors.New("insufficient funds")
	ErrKeyReuse          = errors.New("idempotency key already used with a different request")
	ErrBusy              = errors.New("too much contention, retry later")
)

// Leg moves Amount minor units on one account. Positive raises the balance,
// negative lowers it.
type Leg struct {
	AccountID string `json:"account_id"`
	Amount    int64  `json:"amount"`
}

// Request is one transaction: legs that sum to zero, in a single currency.
type Request struct {
	IdempotencyKey string
	Currency       string
	Description    string
	Legs           []Leg
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// validText reports whether s can be stored in a Postgres text column: valid
// UTF-8 and no NUL byte. Anything else would reach the database and come back
// as an internal error, which a client would retry forever.
func validText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// Validate checks everything that can be checked without the database.
func (r Request) Validate() error {
	switch {
	case r.IdempotencyKey == "":
		return invalid("idempotency key is required")
	case len(r.IdempotencyKey) > maxKeyLen:
		return invalid("idempotency key is longer than %d bytes", maxKeyLen)
	case !validText(r.IdempotencyKey):
		return invalid("idempotency key must be valid UTF-8 without NUL bytes")
	case !currencyRE.MatchString(r.Currency):
		return invalid("currency must be three uppercase letters")
	case len(r.Description) > maxDescriptionLen:
		return invalid("description is longer than %d bytes", maxDescriptionLen)
	case !validText(r.Description):
		return invalid("description must be valid UTF-8 without NUL bytes")
	case len(r.Legs) < 2:
		return invalid("a transaction needs at least two legs")
	case len(r.Legs) > MaxLegs:
		return invalid("a transaction can have at most %d legs", MaxLegs)
	}

	seen := make(map[string]struct{}, len(r.Legs))
	var sum int64
	for _, l := range r.Legs {
		switch {
		case l.AccountID == "" || len(l.AccountID) > maxAccountIDLen || !validText(l.AccountID):
			return invalid("account id must be 1 to %d bytes of valid UTF-8 without NUL", maxAccountIDLen)
		case l.Amount == 0:
			return invalid("leg amount must not be zero")
		}
		if _, dup := seen[l.AccountID]; dup {
			return invalid("account %q appears in more than one leg", l.AccountID)
		}
		seen[l.AccountID] = struct{}{}

		next, ok := addInt64(sum, l.Amount)
		if !ok {
			return invalid("amounts overflow")
		}
		sum = next
	}
	if sum != 0 {
		return invalid("legs must sum to zero, got %d", sum)
	}
	return nil
}

// addInt64 adds without wrapping.
func addInt64(a, b int64) (int64, bool) {
	if (b > 0 && a > math.MaxInt64-b) || (b < 0 && a < math.MinInt64-b) {
		return 0, false
	}
	return a + b, true
}

// Fingerprint identifies the payload of a request, ignoring the idempotency
// key and the order of the legs. It is how a reused key with a different
// payload is told apart from a genuine retry.
func (r Request) Fingerprint() [sha256.Size]byte {
	legs := append([]Leg(nil), r.Legs...)
	sort.Slice(legs, func(i, j int) bool { return legs[i].AccountID < legs[j].AccountID })

	// Marshalling a fixed struct is deterministic: fields keep their order.
	b, _ := json.Marshal(struct {
		Currency    string `json:"currency"`
		Description string `json:"description"`
		Legs        []Leg  `json:"legs"`
	}{r.Currency, r.Description, legs})
	return sha256.Sum256(b)
}
