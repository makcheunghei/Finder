#!/usr/bin/env python3
"""Verify a P5 offline target without serving it. Reports contain counts and SHA-256 digests."""

import argparse
from contextlib import closing, contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import sqlite3
import stat
import struct
import sys


DEFAULT_BACKEND = Path(__file__).resolve().parents[3] / "backend"


class Failure(Exception):
    """A driver-owned error label and optional aggregate report."""

    def __init__(self, label, report=None):
        self.label = label
        self.report = report or {}


class Parser(argparse.ArgumentParser):
    def error(self, message):
        # argparse messages can contain user-supplied input.
        raise Failure("invalid_arguments")


def run_cli(main):
    try:
        report = main()
    except Failure as error:
        print(json.dumps({"errors": {error.label: 1}, **error.report}, sort_keys=True))
        return 1
    except KeyboardInterrupt:
        print('{"errors":{"interrupted":1}}')
        return 1
    except Exception:
        # SQLite and OS exception text can contain sensitive names and paths.
        print('{"errors":{"offline_operation_failed":1}}')
        return 1
    print(json.dumps(report, sort_keys=True))
    return 0


def absolute(path):
    path = Path(path).absolute()
    if path.anchor != "/" or ".." in path.parts or not path.name:
        raise Failure("unsafe_path")
    return path


@contextmanager
def open_directory(path, *, private_modes=()):
    """Walk from the root without following symlinks, then retain the directory fd."""
    path = absolute(path)
    flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    fd = os.open("/", flags)
    try:
        for part in path.parts[1:]:
            child = os.open(part, flags, dir_fd=fd)
            os.close(fd)
            fd = child
        info = os.fstat(fd)
        if private_modes and (info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) not in private_modes):
            raise Failure("directory_not_private")
        yield fd
    finally:
        os.close(fd)


@contextmanager
def open_regular(parent, name):
    flags = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK
    with os.fdopen(os.open(name, flags, dir_fd=parent), "rb") as file:
        if not stat.S_ISREG(os.fstat(file.fileno()).st_mode):
            raise Failure("expected_regular_file")
        yield file


def require_absent(parent, name, label):
    try:
        os.stat(name, dir_fd=parent, follow_symlinks=False)
    except FileNotFoundError:
        return
    raise Failure(label)


def fingerprint(info):
    return info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns, info.st_ctime_ns


@contextmanager
def frozen_database(path):
    """Read a private rollback-mode image from a caller-frozen SQLite backup."""
    path = absolute(path)
    modes = (0o500, 0o700)
    with open_directory(path.parent, private_modes=modes) as parent, open_regular(parent, path.name) as file:
        def check_sidecars():
            for suffix in ("-wal", "-shm", "-journal"):
                require_absent(parent, path.name + suffix, "snapshot_has_sidecars")

        info = os.fstat(file.fileno())
        if (info.st_uid != os.geteuid() or stat.S_IMODE(info.st_mode) not in (0o400, 0o600)
                or info.st_nlink != 1):
            raise Failure("database_not_private")
        check_sidecars()
        header = file.read(100)
        # A WAL-mode header could represent an image with an omitted WAL.
        if len(header) != 100 or header[:16] != b"SQLite format 3\x00" or header[18:20] != b"\x01\x01":
            raise Failure("snapshot_not_normalized")
        with closing(sqlite3.connect(path.as_uri() + "?mode=ro&immutable=1",
                                      uri=True, isolation_level=None)) as db:
            db.row_factory = sqlite3.Row
            db.execute("PRAGMA query_only=ON")
            db.execute("PRAGMA trusted_schema=OFF")
            db.execute("PRAGMA temp_store=MEMORY")
            db.execute("BEGIN")
            yield db, (info.st_dev, info.st_ino)
        check_sidecars()
        with open_directory(path.parent, private_modes=modes) as current:
            entry = os.stat(path.name, dir_fd=current, follow_symlinks=False)
        if fingerprint(entry) != fingerprint(info) or fingerprint(os.fstat(file.fileno())) != fingerprint(info):
            raise Failure("snapshot_changed")


