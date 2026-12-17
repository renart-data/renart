-- +goose Up
-- +goose StatementBegin
-- attempts counts how many times the executor ran the unit's task, retries
-- included; 0 means the unit never ran or predates attempt tracking.
ALTER TABLE pipeline_run_units
    ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0);
-- A resumed run keeps the original plan and records the units it did not run
-- again as skipped rows that point at the run whose execution they came from.
-- It is plain provenance, not a foreign key, so pruning the old run never
-- blocks or rewrites a later run.
ALTER TABLE pipeline_run_units
    ADD COLUMN reused_from_run_id TEXT
        CHECK (reused_from_run_id IS NULL OR reused_from_run_id <> '');
-- A run can be resumed once: the resumed run takes over its unfinished units,
-- so a second resume would run them again. The UNIQUE key makes that atomic.
-- resumed_from_run_id is provenance, not a foreign key, so pruning the
-- original run never blocks or rewrites the run that resumed it.
CREATE TABLE pipeline_run_resumes (
    run_id TEXT PRIMARY KEY,
    resumed_from_run_id TEXT NOT NULL UNIQUE CHECK (resumed_from_run_id <> ''),
    FOREIGN KEY(run_id) REFERENCES pipeline_runs(id) ON DELETE CASCADE
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE pipeline_run_resumes;
ALTER TABLE pipeline_run_units DROP COLUMN reused_from_run_id;
ALTER TABLE pipeline_run_units DROP COLUMN attempts;
-- +goose StatementEnd
