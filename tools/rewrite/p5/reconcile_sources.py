#!/usr/bin/env python3
"""Reconcile frozen P0 SQLite images with local source snapshots. Python stdlib only.

Inventory counts exclude area roots. Digests include their metadata, with volume
device number, access time and change time omitted. Report discrepancies as
counts; only invalid or unreadable inputs prevent a complete report.
"""

import argparse
from collections import defaultdict
from contextlib import ExitStack, closing, contextmanager
import ctypes
from dataclasses import dataclass
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import sqlite3
import stat
import sys


AREAS = ("files", "trash", "park", "stage")
LEGACY_ROOTS = {"FastData": "/volumes/fastdata/files", "NewData": "/volumes/newdata/files"}
MTIME_DIVISORS = {"s": 10**9, "ms": 10**6, "us": 10**3, "ns": 1}
DIRECTORY = os.O_RDONLY | os.O_NOFOLLOW | os.O_DIRECTORY
LEAF = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK


class Failure(Exception):
    """An aggregate error label safe to expose to the caller."""


class Parser(argparse.ArgumentParser):
    def error(self, message):
        raise Failure("invalid_arguments")


def absolute(value):
    path = Path(value).absolute()
    if path.anchor != "/" or ".." in path.parts or not path.name:
        raise Failure("invalid_local_path")
    return path


@contextmanager
def opened(name, flags, parent=None):
    fd = os.open(name, flags, dir_fd=parent)
    try:
        yield fd
    finally:
        os.close(fd)


@contextmanager
def directory(path):
    fd = os.open("/", DIRECTORY)
    try:
        for part in path.parts[1:]:
            child = os.open(part, DIRECTORY, dir_fd=fd)
            os.close(fd)
            fd = child
        yield fd
    finally:
        os.close(fd)


def inspect(parent, name):
    try:
        return os.stat(name, dir_fd=parent, follow_symlinks=False)
    except FileNotFoundError:
        return None


def revision(info):
    if info is None:
        raise Failure("snapshot_changed")
    return (info.st_dev, info.st_ino, info.st_ctime_ns, info.st_mtime_ns, info.st_size,
            info.st_mode, info.st_uid, info.st_gid, info.st_nlink, getattr(info, "st_flags", 0))


def assert_revision(expected, actual):
    if revision(expected) != revision(actual):
        raise Failure("snapshot_changed")


def readonly(fd, production):
    # The caller supplies an already-frozen snapshot. The mount flag alone cannot
    # establish that the same backing storage is immutable through other routes.
    if production and not os.fstatvfs(fd).f_flag & os.ST_RDONLY:
        raise Failure("snapshot_not_readonly")


def mount(fd, info):
    # Linux bind mounts can have identical st_dev, even across distinct roots.
    if sys.platform.startswith("linux"):
        with open(f"/proc/self/fdinfo/{fd}", encoding="ascii") as record:
            for line in record:
                key, _, value = line.partition(":")
                if key == "mnt_id":
                    return info.st_dev, int(value)
        raise Failure("mount_identity_unavailable")
    if sys.platform == "darwin":
        return (info.st_dev,)
    raise Failure("unsupported_platform")


@contextmanager
def database(path, production):
    with directory(path.parent) as parent, opened(path.name, LEAF, parent) as fd:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode):
            raise Failure("database_not_regular")
        readonly(fd, production)
        readonly(parent, production)

        def check_sidecars():
            if any(inspect(parent, path.name + ext) is not None for ext in ("-wal", "-shm", "-journal")):
                raise Failure("database_has_sidecars")

        check_sidecars()
        header = os.pread(fd, 100, 0)
        if (len(header) != 100 or header[:16] != b"SQLite format 3\x00"
                or header[18:20] != b"\x01\x01"):
            raise Failure("database_not_normalized")
        # immutable requires a normalized, frozen image. It also prevents creating sidecars.
        with closing(sqlite3.connect(path.as_uri() + "?mode=ro&immutable=1", uri=True)) as db:
            db.execute("PRAGMA query_only=ON")
            db.execute("PRAGMA trusted_schema=OFF")
            db.execute("PRAGMA temp_store=MEMORY")
            db.execute("BEGIN")
            yield db, (info.st_dev, info.st_ino)
        check_sidecars()
        assert_revision(info, os.fstat(fd))
        with directory(path.parent) as current:
            assert_revision(info, inspect(current, path.name))


