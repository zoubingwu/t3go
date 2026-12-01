ALTER TABLE workflow_runs ADD COLUMN subject_kind TEXT;

ALTER TABLE workflow_runs ADD COLUMN subject_key TEXT;

ALTER TABLE workflow_runs ADD COLUMN subject_url TEXT;

ALTER TABLE workflow_runs ADD COLUMN subject_json TEXT;

CREATE INDEX IF NOT EXISTS workflow_runs_subject ON workflow_runs (subject_key)
    WHERE subject_key IS NOT NULL;

CREATE INDEX IF NOT EXISTS workflow_runs_subject_url ON workflow_runs (subject_url)
    WHERE subject_url IS NOT NULL;
