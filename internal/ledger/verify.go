package ledger

import (
	"bytes"
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/jayyyyqwq/tallyd/internal/audit"
)

// Violation kinds reported by Verify.
const (
	KindHashMismatch  = "hash_mismatch"   // an entry's stored hash does not match its contents
	KindChainBreak    = "chain_break"     // an entry does not extend the one before it
	KindHeadMismatch  = "head_mismatch"   // the account's head is not its newest entry's hash
	KindBalance       = "balance"         // balance differs from the sum of entries
	KindNegative      = "negative"        // a non-overdraft account is below zero
	KindZeroSum       = "zero_sum"        // a transaction does not sum to zero
	KindEmptyTx       = "empty_tx"        // a transaction has no entries
	KindNotEnoughLegs = "too_few_entries" // a transaction has fewer than two entries
)

// Violation is one broken invariant.
type Violation struct {
	Kind    string `json:"kind"`
	Subject string `json:"subject"`
	Detail  string `json:"detail"`
}

// Report is the outcome of Verify. Heads maps every account to its chain head;
// publishing them somewhere the database owner cannot edit makes the log
// tamper-evident even against someone who rewrites the whole chain.
type Report struct {
	Accounts     int               `json:"accounts"`
	Transactions int64             `json:"transactions"`
	Entries      int64             `json:"entries"`
	Heads        map[string]string `json:"heads"`
	Violations   []Violation       `json:"violations"`
}

// OK reports whether every invariant held.
func (r Report) OK() bool { return len(r.Violations) == 0 }

type accountState struct {
	head          audit.Hash
	balance       int64
	allowNegative bool
	running       audit.Hash // chain position reached while walking entries
	seen          bool
}

// Verify re-checks every invariant from the stored data alone, without
// trusting the triggers: hash chains, balances, zero-sum, overdrafts.
// It reads from one snapshot, so it is safe to run against a live ledger.
func (s *Service) Verify(ctx context.Context) (Report, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Report{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only transaction

	rep := Report{Heads: map[string]string{}, Violations: []Violation{}}

	accounts, err := loadAccountStates(ctx, tx)
	if err != nil {
		return Report{}, err
	}
	rep.Accounts = len(accounts)

	if err := walkChains(ctx, tx, accounts, &rep); err != nil {
		return Report{}, err
	}
	for id, a := range accounts {
		if !a.seen && a.head != audit.Genesis {
			rep.add(KindHeadMismatch, id, "account has no entries but its head is not the genesis hash")
		}
		if !a.allowNegative && a.balance < 0 {
			rep.add(KindNegative, id, fmt.Sprintf("balance is %d", a.balance))
		}
		rep.Heads[id] = a.head.String()
	}

	if err := checkBalances(ctx, tx, &rep); err != nil {
		return Report{}, err
	}
	if err := checkTransactions(ctx, tx, &rep); err != nil {
		return Report{}, err
	}
	return rep, tx.Commit(ctx)
}

func (r *Report) add(kind, subject, detail string) {
	r.Violations = append(r.Violations, Violation{Kind: kind, Subject: subject, Detail: detail})
}

func loadAccountStates(ctx context.Context, tx pgx.Tx) (map[string]*accountState, error) {
	rows, err := tx.Query(ctx, `SELECT id, allow_negative, balance, chain_head FROM accounts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]*accountState{}
	for rows.Next() {
		var id string
		var raw []byte
		a := &accountState{}
		if err := rows.Scan(&id, &a.allowNegative, &a.balance, &raw); err != nil {
			return nil, err
		}
		if a.head, err = audit.Parse(raw); err != nil {
			return nil, err
		}
		out[id] = a
	}
	return out, rows.Err()
}

// walkChains streams every entry once, per account in id order, and checks
// that each one extends its predecessor and hashes to what is stored.
func walkChains(ctx context.Context, tx pgx.Tx, accounts map[string]*accountState, rep *Report) error {
	rows, err := tx.Query(ctx,
		`SELECT id, transaction_id::text, account_id, currency, amount, prev_hash, hash
		   FROM entries ORDER BY account_id, id`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id                   int64
			txID, accountID, cur string
			amount               int64
			prevRaw, hashRaw     []byte
		)
		if err := rows.Scan(&id, &txID, &accountID, &cur, &amount, &prevRaw, &hashRaw); err != nil {
			return err
		}
		rep.Entries++

		acc, ok := accounts[accountID]
		if !ok {
			rep.add(KindChainBreak, accountID, fmt.Sprintf("entry %d belongs to an unknown account", id))
			continue
		}
		acc.seen = true

		subject := fmt.Sprintf("%s#%d", accountID, id)
		if !bytes.Equal(prevRaw, acc.running.Bytes()) {
			rep.add(KindChainBreak, subject, "entry does not extend the previous entry on this account")
		}
		stored, err := audit.Parse(hashRaw)
		if err != nil {
			return err
		}
		prev, err := audit.Parse(prevRaw)
		if err != nil {
			return err
		}
		want := audit.Next(prev, audit.Entry{TransactionID: txID, AccountID: accountID, Currency: cur, Amount: amount})
		if want != stored {
			rep.add(KindHashMismatch, subject, "stored hash does not match the entry contents")
		}
		acc.running = stored
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, a := range accounts {
		if a.seen && a.running != a.head {
			rep.add(KindHeadMismatch, id, "newest entry's hash differs from the account head")
		}
	}
	return nil
}

func checkBalances(ctx context.Context, tx pgx.Tx, rep *Report) error {
	rows, err := tx.Query(ctx,
		`SELECT a.id, a.balance, COALESCE(SUM(e.amount), 0)
		   FROM accounts a LEFT JOIN entries e ON e.account_id = a.id
		  GROUP BY a.id, a.balance
		 HAVING a.balance <> COALESCE(SUM(e.amount), 0)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var balance int64
		var sum string
		if err := rows.Scan(&id, &balance, &sum); err != nil {
			return err
		}
		rep.add(KindBalance, id, fmt.Sprintf("balance is %d but entries sum to %s", balance, sum))
	}
	return rows.Err()
}

func checkTransactions(ctx context.Context, tx pgx.Tx, rep *Report) error {
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM transactions`).Scan(&rep.Transactions); err != nil {
		return err
	}

	rows, err := tx.Query(ctx,
		`SELECT transaction_id::text, SUM(amount), count(*) FROM entries
		  GROUP BY transaction_id HAVING SUM(amount) <> 0 OR count(*) < 2`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, sum string
		var n int64
		if err := rows.Scan(&id, &sum, &n); err != nil {
			return err
		}
		if sum != "0" {
			rep.add(KindZeroSum, id, fmt.Sprintf("entries sum to %s", sum))
		}
		if n < 2 {
			rep.add(KindNotEnoughLegs, id, fmt.Sprintf("only %d entries", n))
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()

	empty, err := tx.Query(ctx,
		`SELECT t.id::text FROM transactions t
		  WHERE NOT EXISTS (SELECT 1 FROM entries e WHERE e.transaction_id = t.id)`)
	if err != nil {
		return err
	}
	defer empty.Close()
	for empty.Next() {
		var id string
		if err := empty.Scan(&id); err != nil {
			return err
		}
		rep.add(KindEmptyTx, id, "transaction has no entries")
	}
	return empty.Err()
}
