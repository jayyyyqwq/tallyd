// Package audit computes the per-account hash chain.
//
// Every ledger entry carries the hash of the previous entry on the same
// account, so editing or removing a past entry breaks every hash after it.
// The package is pure: no database, no clock, no randomness.
package audit

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
)

// Hash is one link of the chain.
type Hash [sha256.Size]byte

// Genesis is the head of an account that has no entries yet.
var Genesis Hash

// Entry is the part of a ledger entry that the chain commits to.
type Entry struct {
	TransactionID string
	AccountID     string
	Currency      string
	Amount        int64
}

const domain = "tallyd/entry/v1\x00"

// Next returns the hash that follows prev once e is appended.
//
// Strings are length-prefixed so that field boundaries are part of the
// encoding: ("ab","c") and ("a","bc") must not collide.
func Next(prev Hash, e Entry) Hash {
	h := sha256.New()
	h.Write([]byte(domain))
	h.Write(prev[:])
	for _, s := range []string{e.TransactionID, e.AccountID, e.Currency} {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	var amt [8]byte
	binary.BigEndian.PutUint64(amt[:], uint64(e.Amount))
	h.Write(amt[:])

	var out Hash
	copy(out[:], h.Sum(nil))
	return out
}

// Bytes returns the hash as a slice, for database columns.
func (h Hash) Bytes() []byte { return h[:] }

// String is the lowercase hex form, for logs and reports.
func (h Hash) String() string { return hex.EncodeToString(h[:]) }

// Parse converts a database value back into a Hash.
func Parse(b []byte) (Hash, error) {
	var h Hash
	if len(b) != len(h) {
		return h, fmt.Errorf("audit: hash must be %d bytes, got %d", len(h), len(b))
	}
	copy(h[:], b)
	return h, nil
}