def configure_writer(db):
    db.row_factory = sqlite3.Row
    db.execute("PRAGMA trusted_schema=OFF")
    db.execute("PRAGMA foreign_keys=ON")
    db.execute("PRAGMA temp_store=MEMORY")


def quote(identifier):
    return '"' + identifier.replace('"', '""') + '"'


def backend_migrations(source):
    """Read the same sorted migration files selected by the backend's go:embed."""
    with open_directory(absolute(source) / "internal/store/migrations") as directory:
        files = sorted(name for name in os.listdir(directory) if name.endswith(".sql"))
        if not files or any(not re.fullmatch(r"[0-9]{3}_[a-z0-9_]+\.sql", name) for name in files):
            raise Failure("invalid_backend_migrations")
        scripts = {}
        for name in files:
            with open_regular(directory, name) as file:
                start = fingerprint(os.fstat(file.fileno()))
                scripts[name] = file.read().decode("utf-8")
                if fingerprint(os.fstat(file.fileno())) != start:
                    raise Failure("backend_migrations_changed")
        if files != sorted(name for name in os.listdir(directory) if name.endswith(".sql")):
            raise Failure("backend_migrations_changed")
    return scripts


def script_statements(script):
    # complete_statement handles trigger bodies and semicolons in SQL strings.
    start = 0
    for match in re.finditer(";", script):
        end = match.end()
        statement = script[start:end]
        if sqlite3.complete_statement(statement):
            yield statement
            start = end
    tail = script[start:]
    if tail.strip():
        # execute accepts trailing comments and SQL without the final semicolon.
        yield tail


_DRIVER_ACTIONS = {sqlite3.SQLITE_TRANSACTION, sqlite3.SQLITE_SAVEPOINT,
                   sqlite3.SQLITE_ATTACH, sqlite3.SQLITE_DETACH, sqlite3.SQLITE_PRAGMA}


def schema_authorizer(action, arg1, *_):
    if action == sqlite3.SQLITE_PRAGMA and arg1 == "quick_check":
        # SQLite runs this internally for ALTER TABLE ADD COLUMN with CHECK.
        return sqlite3.SQLITE_OK
    return sqlite3.SQLITE_DENY if action in _DRIVER_ACTIONS else sqlite3.SQLITE_OK


def allow_sql(*_):
    # Passing None to set_authorizer is unsupported by Python 3.9.
    return sqlite3.SQLITE_OK


def install_schema(db, scripts):
    """Install all embedded migrations inside the caller's target transaction."""
    if not db.in_transaction:
        raise Failure("missing_target_transaction")
    db.execute("CREATE TABLE schema_migrations (name TEXT PRIMARY KEY) STRICT")
    db.set_authorizer(schema_authorizer)
    try:
        for name, script in scripts.items():
            for statement in script_statements(script):
                db.execute(statement)
            db.execute("INSERT INTO schema_migrations(name) VALUES (?)", (name,))
    finally:
        db.set_authorizer(allow_sql)


def schema_rows(db):
    return [tuple(row) for row in db.execute(
        "SELECT type, name, tbl_name, sql FROM main.sqlite_schema "
        "ORDER BY type COLLATE BINARY, name COLLATE BINARY"
    )]


def reference_schema(scripts):
    with closing(sqlite3.connect(":memory:", isolation_level=None)) as db:
        configure_writer(db)
        db.execute("BEGIN")
        install_schema(db, scripts)
        return schema_rows(db)


