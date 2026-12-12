#!/usr/bin/env python3
"""Convert a frozen, normalized legacy SQLite backup pair into a fresh offline target.

Use two SQLite backup images from one quiesced cut. Committed WAL frames must
already be folded in and each destination backup must use journal_mode=DELETE.
The database images must be mode 0600 or 0400 under private directories
of mode 0700 or 0500.
Use physical paths and an absent --output name under a private directory.

Converter contract: migrate(old, new, ctx) -> dict[str, int]. Both connections
return sqlite3.Row. The driver owns the transactions, schema, and publication.
ctx is a dict with source_map (legacy alias to target ID), source_paths (target
ID to caller-supplied absolute files root), snapshot_time (UTC seconds),
source_config (frozen legacy policy), targets (candidate policy metadata), and
optional mcp_resource_url. Workspace builds its own reconciliation inputs
from those maps. It only examines paths explicitly supplied by the operator.
Each converter calls ctx.account(table, migrated=n, retired=n) for each legacy
table it consumes. One old row can contribute to several new tables, but it is
accounted once. Return only fixed metric names defined in converter code.
"""

import ctypes
from contextlib import closing, contextmanager, redirect_stderr, redirect_stdout
import importlib
import json
import math
import os
from pathlib import Path
import re
import secrets
import sqlite3
import stat
import sys
from urllib.parse import urlsplit

sys.dont_write_bytecode = True

from verify import (
    DEFAULT_BACKEND, Failure, Parser, absolute, allow_sql, attest, backend_migrations, checks,
    configure_writer, fingerprint, frozen_database, install_schema, open_directory, open_regular,
    quote, reference_schema, require_absent, run_cli,
)


P0 = Path(__file__).resolve().parents[3] / "docs/backend-rewrite/phase-0"
CONVERTERS = ("identity", "share_mcp", "workspace")
TARGET_FILE = "finder.sqlite"
# Keep historical audit in the frozen archive. The other two tables are
# implementation bookkeeping superseded by the cleanroom schema.
DRIVER_RETIRED = ("activity_log", "schema_version", "sqlite_sequence")
MAIN_REBUILT = ("index_info",)
INDEX_REBUILT = ("index_items", "finder_index_epoch", "finder_index_revisions")


def inspect_legacy(db, role):
    catalog = json.loads((P0 / "schema-catalog.json").read_text(encoding="utf-8"))[role]
    if role == "index":
        columns = {row[1] for row in db.execute("PRAGMA main.table_xinfo(index_items)")}
        if "created_time" not in columns:
            # P0 documents an older index shape before this upgrade.
            legacy = catalog["tables"]["index_items"]["columns"]
            catalog["tables"]["index_items"]["columns"] = [c for c in legacy if c["name"] != "created_time"]
    sql = (P0 / "sql/schema.sql").read_text(encoding="utf-8")
    sections = {}
    for section, label, count in db.execute(sql, {"catalog": json.dumps(catalog)}):
        sections.setdefault(section, {})[label] = count
    schema = sections["database"]
    schema_counts = {
        **schema,
        "column_mismatches": sum(sections.get("unknown_columns", {}).values())
        + sum(sections.get("changed_or_missing_columns", {}).values()),
        "table_flag_mismatches": sum(sections.get("table_flags_changed", {}).values()),
    }
    if any(value for label, value in schema_counts.items() if label != "index_revisions_state") or (
        schema.get("index_revisions_state") == 1
    ):
        raise Failure("legacy_schema_mismatch", {role: schema_counts})
    status = checks(db)
    if status["integrity_errors"] or status["foreign_key_violations"]:
        raise Failure("legacy_database_invalid", {role: status})
    rows = {
        name: db.execute(f"SELECT count(*) FROM main.{quote(name)}").fetchone()[0]
        for name, present in sections["table_present"].items() if present
    }
    if role == "main" and (
        rows["schema_version"] != 1
        or db.execute("SELECT version FROM main.schema_version").fetchone()[0] != 4
    ):
        raise Failure("legacy_schema_version_mismatch")
    return {"rows": rows, "schema": schema_counts, **status}


