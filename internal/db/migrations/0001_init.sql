-- tallyd schema. Every invariant that can live in the database does, so a
-- bug in the Go code (or a second writer) cannot break it.

CREATE TABLE accounts (
    id             text        PRIMARY KEY,
    currency       char(3)     NOT NULL,
    allow_negative boolean     NOT NULL DEFAULT false,
    balance        bigint      NOT NULL DEFAULT 0,
    -- Hash of the newest entry on this account. 32 zero bytes means "no entries".
    chain_head     bytea       NOT NULL DEFAULT decode(repeat('00', 32), 'hex'),
    created_at     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (id, currency),
    CONSTRAINT balance_not_negative CHECK (allow_negative OR balance >= 0),
    CONSTRAINT chain_head_length    CHECK (octet_length(chain_head) = 32)
);

-- What an account is never changes. Without this, someone could flip
-- allow_negative, overdraw, repay and flip it back, and the history would look fine.
CREATE FUNCTION accounts_check_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.id <> OLD.id OR NEW.currency <> OLD.currency OR NEW.allow_negative <> OLD.allow_negative THEN
        RAISE EXCEPTION 'account % has a fixed id, currency and overdraft setting', OLD.id
            USING ERRCODE = 'TL003';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER accounts_identity BEFORE UPDATE ON accounts
    FOR EACH ROW EXECUTE FUNCTION accounts_check_identity();

CREATE TABLE transactions (
    id              uuid        PRIMARY KEY,
    idempotency_key text        NOT NULL,
    fingerprint     bytea       NOT NULL,
    currency        char(3)     NOT NULL,
    description     text        NOT NULL DEFAULT '',
    created_at      timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT transactions_idempotency_key_key UNIQUE (idempotency_key),
    UNIQUE (id, currency)
);

CREATE TABLE entries (
    id             bigserial   PRIMARY KEY,
    transaction_id uuid        NOT NULL,
    account_id     text        NOT NULL,
    currency       char(3)     NOT NULL,
    amount         bigint      NOT NULL CHECK (amount <> 0),
    prev_hash      bytea       NOT NULL CHECK (octet_length(prev_hash) = 32),
    hash           bytea       NOT NULL CHECK (octet_length(hash) = 32),
    created_at     timestamptz NOT NULL DEFAULT now(),
    -- An entry must use the same currency as its account and its transaction.
    FOREIGN KEY (account_id, currency)     REFERENCES accounts (id, currency),
    FOREIGN KEY (transaction_id, currency) REFERENCES transactions (id, currency),
    UNIQUE (transaction_id, account_id)
);

CREATE INDEX entries_account_idx ON entries (account_id, id);

-- Applying an entry moves the balance and the chain head in the same
-- statement. The WHERE clause makes the insert fail unless the entry really
-- extends the current head, so the chain cannot fork.
CREATE FUNCTION entries_apply() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE accounts
       SET balance = balance + NEW.amount,
           chain_head = NEW.hash
     WHERE id = NEW.account_id
       AND chain_head = NEW.prev_hash;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'entry does not extend the chain of account %', NEW.account_id
            USING ERRCODE = 'TL001';
    END IF;
    RETURN NULL;
END $$;

CREATE TRIGGER entries_apply AFTER INSERT ON entries
    FOR EACH ROW EXECUTE FUNCTION entries_apply();

-- Deferred to commit: a transaction may be built entry by entry, but it must
-- sum to zero by the time it commits.
CREATE FUNCTION entries_check_zero_sum() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    total numeric;
BEGIN
    SELECT COALESCE(SUM(amount), 0) INTO total
      FROM entries WHERE transaction_id = NEW.transaction_id;
    IF total <> 0 THEN
        RAISE EXCEPTION 'transaction % sums to %, not zero', NEW.transaction_id, total
            USING ERRCODE = 'TL002';
    END IF;
    RETURN NULL;
END $$;

CREATE CONSTRAINT TRIGGER entries_zero_sum AFTER INSERT ON entries
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION entries_check_zero_sum();

-- A transaction needs at least two entries by commit time.
CREATE FUNCTION transactions_check_entries() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (SELECT count(*) FROM entries WHERE transaction_id = NEW.id) < 2 THEN
        RAISE EXCEPTION 'transaction % has fewer than two entries', NEW.id
            USING ERRCODE = 'TL002';
    END IF;
    RETURN NULL;
END $$;

CREATE CONSTRAINT TRIGGER transactions_have_entries AFTER INSERT ON transactions
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW EXECUTE FUNCTION transactions_check_entries();

-- Append only: history is never edited, only added to.
CREATE FUNCTION forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% on % is not allowed, the ledger is append-only', TG_OP, TG_TABLE_NAME
        USING ERRCODE = 'TL003';
END $$;

CREATE TRIGGER entries_append_only BEFORE UPDATE OR DELETE ON entries
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER entries_no_wipe BEFORE TRUNCATE ON entries
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
CREATE TRIGGER transactions_append_only BEFORE UPDATE OR DELETE ON transactions
    FOR EACH ROW EXECUTE FUNCTION forbid_change();
CREATE TRIGGER transactions_no_wipe BEFORE TRUNCATE ON transactions
    FOR EACH STATEMENT EXECUTE FUNCTION forbid_change();