def encode(value):
    return json.dumps(value, ensure_ascii=True, separators=(",", ":"), sort_keys=True).encode("ascii")


def add_record(digest, value):
    data = encode(value)
    digest.update(len(data).to_bytes(8, "big"))
    digest.update(data)


def digest_records(records):
    digest = hashlib.sha256()
    for value in records:
        add_record(digest, value)
    return digest.hexdigest()


class Xattrs:
    def __init__(self):
        self.darwin = sys.platform == "darwin"
        if self.darwin:
            lib = ctypes.CDLL(None, use_errno=True)
            char, ptr, size, integer = (ctypes.c_char_p, ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int)
            self.fd_list = self.bind(lib.flistxattr, integer, ptr, size, integer)
            self.fd_get = self.bind(lib.fgetxattr, integer, char, ptr, size, ctypes.c_uint32, integer)
            self.path_list = self.bind(lib.listxattr, char, ptr, size, integer)
            self.path_get = self.bind(lib.getxattr, char, char, ptr, size, ctypes.c_uint32, integer)

    @staticmethod
    def bind(function, *types):
        function.argtypes = types
        function.restype = ctypes.c_ssize_t
        return function

    @staticmethod
    def read_attr(function, prefix, suffix):
        length = function(*prefix, None, 0, *suffix)
        if length < 0:
            raise Failure("xattr_unreadable")
        buffer = ctypes.create_string_buffer(length)
        if function(*prefix, buffer, length, *suffix) != length:
            raise Failure("xattr_unreadable_or_changed")
        return buffer.raw

    def darwin_attrs(self, target, follow):
        if follow:
            list_fn, get_fn, options = self.fd_list, self.fd_get, 0
        else:
            list_fn, get_fn, options = self.path_list, self.path_get, 1  # XATTR_NOFOLLOW
        keys = self.read_attr(list_fn, (target,), (options,))
        # macOS attaches provenance independently of the user's snapshot data.
        # Finder tags and other user metadata can use names outside user.*.
        return [(key, self.read_attr(get_fn, (target, key), (0, options)))
                for key in sorted(keys.split(b"\x00")) if key and key != b"com.apple.provenance"]

    def records(self, *, fd=None, parent=None, name=None, info=None):
        if fd is not None:
            attrs = (self.darwin_attrs(fd, True) if self.darwin else
                     [(os.fsencode(key), os.getxattr(fd, key)) for key in os.listxattr(fd)])
        else:
            if self.darwin:
                import fcntl
                # F_GETPATH obtains the path of the already-open parent; NOFOLLOW protects the leaf.
                base = fcntl.fcntl(parent, 50, bytes(1024)).split(b"\x00", 1)[0]
                path = base + b"/" + os.fsencode(name)
                assert_revision(info, os.lstat(path))
                attrs = self.darwin_attrs(path, False)
                assert_revision(info, os.lstat(path))
            else:
                path = os.fsencode(f"/proc/self/fd/{parent}/") + os.fsencode(name)
                attrs = [(os.fsencode(key), os.getxattr(path, key, follow_symlinks=False))
                         for key in os.listxattr(path, follow_symlinks=False)]
        return [(key.hex(), hashlib.sha256(value).hexdigest()) for key, value in sorted(attrs)]


@dataclass(frozen=True)
class Entry:
    kind: str
    inode: int
    size: int
    mtime_ns: int


def content(fd, expected_size):
    digest, size = hashlib.sha256(), 0
    for chunk in iter(lambda: os.read(fd, 1024 * 1024), b""):
        digest.update(chunk)
        size += len(chunk)
    if size != expected_size:
        raise Failure("snapshot_changed")
    return digest.hexdigest()


