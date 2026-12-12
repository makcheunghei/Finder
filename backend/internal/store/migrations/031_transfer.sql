CREATE TABLE finder_transfer_journal (
    job_id TEXT NOT NULL,
    ordinal INTEGER NOT NULL,
    branch TEXT NOT NULL,
    plan BLOB NOT NULL,
    report TEXT NOT NULL CHECK (json_type(report) = 'object'),
    PRIMARY KEY (job_id, ordinal, branch),
    FOREIGN KEY (job_id, ordinal) REFERENCES finder_job_items(job_id, ordinal) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- Planned children are projected directly from their parent's durable plan.
-- A branch which publishes is still the original ordinal for scheduling,
-- but owns independent filesystem state, counters and a displayed item.
CREATE VIEW finder_job_merge_parts AS
SELECT p.job_id, p.ordinal,
       CASE WHEN p.branch = '.' THEN child.value->>'$.Name'
            ELSE p.branch || '/' || (child.value->>'$.Name') END AS branch,
       (p.report->>'$.SortKey') || '!' || hex(child.value->>'$.Name') AS sort_key,
       COALESCE(c.report->>'$.From', (p.report->>'$.From') || '/' || (child.value->>'$.Name')) AS from_path,
       COALESCE(c.report->>'$.To', (p.report->>'$.To') || '/' || (child.value->>'$.Name')) AS to_path,
       COALESCE(c.report->>'$.State', 'queued') AS state,
       COALESCE(c.report->>'$.Copied', 0) AS copied,
       COALESCE(c.report->>'$.Total', CASE WHEN child.value->>'$.Known' = 1 THEN child.value->>'$.Size' ELSE 0 END) AS total,
       COALESCE(c.report->>'$.Known', child.value->>'$.Known') AS known
  FROM finder_transfer_journal AS p
  JOIN json_each(p.report, '$.Children') AS child
  LEFT JOIN finder_transfer_journal AS c ON c.job_id=p.job_id AND c.ordinal=p.ordinal
       AND c.branch = CASE WHEN p.branch = '.' THEN child.value->>'$.Name'
                           ELSE p.branch || '/' || (child.value->>'$.Name') END
 WHERE p.report->>'$.Merge' = 1;
