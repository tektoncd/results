-- Reverting the baseline would delete all Results data. Refuse unless the
-- tables are empty; every record belongs to a result, so checking results is
-- sufficient. Idempotent like the up migration: re-running after a partial or
-- interrupted run must succeed.
SET LOCAL lock_timeout = '30s';

-- The checks are nested because PL/pgSQL plans a condition as one query, so
-- `results` must not be referenced unless it exists.
--
-- The lock keeps a Result from being committed between the check and the
-- DROP: it lasts until this file's transaction ends, and a new Record cannot
-- be inserted without its Result. A writer already holding records can
-- deadlock with the DROP below; PostgreSQL then aborts one side, and if it
-- aborts this file nothing has changed and it can be run again.
DO $$
BEGIN
    IF to_regclass('results') IS NOT NULL THEN
        LOCK TABLE results IN ACCESS EXCLUSIVE MODE;
        IF EXISTS (SELECT 1 FROM results) THEN
            RAISE EXCEPTION 'refusing to drop non-empty Results tables';
        END IF;
    END IF;
END
$$;

DROP TABLE IF EXISTS records;
DROP TABLE IF EXISTS results;