class SourceScan:
    def __init__(self, root, production, xattrs):
        self.production, self.xattrs = production, xattrs
        self.info = os.fstat(root)
        readonly(root, production)
        self.volume = mount(root, self.info)
        self.areas = {}
        self.entries = {area: {} for area in AREAS}
        self.inodes = {area: defaultdict(list) for area in ("files", "trash")}
        for area in AREAS:
            self.areas[area] = self.scan_area(root, area)
        assert_revision(self.info, os.fstat(root))

    def check_mount(self, fd, info):
        if mount(fd, info) != self.volume:
            raise Failure("nested_mount")
        readonly(fd, self.production)

    def scan_area(self, root, area):
        expected = inspect(root, area)
        present = expected is not None
        if area == "files" and not present:
            raise Failure("source_files_absent")
        counts = {"directories": 0, "regular": 0, "symlinks": 0, "bytes": 0, "xattrs": 0}
        digest = hashlib.sha256()
        add_record(digest, (area, present))
        if present:
            if not stat.S_ISDIR(expected.st_mode):
                raise Failure("source_area_not_directory")
            self.walk(root, area, "/", expected, area, counts, digest)
        return {"present": present, **counts, "sha256": digest.hexdigest()}

    def walk(self, parent, name, rel, info, area, counts, digest):
        if info.st_dev != self.info.st_dev:
            raise Failure("nested_mount")
        if stat.S_ISLNK(info.st_mode):
            kind = "symlinks"
            payload = os.fsencode(os.readlink(name, dir_fd=parent)).hex()
            attrs = self.xattrs.records(parent=parent, name=name, info=info)
        elif stat.S_ISDIR(info.st_mode) or stat.S_ISREG(info.st_mode):
            is_dir = stat.S_ISDIR(info.st_mode)
            kind = "directories" if is_dir else "regular"
            with opened(name, DIRECTORY if is_dir else LEAF, parent) as fd:
                assert_revision(info, os.fstat(fd))
                self.check_mount(fd, info)
                attrs = self.xattrs.records(fd=fd)
                payload = None if is_dir else content(fd, info.st_size)
                self.record(rel, info, area, counts, digest, kind, attrs, payload)
                if is_dir:
                    child_names = sorted(os.listdir(fd), key=os.fsencode)
                    for child in child_names:
                        child_info = inspect(fd, child)
                        if child_info is None:
                            raise Failure("snapshot_changed")
                        child_rel = f"{rel.rstrip('/')}/{child}"
                        self.walk(fd, child, child_rel, child_info, area, counts, digest)
                assert_revision(info, os.fstat(fd))
        else:
            raise Failure("unsupported_source_entry")
        if kind == "symlinks":
            self.record(rel, info, area, counts, digest, kind, attrs, payload)
        assert_revision(info, inspect(parent, name))

    def record(self, path, info, area, counts, digest, kind, attrs, payload):
        if path != "/":
            counts[kind] += 1
            counts["bytes"] += info.st_size if kind == "regular" else 0
            if area in self.inodes:
                self.inodes[area][info.st_ino].append(path)
        counts["xattrs"] += len(attrs)
        if area in ("files", "trash"):
            self.entries[area][path] = Entry(kind, info.st_ino, info.st_size, info.st_mtime_ns)
        add_record(digest, (os.fsencode(path).hex(), kind, info.st_mode, info.st_uid, info.st_gid,
                            info.st_nlink, info.st_ino, info.st_size, info.st_mtime_ns,
                            getattr(info, "st_flags", 0), attrs, payload))


def canonical(path, *, absolute_only=False):
    if not isinstance(path, str) or not path or "\x00" in path:
        raise Failure("invalid_database_path")
    if path == "/":
        return path
    rooted = path.startswith("/")
    parts = (path[1:] if rooted else path).split("/")
    if (absolute_only and not rooted) or any(part in ("", ".", "..") for part in parts):
        raise Failure("invalid_database_path")
    return "/" + "/".join(parts)