@contextmanager
def inspect_pair(main, index):
    with frozen_database(main) as (old, main_id), frozen_database(index) as (idx, index_id):
        if main_id == index_id:
            raise Failure("legacy_pair_alias")
        inventory = {"main": inspect_legacy(old, "main"), "index": inspect_legacy(idx, "index")}
        yield old, inventory


class Context(dict):
    def __init__(self, inventory, args, source_config, targets):
        super().__init__(source_map=dict(args.source_map), source_paths=dict(args.source_paths),
                         snapshot_time=args.snapshot_time, mcp_resource_url=args.mcp_resource_url,
                         source_config=source_config, targets=targets)
        self.inventory = inventory
        self.accounted = {}

    def account(self, table, *, migrated=0, retired=0):
        if table in DRIVER_RETIRED or table in MAIN_REBUILT or table in self.accounted:
            raise Failure("duplicate_disposition")
        limit = self.inventory.get(table)
        if any(type(n) is not int or n < 0 for n in (migrated, retired)) or (
            migrated + retired > (limit if limit is not None else 0)
        ):
            raise Failure("invalid_disposition")
        if limit is not None:
            self.accounted[table] = {"migrated": migrated, "retired": retired}

    def dispositions(self, index):
        main_report = {}
        for table, total in self.inventory.items():
            migrated = retired = rebuilt = 0
            if table in DRIVER_RETIRED:
                retired = total
            elif table in MAIN_REBUILT:
                rebuilt = total
            elif table in self.accounted:
                migrated = self.accounted[table]["migrated"]
                retired = self.accounted[table]["retired"]
            main_report[table] = {"migrated": migrated, "retired": retired, "rebuild": rebuilt,
                                  "unhandled": total - migrated - retired - rebuilt}
        index_report = {
            table: {"rebuild": total if table in INDEX_REBUILT else 0,
                    "unhandled": 0 if table in INDEX_REBUILT else total}
            for table, total in index.items()
        }
        return {"main": main_report, "index": index_report}


_ALLOWED_WRITES = {sqlite3.SQLITE_INSERT, sqlite3.SQLITE_UPDATE, sqlite3.SQLITE_DELETE}
_ALLOWED_READS = {sqlite3.SQLITE_SELECT, sqlite3.SQLITE_READ, sqlite3.SQLITE_FUNCTION,
                  sqlite3.SQLITE_RECURSIVE}
_READ_PRAGMAS = {"table_info", "table_xinfo", "table_list", "index_list", "foreign_key_list"}


def converter_authorizer(*, write):
    def authorize(action, arg1, arg2, database, _):
        if action in _ALLOWED_READS or action == sqlite3.SQLITE_PRAGMA and arg1 in _READ_PRAGMAS:
            return sqlite3.SQLITE_OK
        if (write and action in _ALLOWED_WRITES and database == "main"
                and arg1 != "schema_migrations" and not arg1.startswith("sqlite_")):
            return sqlite3.SQLITE_OK
        return sqlite3.SQLITE_DENY

    return authorize


def converter_locations(error, name):
    """Retain only bounded source-line numbers from the known converter module."""
    locations = []
    for _ in range(3):
        if error is None:
            break
        trace = error.__traceback__
        lines = []
        while trace is not None:
            if trace.tb_frame.f_globals.get("__name__") == name:
                lines.append(trace.tb_lineno)
            trace = trace.tb_next
        locations.extend(lines[-3:])
        error = error.__cause__ or error.__context__
    return list(dict.fromkeys(locations))


