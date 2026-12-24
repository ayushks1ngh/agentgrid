-- The sweeper now also looks for payments abandoned mid-flight (INITIATED,
-- VALIDATED, DEBIT_HELD), so its index must cover those states too (ADR-019).
DROP INDEX IF EXISTS txn_stuck;
CREATE INDEX txn_unfinished ON txn (state, updated_at)
    WHERE state IN (1, 2, 3, 4, 5, 9, 10, 11);
-- INITIATED, VALIDATED, DEBIT_HELD, CREDIT_SENT, CAPTURED, DEEMED, REVERSAL_PENDING, REVERSING