class Sources:
    def __init__(self, specs, extra_aliases):
        self.roots = {}
        for spec in specs:
            name, separator, root = spec.partition("=")
            if not separator or not root or not re.fullmatch(r"[A-Za-z0-9_.-]+", name) or name in self.roots:
                raise Failure("invalid_source_configuration")
            self.roots[name] = absolute(root)
        self.aliases = {name: name for name in self.roots}
        self.prefixes = {name: [] for name in self.roots}
        for name, path in LEGACY_ROOTS.items():
            if name in self.roots:
                self.add_alias(name, path)
        for spec in extra_aliases:
            name, separator, path = spec.partition("=")
            if not separator or name not in self.roots:
                raise Failure("invalid_source_configuration")
            self.add_alias(name, path)
        for name, root in self.roots.items():
            if any(other == root or other in root.parents for key, other in self.roots.items() if key != name):
                raise Failure("overlapping_source_roots")

    def add_alias(self, name, path):
        path = canonical(path, absolute_only=True)
        if not path.endswith("/files") or path == "/files" or self.aliases.get(path, name) != name:
            raise Failure("invalid_source_configuration")
        self.aliases[path] = name
        if path not in self.prefixes[name]:
            self.prefixes[name].append(path)

    def resolve(self, alias):
        if not isinstance(alias, str) or alias not in self.aliases:
            raise Failure("unknown_source_alias")
        return self.aliases[alias]

    def path(self, name, area, value):
        path = canonical(value)
        if not value.startswith("/"):
            return path
        for root in sorted(self.prefixes[name], key=len, reverse=True):
            prefix = root.removesuffix("/files") + "/" + area
            if path == prefix:
                return "/"
            if path.startswith(prefix + "/"):
                return path[len(prefix):]
        known_mounts = (a.removesuffix("/files") for a in self.aliases if a.startswith("/"))
        if (path == "/volumes" or path.startswith("/volumes/") or
                any(path == root or path.startswith(root + "/") for root in known_mounts)):
            raise Failure("path_outside_source_scope")
        return path


class Counts:
    def __init__(self, categories):
        self.buckets = dict.fromkeys(categories, 0)
        self.rows = []

    def add(self, bucket, row):
        self.buckets[bucket] += 1
        self.rows.append(digest_records((bucket, row)))

    def report(self):
        return {"rows": len(self.rows), **self.buckets, "sha256": digest_records(sorted(self.rows))}


def known_table(db, table):
    shape = db.execute("SELECT type FROM pragma_table_list WHERE schema='main' AND name=?", (table,)).fetchone()
    if shape != ("table",):
        raise Failure("unexpected_database_schema")


def integer(value, *, minimum=None):
    if type(value) is not int or (minimum is not None and value < minimum):
        raise Failure("invalid_database_metadata")
    return value


def flag(value):
    if integer(value) not in (0, 1):
        raise Failure("invalid_database_metadata")
    return bool(value)


def identity(value):
    if value in ("", "0", 0, None):
        return None
    if isinstance(value, str) and len(value) <= 20 and re.fullmatch(r"[0-9]+", value):
        value = int(value)
    if type(value) is not int or not 0 < value <= (1 << 64) - 1:
        raise Failure("invalid_database_inode")
    return value


def associate(entries, inodes, path, inode):
    entry = entries.get(path)
    if inode is None:
        return ("inode_unrecorded" if entry else "missing"), entry
    if entry and entry.inode == inode:
        return "matched", entry
    paths = inodes.get(inode, ())
    if len(paths) == 1:
        return ("moved_and_replaced" if entry else "moved"), entries[paths[0]]
    if paths:
        return "ambiguous_inode", None
    return ("replaced" if entry else "missing"), None


LOOKUPS = ("matched", "moved", "moved_and_replaced", "ambiguous_inode", "replaced", "missing", "inode_unrecorded")