def convert(old, new, ctx):
    # Avoid converter tracebacks or accidental prints in counts-only output.
    with open(os.devnull, "w", encoding="utf-8") as quiet, redirect_stdout(quiet), redirect_stderr(quiet):
        old.set_authorizer(converter_authorizer(write=False))
        new.set_authorizer(converter_authorizer(write=True))
        try:
            counters = {}
            for name in CONVERTERS:
                try:
                    module = importlib.import_module(name)
                    values = module.migrate(old, new, ctx)
                except Failure:
                    raise
                except (Exception, SystemExit) as error:
                    diagnostics = {"converter_errors": {name: 1}}
                    lines = converter_locations(error, name)
                    if lines:
                        diagnostics["converter_source_lines"] = {name: lines}
                    raise Failure("converter_failed", diagnostics) from None
                if not isinstance(values, dict) or any(
                    not isinstance(key, str) or not re.fullmatch(r"[a-z][a-z0-9_]{0,79}", key)
                    or type(value) is not int or value < 0 for key, value in values.items()
                ):
                    raise Failure("invalid_converter_counters", {"converter_errors": {name: 1}})
                if not new.in_transaction or not old.in_transaction:
                    raise Failure("converter_interrupted_transaction", {"converter_errors": {name: 1}})
                counters[name] = values
            return counters
        finally:
            new.set_authorizer(allow_sql)
            old.set_authorizer(allow_sql)


def publish_exclusive(parent, source, destination):
    """Atomically rename the private staging directory without replacing any entry."""
    libc = ctypes.CDLL(None, use_errno=True)
    if sys.platform == "darwin":
        rename = libc.renameatx_np
        flags = 0x00000004  # RENAME_EXCL
    elif sys.platform.startswith("linux") and hasattr(libc, "renameat2"):
        rename = libc.renameat2
        flags = 1  # RENAME_NOREPLACE
    else:
        raise Failure("exclusive_publish_unsupported")
    rename.argtypes = [ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_char_p, ctypes.c_uint]
    rename.restype = ctypes.c_int
    if rename(parent, os.fsencode(source), parent, os.fsencode(destination), flags):
        require_absent(parent, destination, "output_exists")
        raise Failure("exclusive_publish_failed")


@contextmanager
def stage(parent, output):
    name = ".p5-" + secrets.token_hex(12)
    os.mkdir(name, 0o700, dir_fd=parent)
    stage_fd = None
    try:
        stage_fd = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=parent)
        os.fchmod(stage_fd, 0o700)
        flags = os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW | os.O_WRONLY
        fd = os.open(TARGET_FILE, flags, 0o600, dir_fd=stage_fd)
        try:
            os.fchmod(fd, 0o600)
        finally:
            os.close(fd)
        yield name, stage_fd, output.parent / name / TARGET_FILE
    finally:
        try:
            entry = os.stat(name, dir_fd=parent, follow_symlinks=False)
        except FileNotFoundError:
            entry = None  # Published under the final name.
        try:
            if entry is not None:
                if stage_fd is None or not os.path.samestat(os.fstat(stage_fd), entry):
                    raise Failure("staging_directory_changed")
                for filename in os.listdir(stage_fd):
                    os.unlink(filename, dir_fd=stage_fd)
                os.rmdir(name, dir_fd=parent)
        finally:
            if stage_fd is not None:
                os.close(stage_fd)


def check_stage(parent, output, name, stage_fd):
    with open_directory(output.parent, private_modes=(0o700,)) as current:
        entry = os.stat(name, dir_fd=current, follow_symlinks=False)
        if not os.path.samestat(os.fstat(parent), os.fstat(current)) or (
            not os.path.samestat(os.fstat(stage_fd), entry)
        ):
            raise Failure("output_parent_changed")


