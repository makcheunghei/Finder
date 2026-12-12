-- :catalog is the checked-in main or index entry from schema-catalog.json.
-- Every emitted name comes from that catalog. Metadata is compared, never echoed.
WITH
known_tables AS (
    SELECT key AS name, value AS spec, json_extract(value, '$.optional') AS optional
    FROM json_each(:catalog, '$.tables')
),
known_objects AS (
    SELECT json_extract(value, '$.type') AS kind,
           json_extract(value, '$.name') AS name,
           json_extract(value, '$.table') AS table_name
    FROM json_each(:catalog, '$.objects')
),
tables AS (
    SELECT name, type, ncol, wr, strict
    FROM pragma_table_list
    WHERE schema = 'main' AND name <> 'sqlite_schema'
),
known_columns AS (
    SELECT t.name AS table_name, json_extract(c.value, '$.name') AS name, c.value AS spec
    FROM known_tables t, json_each(t.spec, '$.columns') c
),
present_columns AS (
    SELECT t.name AS table_name, c.name, c.type, c."notnull", c.pk, c.hidden
    FROM known_tables t JOIN tables p ON p.name = t.name AND p.type = 'table'
    JOIN pragma_table_xinfo(t.name, 'main') c
),
object_checks AS (
    SELECT e.name, e.type, k.name IS NOT NULL AS known
    FROM main.sqlite_schema e
    LEFT JOIN known_objects k ON k.kind = e.type AND k.name = e.name AND k.table_name = e.tbl_name
    WHERE e.type IN ('index', 'trigger', 'view')
),
revision_group AS (
    SELECT
        (SELECT COUNT(*) FROM tables WHERE name IN ('finder_index_epoch', 'finder_index_revisions') AND type = 'table')
        + (SELECT COUNT(*) FROM object_checks WHERE known AND type = 'trigger' AND name IN
            ('finder_index_revised_insert', 'finder_index_revised_delete', 'finder_index_revised_update'))
        AS members
)
SELECT 'database' AS section, 'unknown_tables' AS label, COUNT(*) AS value
FROM tables t LEFT JOIN known_tables k ON k.name = t.name
WHERE t.type <> 'view' AND (k.name IS NULL OR t.type <> 'table')
UNION ALL
SELECT 'database', 'unknown_indexes_triggers_views', COUNT(*) FROM object_checks WHERE NOT known
UNION ALL
SELECT 'database', 'missing_required_tables', COUNT(*)
FROM known_tables k WHERE NOT k.optional AND NOT EXISTS (
    SELECT 1 FROM tables t WHERE t.name = k.name AND t.type = 'table'
)
UNION ALL
SELECT 'database', 'missing_objects_for_present_tables', COUNT(*)
FROM known_objects k JOIN tables t ON t.name = k.table_name AND t.type = 'table'
WHERE NOT EXISTS (SELECT 1 FROM object_checks e WHERE e.known AND e.type = k.kind AND e.name = k.name)
  AND NOT (json_extract(:catalog, '$.lazy_index_revisions') IS 1 AND k.kind = 'trigger'
           AND k.name IN ('finder_index_revised_insert', 'finder_index_revised_delete', 'finder_index_revised_update'))
UNION ALL
SELECT 'database', 'index_revisions_state', CASE members WHEN 0 THEN 0 WHEN 5 THEN 2 ELSE 1 END
FROM revision_group WHERE json_extract(:catalog, '$.lazy_index_revisions') IS 1
UNION ALL
SELECT 'table_present', k.name, COUNT(t.name) FROM known_tables k
LEFT JOIN tables t ON t.name = k.name AND t.type = 'table' GROUP BY k.name
UNION ALL
SELECT 'unknown_columns', t.name, COUNT(c.name)
FROM known_tables t LEFT JOIN present_columns c ON c.table_name = t.name
LEFT JOIN known_columns k ON k.table_name = t.name AND k.name = c.name
WHERE k.name IS NULL GROUP BY t.name
UNION ALL
SELECT 'changed_or_missing_columns', t.name, COUNT(*)
FROM known_tables t JOIN tables p ON p.name = t.name AND p.type = 'table'
JOIN known_columns k ON k.table_name = t.name
LEFT JOIN present_columns c ON c.table_name = k.table_name AND c.name = k.name
WHERE c.name IS NULL OR c.type <> json_extract(k.spec, '$.type')
    OR c."notnull" <> json_extract(k.spec, '$.notnull')
    OR c.pk <> json_extract(k.spec, '$.pk') OR c.hidden <> json_extract(k.spec, '$.hidden')
GROUP BY t.name
UNION ALL
SELECT 'table_flags_changed', k.name, COUNT(*)
FROM known_tables k JOIN tables t ON t.name = k.name AND t.type = 'table'
WHERE t.wr <> 0 OR t.strict <> 0 GROUP BY k.name
ORDER BY section, label;