def checks(db):
    integrity_errors = 0
    integrity_ok = 0
    for row in db.execute("PRAGMA main.integrity_check"):
        if tuple(row) == ("ok",):
            integrity_ok += 1
        else:
            integrity_errors += 1
    if integrity_ok != 1 and integrity_errors == 0:
        integrity_errors = 1
    foreign_key_constraints = foreign_key_columns = 0
    for kind, name, _, _ in schema_rows(db):
        if kind != "table":
            continue
        constraints, columns = db.execute(
            "SELECT count(DISTINCT id), count(*) FROM pragma_foreign_key_list(?, 'main')", (name,)
        ).fetchone()
        foreign_key_constraints += constraints
        foreign_key_columns += columns
    return {
        "integrity_errors": integrity_errors,
        "foreign_key_violations": sum(1 for _ in db.execute("PRAGMA main.foreign_key_check")),
        "foreign_key_constraints": foreign_key_constraints,
        "foreign_key_columns": foreign_key_columns,
    }


def hash_value(digest, value):
    if value is None:
        digest.update(b"N")
    elif isinstance(value, int):
        digest.update(b"I" + struct.pack(">q", value))
    elif isinstance(value, float):
        digest.update(b"R" + struct.pack(">d", value or 0.0))
    else:
        tag = b"T" if isinstance(value, str) else b"B"
        payload = value.encode("utf-8") if isinstance(value, str) else value
        digest.update(tag + struct.pack(">Q", len(payload)))
        digest.update(payload)


def attest(db, expected_schema, scripts):
    expected_names = tuple(scripts)
    actual_schema = schema_rows(db)
    if actual_schema != expected_schema:
        raise Failure("target_schema_mismatch")
    names = tuple(row[0] for row in db.execute("SELECT name FROM schema_migrations ORDER BY name"))
    if names != expected_names:
        raise Failure("target_migrations_mismatch")
    status = checks(db)
    if status["integrity_errors"] or status["foreign_key_violations"]:
        raise Failure("target_database_invalid", {"target": status})

    schema_hash = hashlib.sha256(b"finder-p5-schema-v1\x00")
    for row in actual_schema:
        for value in row:
            hash_value(schema_hash, value)
    digest = hashlib.sha256(b"finder-p5-logical-v1\x00" + schema_hash.digest())
    for label, value in sorted(status.items()):
        hash_value(digest, label)
        hash_value(digest, value)
    counts = {}
    for name in sorted(name for kind, name, _, _ in actual_schema if kind == "table"):
        hash_value(digest, name)
        columns = [quote(row[1]) for row in db.execute("SELECT * FROM pragma_table_xinfo(?, 'main')", (name,))]
        # Binary collation and storage class break ties independently of rowids
        # and insertion order. Exact duplicate rows encode identically.
        sort = ", ".join(f"typeof({column}), {column} COLLATE BINARY" for column in columns)
        count = 0
        for row in db.execute(f"SELECT {', '.join(columns)} FROM main.{quote(name)} ORDER BY {sort}"):
            digest.update(b"r")
            for value in row:
                hash_value(digest, value)
            count += 1
        digest.update(b"e")
        counts[name] = count
    return {**status, "schema_sha256": schema_hash.hexdigest(),
            "logical_sha256": digest.hexdigest(), "rows": counts}


def main():
    parser = Parser(description=__doc__, allow_abbrev=False)
    parser.add_argument("--target", required=True, type=Path, help="fresh finder.sqlite from migrate.py")
    parser.add_argument("--backend-source", type=Path, default=DEFAULT_BACKEND,
                        help="source root with embedded SQL (defaults to repository backend/)")
    parser.add_argument("--expect-digest", help="expected logical SHA-256 from another offline run")
    args = parser.parse_args()
    if args.expect_digest is not None and not re.fullmatch(r"[0-9a-f]{64}", args.expect_digest):
        raise Failure("invalid_expected_digest")
    scripts = backend_migrations(args.backend_source)
    with frozen_database(args.target) as (db, _):
        report = attest(db, reference_schema(scripts), scripts)
    if args.expect_digest and args.expect_digest != report["logical_sha256"]:
        raise Failure("logical_digest_mismatch", {"target": report})
    return {"target": report}


if __name__ == "__main__":
    sys.exit(run_cli(main))