def index_report(db, source_map, scans, mtime_unit):
    known_table(db, "index_items")
    counts = {name: Counts(("matched", "stale_metadata", "missing_on_disk", "symlink_unverified"))
              for name in scans}
    seen = {name: {} for name in scans}
    duplicates = {name: set() for name in scans}
    conflicting = {name: set() for name in scans}
    for source, raw_path, size, mod_time, directory_flag in db.execute(
            "SELECT source,path,size,mod_time,is_dir FROM index_items"):
        name = source_map.resolve(source)
        size, mod_time, is_dir = integer(size, minimum=0), integer(mod_time), flag(directory_flag)
        # The legacy index also represents directories with one terminal slash.
        if is_dir and isinstance(raw_path, str) and raw_path != "/" and not raw_path.endswith("//"):
            raw_path = raw_path.removesuffix("/")
        path = source_map.path(name, "files", raw_path)
        expected = scans[name].entries["files"].get(path)
        metadata = (size, mod_time, is_dir)
        if path in seen[name]:
            duplicates[name].add(path)
            if metadata != seen[name][path]:
                conflicting[name].add(path)
        else:
            seen[name][path] = metadata
        if expected is None:
            bucket = "missing_on_disk"
        elif expected.kind == "symlinks":
            bucket = "symlink_unverified"
        elif (is_dir != (expected.kind == "directories") or (not is_dir and size != expected.size)
              or mod_time != expected.mtime_ns // MTIME_DIVISORS[mtime_unit]):
            bucket = "stale_metadata"
        else:
            bucket = "matched"
        counts[name].add(bucket, (path, metadata))
    results = {}
    for name, scan in scans.items():
        entries = scan.entries["files"]
        report = counts[name].report()
        report["duplicate_path_rows"] = report["rows"] - len(seen[name])
        report["duplicate_paths"] = len(duplicates[name])
        report["conflicting_duplicate_paths"] = len(conflicting[name])
        report["missing_in_index"] = len(entries.keys() - seen[name].keys() - {"/"})
        results[name] = report
    return results


def library_report(db, source_map, scans):
    known_table(db, "finder_library")
    counts = {name: Counts(LOOKUPS) for name in scans}
    for source, raw_path, device, raw_inode, favorite, tags, launched in db.execute(
            "SELECT source,path,device,inode,favorite,tags,opened FROM finder_library"):
        name = source_map.resolve(source)
        path = source_map.path(name, "files", raw_path)
        inode = identity(raw_inode)
        scan = scans[name]
        bucket, _ = associate(scan.entries["files"], scan.inodes["files"], path, inode)
        # st_dev can change across imports. Retain only aggregate evidence of its recorded value.
        counts[name].add(bucket, (path, device, inode, flag(favorite), tags, integer(launched)))
    return {name: count.report() for name, count in counts.items()}


def trash_report(db, source_map, scans):
    known_table(db, "finder_trash")
    states = ("trashed", "restoring", "restored", "purged")
    active = {name: Counts(LOOKUPS) for name in scans}
    restored = {name: Counts(LOOKUPS) for name in scans}
    seen = {name: set() for name in scans}
    counts = {name: dict.fromkeys(states + ("vault_metadata_mismatch", "restored_metadata_mismatch",
                                            "historical_vault_present"), 0) for name in scans}
    digests = defaultdict(list)
    for row in db.execute("""
        SELECT source,source_root,scope,path,original,vault,device,inode,size,is_dir,
               deleted_at,state,restore_path,restore_real,adjustments FROM finder_trash
    """):
        (source, root, scope, path, original, vault, device, raw_inode, size, is_dir,
         deleted, state, restore_path, restore_real, adjustments) = row
        name = source_map.resolve(source)
        if source_map.resolve(root) != name:
            raise Failure("conflicting_source_alias")
        if state not in states:
            raise Failure("unknown_trash_state")
        counts[name][state] += 1
        inode, size, is_dir = identity(raw_inode), integer(size, minimum=0), flag(is_dir)
        original = source_map.path(name, "files", original or path)
        target = source_map.path(name, "files", restore_real or restore_path or original)
        vault = source_map.path(name, "trash", vault) if vault else None
        if vault == "/":
            raise Failure("invalid_trash_vault_path")
        metadata = (scope, original, target, vault, device, inode, size, is_dir, deleted, state, adjustments)
        digests[name].append(digest_records((metadata,)))
        scan = scans[name]
        if state in ("trashed", "restoring"):
            bucket, entry = associate(scan.entries["trash"], scan.inodes["trash"], vault, inode)
            if vault:
                seen[name].add(vault.split("/", 2)[1])
            active[name].add(bucket, metadata)
            key = "vault_metadata_mismatch"
        elif state == "restored":
            bucket, entry = associate(scan.entries["files"], scan.inodes["files"], target, inode)
            restored[name].add(bucket, metadata)
            key = "restored_metadata_mismatch"
        else:
            entry, key = None, None
        if state in ("restored", "purged") and vault in scan.entries["trash"]:
            counts[name]["historical_vault_present"] += 1
        if entry and (is_dir != (entry.kind == "directories") or (not is_dir and size != entry.size)):
            counts[name][key] += 1
    return {name: {"rows": len(digests[name]), **counts[name],
                   "unreferenced_vault_roots": sum(path.count("/") == 1 and path != "/" and path[1:] not in seen[name]
                                                   for path in scan.entries["trash"]),
                   "active_vault": active[name].report(), "restored_files": restored[name].report(),
                   "sha256": digest_records(sorted(digests[name]))}
            for name, scan in scans.items()}


def copy_counts(db):
    known_table(db, "finder_copies")
    rows, completed = db.execute("SELECT count(*),count(*) FILTER (WHERE state='completed') FROM finder_copies").fetchone()
    return {"rows": rows, "completed": completed, "other": rows - completed}


def reconcile(args, source_map):
    production = not args.synthetic
    xattrs = Xattrs()
    with ExitStack() as stack:
        main, main_id = stack.enter_context(database(absolute(args.main), production))
        index, index_id = stack.enter_context(database(absolute(args.index), production))
        if main_id == index_id:
            raise Failure("duplicate_database")
        scans, source_ids = {}, set()
        for name, path in sorted(source_map.roots.items()):
            root = stack.enter_context(directory(path))
            info = os.fstat(root)
            source_id = info.st_dev, info.st_ino
            if source_id in source_ids:
                raise Failure("duplicate_source_root")
            source_ids.add(source_id)
            scans[name] = SourceScan(root, production, xattrs)
        index_counts = index_report(index, source_map, scans, args.index_mtime_unit)
        library = library_report(main, source_map, scans)
        trash = trash_report(main, source_map, scans)
        copies = copy_counts(main)
        sources = [{"inventory": scan.areas, "index": index_counts[name], "library": library[name],
                    "trash": trash[name]} for name, scan in scans.items()]
        for name, path in source_map.roots.items():
            with directory(path) as current:
                assert_revision(scans[name].info, os.fstat(current))
    result = {"schema": 1, "synthetic": args.synthetic, "index_mtime_unit": args.index_mtime_unit,
              "source_count": len(sources), "sources": sources, "copies": copies}
    result["sha256"] = digest_records((result,))
    return result


def write_report(path, result):
    data = json.dumps(result, indent=2, sort_keys=True).encode("ascii") + b"\n"
    with directory(path.parent) as parent:
        temp = ".p5-reconcile-" + secrets.token_hex(16)
        fd = os.open(temp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=parent)
        try:
            with os.fdopen(fd, "wb") as file:
                file.write(data)
                file.flush()
                os.fsync(file.fileno())
            os.link(temp, path.name, src_dir_fd=parent, dst_dir_fd=parent, follow_symlinks=False)
        finally:
            os.unlink(temp, dir_fd=parent)


def main(argv=None):
    parser = Parser(description=__doc__.splitlines()[0],
                    epilog="Source reports are ordered by configured source name, with names omitted.")
    parser.add_argument("--main", required=True, help="normalized, frozen P0 main SQLite copy")
    parser.add_argument("--index", required=True, help="normalized, frozen P0 index SQLite copy")
    parser.add_argument("--source", required=True, action="append", metavar="NAME=ROOT",
                        help="local volume snapshot containing files, trash, park and stage; repeat per source")
    parser.add_argument("--alias", action="append", default=[], metavar="NAME=/LEGACY/ROOT/files",
                        help="add a legacy files-root alias to a configured source; FastData/NewData are built in")
    parser.add_argument("--index-mtime-unit", choices=MTIME_DIVISORS, default="s",
                        help="numeric index_items.mod_time unit (default: Unix seconds)")
    parser.add_argument("--synthetic", action="store_true", help="allow writable mounts for synthetic fixtures only")
    parser.add_argument("--report", required=True, help="new JSON report file outside all input roots; use - for stdout")
    try:
        args = parser.parse_args(argv)
        source_map = Sources(args.source, args.alias)
        output = absolute(args.report) if args.report != "-" else None
        if output and any(output == root or root in output.parents for root in source_map.roots.values()):
            raise Failure("report_inside_source")
        result = reconcile(args, source_map)
        if output:
            write_report(output, result)
        else:
            print(json.dumps(result, indent=2, sort_keys=True))
    except Failure as error:
        print(json.dumps({"errors": {str(error): 1}}), file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print('{"errors":{"interrupted":1}}', file=sys.stderr)
        return 1
    except (OSError, sqlite3.Error, TypeError, ValueError, OverflowError, RecursionError):
        # System and SQL exception text can contain filenames, values and identifiers.
        print('{"errors":{"offline_reconciliation_failed":1}}', file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
