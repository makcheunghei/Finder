CREATE TABLE finder_archive_stage (
    job_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    data BLOB NOT NULL,
    PRIMARY KEY (job_id, ordinal),
    FOREIGN KEY (job_id, ordinal) REFERENCES finder_job_items(job_id, ordinal) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;