def build_target(target, old, inventory, scripts, expected, args, source_config, targets):
    with closing(sqlite3.connect(target.as_uri() + "?mode=rw", uri=True, isolation_level=None)) as new:
        configure_writer(new)
        if new.execute("PRAGMA journal_mode=DELETE").fetchone()[0] != "delete":
            raise Failure("target_journal_mode")
        new.execute("PRAGMA synchronous=FULL")
        new.execute("BEGIN IMMEDIATE")
        install_schema(new, scripts)
        ctx = Context(inventory["main"]["rows"], args, source_config, targets)
        counters = convert(old, new, ctx)
        dispositions = ctx.dispositions(inventory["index"]["rows"])
        report = {"legacy": inventory, "dispositions": dispositions, "converters": counters}
        if any(row["unhandled"] for tables in dispositions.values() for row in tables.values()):
            raise Failure("unhandled_legacy_rows", report)
        report["target"] = attest(new, expected, scripts)
        new.execute("COMMIT")
    return report


def strict_object(pairs):
    value = {}
    for key, item in pairs:
        if key in value:
            raise ValueError
        value[key] = item
    return value


def reject_constant(_):
    raise ValueError


def finite_float(text):
    value = float(text)
    if not math.isfinite(value):
        raise ValueError
    return value


def private_policy(path):
    path = absolute(path)
    with open_directory(path.parent) as parent, open_regular(parent, path.name) as file:
        info = os.fstat(file.fileno())
        if (info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) not in (0o400, 0o600)
                or info.st_nlink != 1):
            raise Failure("legacy_config_not_private")
        data = file.read()
        entry = os.stat(path.name, dir_fd=parent, follow_symlinks=False)
        if fingerprint(entry) != fingerprint(info) or fingerprint(os.fstat(file.fileno())) != fingerprint(info):
            raise Failure("legacy_config_changed")
    try:
        policy = json.loads(data.decode("utf-8"), object_pairs_hook=strict_object,
                            parse_constant=reject_constant, parse_float=finite_float)
    except (UnicodeError, ValueError, RecursionError):
        raise Failure("invalid_legacy_config") from None
    if not isinstance(policy, dict):
        raise Failure("invalid_legacy_config")
    return policy


def candidate_sources(policy, source_map, source_paths):
    server = policy.get("server", {})
    if not isinstance(server, dict):
        raise Failure("invalid_legacy_source_policy")
    sources = server.get("sources", policy.get("sources"))
    if not isinstance(sources, list):
        raise Failure("invalid_legacy_source_policy")
    targets = {}
    for source in sources:
        if not isinstance(source, dict):
            raise Failure("invalid_legacy_source_policy")
        name, path, config = source.get("name"), source.get("path"), source.get("config", {})
        if not isinstance(name, str) or not name or not isinstance(path, str) or (
            not Path(path).is_absolute() or ".." in Path(path).parts
        ) or not isinstance(config, dict):
            raise Failure("invalid_legacy_source_policy")
        read_only, disabled = config.get("readOnly", False), config.get("disabled", False)
        if type(read_only) is not bool or type(disabled) is not bool:
            raise Failure("invalid_legacy_source_policy")
        if disabled:
            continue
        names = {source_map[key] for key in (name, path) if key in source_map}
        if len(names) > 1:
            raise Failure("conflicting_source_mapping")
        target = next(iter(names), name)
        if target in targets or target not in source_paths:
            raise Failure("unmapped_source_policy")
        targets[target] = {"name": target, "files": source_paths[target], "readOnly": read_only}
    if set(source_paths) != targets.keys() or not set(source_map.values()) <= targets.keys():
        raise Failure("unmapped_source_policy")
    return sorted(targets.values(), key=lambda source: source["name"])


