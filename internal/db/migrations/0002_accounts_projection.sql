-- Balances and chain heads are projections of the journal. Account creation
-- starts at genesis, and the entries_apply trigger owns subsequent changes.
CREATE FUNCTION accounts_check_projection() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.balance <> 0 OR NEW.chain_head <> decode(repeat('00', 32), 'hex') THEN
            RAISE EXCEPTION 'account % must start at genesis', NEW.id USING ERRCODE = 'TL004';
        END IF;
    ELSIF pg_trigger_depth() = 1 AND
          (NEW.balance IS DISTINCT FROM OLD.balance OR NEW.chain_head IS DISTINCT FROM OLD.chain_head) THEN
        RAISE EXCEPTION 'account % projection changes require a journal entry', NEW.id USING ERRCODE = 'TL004';
    END IF;
    RETURN NULL;
END $$;

-- A nested update in the shipped schema comes from entries_apply. Schema
-- owners can change or disable triggers, so this is a guard against ordinary
-- DML, not a boundary against a privileged administrator.
CREATE TRIGGER accounts_projection AFTER INSERT OR UPDATE ON accounts
    FOR EACH ROW EXECUTE FUNCTION accounts_check_projection();
