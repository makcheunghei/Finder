-- Synthetic P2 state for accounts p2-workspace-a and p2-workspace-b.
-- Use Demo scoped to /first for A and to /second for B.
INSERT INTO finder_jobs (id, user_id, kind, state, source_name, path, destination, name, icon, verb, count, created, updated)
SELECT '00000000-0000-4000-8000-000000000201', id, 'upload', 'completed', 'Demo', '/first', '/first',
       'Fixture Upload', 'folder', '上傳', 101, 1767323045, 1767323046 FROM users WHERE username = 'p2-workspace-a'
UNION ALL
SELECT '00000000-0000-4000-8000-000000000202', id, 'trash', 'completed', 'Demo', '/second', '',
       'Fixture Trash', 'trash', '移至回收筒', 1, 1767323045, 1767323046 FROM users WHERE username = 'p2-workspace-b'
UNION ALL
SELECT '00000000-0000-4000-8000-000000000203', id, 'move', 'completed', 'Demo', '/first', '/first',
       'Outside scope', 'folder', '移動', 1, 1767323045, 1767323047 FROM users WHERE username = 'p2-workspace-a';

WITH RECURSIVE item(n) AS (VALUES (0) UNION ALL SELECT n + 1 FROM item WHERE n < 100)
INSERT INTO finder_job_items (job_id, ordinal, state, to_source, to_path)
SELECT id, n, 'completed', 'Demo', printf('/first/item-%03d.txt', n)
FROM item, finder_jobs WHERE id = '00000000-0000-4000-8000-000000000201';

INSERT INTO finder_job_items (job_id, ordinal, state, from_source, from_path)
SELECT id, 0, 'completed', 'Demo', '/second/b.txt' FROM finder_jobs WHERE id = '00000000-0000-4000-8000-000000000202';

INSERT INTO finder_job_items (job_id, ordinal, state, from_source, from_path, to_source, to_path)
SELECT id, 0, 'completed', 'Demo', '/second/private.txt', 'Demo', '/first/visible.txt'
FROM finder_jobs WHERE id = '00000000-0000-4000-8000-000000000203';

INSERT INTO finder_job_inputs (job_id, ordinal, size, offset, ready)
SELECT id, 0, 12, 12, 1 FROM finder_jobs WHERE id = '00000000-0000-4000-8000-000000000201';

INSERT INTO finder_job_input_chunks (job_id, ordinal, offset, size, sha256)
SELECT id, 0, 0, 12, '7509e5bda0c762d2bac7f90d758b5b2263fa01ccbc542ab5e3df163be08e6ca9'
FROM finder_jobs WHERE id = '00000000-0000-4000-8000-000000000201';

WITH RECURSIVE item(n) AS (VALUES (0) UNION ALL SELECT n + 1 FROM item WHERE n < 100)
INSERT INTO finder_trash (id, user_id, source_name, original_path, deleted_ns, size, is_dir)
SELECT printf('a-%03d', n), id, 'Demo', printf('/first/deleted-%03d.txt', n), 1767323045123456789, n, 0
FROM item, users WHERE username = 'p2-workspace-a';

INSERT INTO finder_trash (id, user_id, source_name, original_path, deleted_ns, size, is_dir)
SELECT 'b-001', id, 'Demo', '/second/deleted.txt', 1767323045123456789, 9, 0
FROM users WHERE username = 'p2-workspace-b'
UNION ALL
SELECT 'hidden-a', id, 'Demo', '/second/hidden.txt', 1767323045123456789, 99, 0
FROM users WHERE username = 'p2-workspace-a';
