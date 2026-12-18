package audit

import "testing"

var base = Entry{TransactionID: "tx-1", AccountID: "acc-a", Currency: "USD", Amount: -100}

func TestNextMatchesVersionOneHash(t *testing.T) {
	const want = "1d5764d713f82f7f5f4c4cd3fa0662fa492146b9b1e3f924cabedbd4389f0ab9"
	if got := Next(Genesis, base).String(); got != want {
		t.Fatalf("version 1 audit hash = %s, want %s", got, want)
	}
}

func TestNextChangesWithEveryField(t *testing.T) {
	want := Next(Genesis, base)

	mutations := map[string]Entry{
		"transaction": {TransactionID: "tx-2", AccountID: base.AccountID, Currency: base.Currency, Amount: base.Amount},
		"account":     {TransactionID: base.TransactionID, AccountID: "acc-b", Currency: base.Currency, Amount: base.Amount},
		"currency":    {TransactionID: base.TransactionID, AccountID: base.AccountID, Currency: "EUR", Amount: base.Amount},
		"amount":      {TransactionID: base.TransactionID, AccountID: base.AccountID, Currency: base.Currency, Amount: -101},
	}
	for name, e := range mutations {
		if Next(Genesis, e) == want {
			t.Errorf("changing %s did not change the hash", name)
		}
	}
}

func TestNextChangesWithPrevious(t *testing.T) {
	var other Hash
	other[0] = 1
	if Next(Genesis, base) == Next(other, base) {
		t.Fatal("previous hash must feed into the next one")
	}
}

func TestEncodingIsUnambiguous(t *testing.T) {
	// Without length prefixes these two would concatenate to the same bytes.
	a := Entry{TransactionID: "ab", AccountID: "c", Currency: "USD", Amount: 1}
	b := Entry{TransactionID: "a", AccountID: "bc", Currency: "USD", Amount: 1}
	if Next(Genesis, a) == Next(Genesis, b) {
		t.Fatal("field boundaries must be part of the encoding")
	}
}

func TestChainDetectsReordering(t *testing.T) {
	e1 := Entry{TransactionID: "t1", AccountID: "a", Currency: "USD", Amount: 5}
	e2 := Entry{TransactionID: "t2", AccountID: "a", Currency: "USD", Amount: 7}

	forward := Next(Next(Genesis, e1), e2)
	backward := Next(Next(Genesis, e2), e1)
	if forward == backward {
		t.Fatal("order of entries must change the head")
	}
}

func TestHashString(t *testing.T) {
	if got := Genesis.String(); len(got) != 64 {
		t.Fatalf("want 64 hex chars, got %d", len(got))
	}
}

func TestParseRoundTrip(t *testing.T) {
	h := Next(Genesis, base)
	got, err := Parse(h.Bytes())
	if err != nil || got != h {
		t.Fatalf("round trip failed: %v %v", got, err)
	}
	if _, err := Parse([]byte{1, 2, 3}); err == nil {
		t.Fatal("short input must be rejected")
	}
}
