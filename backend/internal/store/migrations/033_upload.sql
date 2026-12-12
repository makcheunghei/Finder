-- Augment the existing P2 inputs with the private staged object's identity.
-- The server derives the private name from the job and ordinal.
ALTER TABLE finder_job_inputs ADD COLUMN staged_identity TEXT
    CHECK (staged_identity IS NULL OR json_type(staged_identity) = 'object');
ALTER TABLE finder_job_inputs ADD COLUMN staged_revision TEXT
    CHECK (staged_revision IS NULL OR json_type(staged_revision) = 'object');

-- Freeze manifest paths so keep-both and directory merges can route their
-- descendants to the same directory even after the visible path is updated.
ALTER TABLE finder_job_items ADD COLUMN upload_path TEXT
    CHECK (upload_path IS NULL OR substr(upload_path, 1, 1) = '/');
CREATE UNIQUE INDEX finder_job_upload_paths ON finder_job_items(job_id, to_source, upload_path)
    WHERE upload_path IS NOT NULL;

-- The executor keeps its filesystem publication intent or atomic library
-- mutation receipt on the same durable job item used by the job engine.
ALTER TABLE finder_job_items ADD COLUMN mutation_receipt TEXT
    CHECK (mutation_receipt IS NULL OR json_type(mutation_receipt) = 'object');