def migrate(args):
    output = absolute(args.output)
    for image in (absolute(args.main), absolute(args.index)):
        reserved = {image.name + suffix for suffix in ("", "-wal", "-shm", "-journal")}
        if image.parent == output.parent and output.name in reserved:
            raise Failure("output_overlaps_snapshot")
    source_config = private_policy(args.legacy_config)
    targets = candidate_sources(source_config, args.source_map, args.source_paths)
    scripts = backend_migrations(args.backend_source)
    expected = reference_schema(scripts)
    with open_directory(output.parent, private_modes=(0o700,)) as parent:
        require_absent(parent, output.name, "output_exists")
        with stage(parent, output) as (name, stage_fd, target):
            check_stage(parent, output, name, stage_fd)
            with inspect_pair(args.main, args.index) as (old, inventory):
                report = build_target(target, old, inventory, scripts, expected, args, source_config, targets)
            if set(os.listdir(stage_fd)) != {TARGET_FILE}:
                raise Failure("target_has_sidecars")
            with open_regular(stage_fd, TARGET_FILE) as file:
                info = os.fstat(file.fileno())
                if stat.S_IMODE(info.st_mode) != 0o600 or info.st_nlink != 1:
                    raise Failure("output_not_private")
                os.fsync(file.fileno())
            os.fsync(stage_fd)
            os.fsync(parent)
            check_stage(parent, output, name, stage_fd)
            publish_exclusive(parent, name, output.name)
            os.fsync(parent)
    return report


def mappings(values, *, paths=False):
    result = {}
    for item in values:
        name, separator, value = item.partition("=")
        if not separator or not name or not value or name in result or (
            any(ord(character) < 32 or ord(character) == 127 for character in item)
        ):
            raise Failure("invalid_source_mapping")
        if paths and (not Path(value).is_absolute() or ".." in Path(value).parts):
            raise Failure("invalid_source_path")
        result[name] = value
    return result


def main():
    parser = Parser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--main", required=True, type=Path, help="normalized legacy main backup")
    parser.add_argument("--index", required=True, type=Path, help="normalized legacy index backup")
    parser.add_argument("--backend-source", type=Path,
                        help="source root with embedded SQL (defaults to repository backend/)")
    parser.add_argument("--output", type=Path, help="new private directory for finder.sqlite")
    parser.add_argument("--inventory-only", action="store_true", help="check and count the legacy pair")
    parser.add_argument("--legacy-config", type=Path, metavar="PRIVATE_JSON",
                        help="required during conversion, the frozen legacy source/auth policy")
    parser.add_argument("--source-map", action="append", default=[], metavar="LEGACY=TARGET")
    parser.add_argument("--source-path", action="append", default=[], metavar="TARGET=/ABSOLUTE/PATH")
    parser.add_argument("--snapshot-time", type=int, metavar="EPOCH_SECONDS",
                        help="required during conversion, use the frozen cut time")
    parser.add_argument("--mcp-resource-url", help="exact audience for active legacy OAuth artifacts")
    args = parser.parse_args()
    args.source_paths = mappings(args.source_path, paths=True)
    args.source_map = mappings(args.source_map)
    if args.snapshot_time is not None and not 1 <= args.snapshot_time < 2**63:
        raise Failure("invalid_snapshot_time")
    if args.mcp_resource_url is not None:
        try:
            url = urlsplit(args.mcp_resource_url)
            if (url.scheme not in {"http", "https"} or not url.hostname or url.username is not None
                    or url.password is not None or url.fragment or url.query
                    or any(character.isspace() for character in args.mcp_resource_url)):
                raise ValueError
            _ = url.port
        except ValueError:
            raise Failure("invalid_mcp_resource_url") from None
    if args.inventory_only:
        if args.output is not None or args.backend_source is not None or args.legacy_config is not None:
            raise Failure("invalid_arguments")
        with inspect_pair(args.main, args.index) as (_, inventory):
            return {"legacy": inventory}
    if args.backend_source is None:
        args.backend_source = DEFAULT_BACKEND
    if args.output is None or args.snapshot_time is None or args.legacy_config is None:
        raise Failure("invalid_arguments")
    old_umask = os.umask(0o077)
    try:
        return migrate(args)
    finally:
        os.umask(old_umask)


if __name__ == "__main__":
    sys.exit(run_cli(main))
