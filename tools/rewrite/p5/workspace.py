"""Offline Build 17 workspace conversion. The driver owns the transaction.

The default observer derives the manifest from the frozen DB, migrated scopes
and the driver's source_paths. An explicit manifest is useful for fixtures.
Run the offline converter with the candidate service's TZ when importing live
vault entries. The existing backend Trash fingerprint includes RFC3339 offsets.

ctx["workspace"] is an in-memory manifest produced by the snapshot operator:
  sources: {legacy source name: {
      name: candidate source name (defaults to the legacy name),
      root: legacy configured files root,
      real_root: legacy resolved files root (defaults to root),
      vault_root: legacy resolved vault root,
      devices: [historical st_dev values proved to refer to this volume],
      verified_snapshot: whether same-source immutable lineage is established,
      vault: {basename: candidate source.WriteInfo JSON object},
      library: {legacy canonical path: {
          path: verified current canonical path, info: candidate WriteInfo
      }}
  }}
  owner_scopes: {legacy owner: {legacy source name: proven historical scope}}
  job_scopes: {legacy job ID: {legacy source name: historical scope overrides}}
  settled_jobs: [failed or cancelled job IDs with reconciled effects]

Each vault map must account for the complete set of top-level payloads in the
candidate's same-volume vault at the frozen point. For Library, the operator
must establish continuity of the inode incarnation, not merely stat a reused
path or inode. The physical observer also verifies volume continuity, stationary
vault layout/permissions and absence or resolution of staging/park artifacts.
The row conversion prints nothing and uses only the observer's metadata.
"""
from collections import Counter
from contextlib import contextmanager
import ctypes
from datetime import date, datetime
import hashlib
import json
import math
import os
import posixpath
import re
import sqlite3
import stat
import struct
import sys


TERMINAL = {"completed", "cancelled", "failed"}
ACTIVE = {
    "queued", "preparing", "running", "pausing", "paused", "restarting",
    "cancelling", "waiting", "waitingJob", "conflict",
}
LABELS = {
    "mkdir": ("finder-folder", "建立資料夾"), "create": ("document", "建立檔案"),
    "upload": ("upload", "上傳"), "rename": ("document", "重新命名"),
    "copy": ("document", "複製"), "move": ("document", "搬移"),
    "tag": ("tag", "標籤"), "pin": ("star", "加入最愛"), "unpin": ("star", "移除最愛"),
    "shortcut": ("finder-folder", "編輯捷徑"), "trash": ("trash", "移至回收筒"),
    "restore": ("trash", "還原"), "purge": ("trash", "永久清理"),
    "empty": ("trash", "清空回收筒"), "archive": ("zip", "壓縮"),
    "extract": ("zip", "解壓縮"), "reindex": ("finder-folder", "重建搜尋索引"),
}
SIDECARS = (
    "finder_commands", "finder_command_parts", "finder_copy_parts",
    "finder_copy_intents", "finder_job_dependencies", "finder_transfer_parts",
    "finder_transfer_conflicts", "finder_transfer_rules",
)
COUNTERS = (
    "jobs", "command_jobs", "copy_jobs", "job_items", "completed_job_items",
    "dismissed_jobs", "superseded_jobs", "copy_parts", "command_parts",
    "copy_intents", "job_dependencies", "superseded_transfer_parts",
    "superseded_transfer_rules", "superseded_transfer_conflicts",
    "undo_jobs", "undo_steps", "retired_trash_undo_steps",
    "trash_rows", "trash_trashed", "trash_restored", "trash_purged",
    "library_rows", "library_inactive_rows", "library_archived_rows", "library_relocated_rows", "retention_rows",
)
JOB_ID = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}")
TIME = re.compile(
    r"([0-9]{4}-[0-9]{2}-[0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})"
    r"(?:\.([0-9]{1,9}))?(Z|[+-][0-9]{2}:[0-9]{2})"
)
TRASH_DIR = 1 << 31  # Go fs.ModeDir, not the POSIX st_mode bit.
TRASH_SYMLINK = 1 << 27
GO_TYPE_MASK = sum(1 << bit for bit in (31, 27, 26, 25, 24, 21, 19))
I64_MAX = (1 << 63) - 1
U64_MAX = (1 << 64) - 1


def _require(condition, reason):
    if not condition:
        raise ValueError(reason)


def _dump(value):
    return json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"), allow_nan=False)


def _json(raw, kind, reason, null=None):
    _require(isinstance(raw, str), reason)

    def unique(pairs):
        result = dict(pairs)
        _require(len(result) == len(pairs), reason)
        return result

    try:
        value = json.loads(raw, object_pairs_hook=unique)
    except (ValueError, RecursionError):
        raise ValueError(reason) from None
    if value is None and null is not None:
        return null
    _require(isinstance(value, kind), reason)
    return value


def _text(value, reason, *, blank=True):
    _require(isinstance(value, str) and "\0" not in value and (blank or value != ""), reason)
    return value


def _path(value, reason):
    _text(value, reason, blank=False)
    _require(value == "/" or value.startswith("/") and "\\" not in value and all(
        part not in ("", ".", "..") for part in value[1:].split("/")
    ), reason)
    return value


def _join(root, path):
    return root if path == "/" else root.rstrip("/") + path


def _uint(value, reason, maximum=I64_MAX):
    _require(type(value) is int and 0 <= value <= maximum, reason)
    return value


def _flag(value, reason):
    return _uint(value, reason, 1)


def _decimal(value, reason):
    _require(isinstance(value, str) and re.fullmatch(r"(?:0|[1-9][0-9]{0,19})", value), reason)
    return _uint(int(value), reason, U64_MAX)


def _timestamp(value, reason):
    match = TIME.fullmatch(_text(value, reason))
    _require(match is not None, reason)
    day, hour, minute, second, fraction, zone = match.groups()
    hour, minute, second = int(hour), int(minute), int(second)
    _require(hour < 24 and minute < 60 and second < 60, reason)
    if zone == "Z":
        offset = 0
    else:
        zh, zm = int(zone[1:3]), int(zone[4:])
        _require(zh < 24 and zm < 60, reason)
        offset = (zh * 60 + zm) * 60 * (1 if zone[0] == "+" else -1)
    try:
        epoch = (date.fromisoformat(day) - date(1970, 1, 1)).days * 86400
    except ValueError:
        raise ValueError(reason) from None
    seconds = epoch + hour * 3600 + minute * 60 + second - offset
    ns = int((fraction or "").ljust(9, "0"))
    return seconds, ns


def _identity(info, reason):
    _require(isinstance(info, dict) and isinstance(info.get("Identity"), dict), reason)
    identity = info["Identity"]
    _require(set(identity) == {"Inode", "Device", "BirthTime", "Generation"}, reason)
    inode = _uint(identity["Inode"], reason, U64_MAX)
    _uint(identity["Device"], reason, U64_MAX)
    birth = _timestamp(identity["BirthTime"], reason)
    generation = _uint(identity["Generation"], reason, U64_MAX)
    _require(inode > 0 and (birth != (-62135596800, 0) or generation != 0), reason)
    return str(inode), ":".join(str(v) for v in (*birth, generation))


def _write_info(info, reason):
    inode, _ = _identity(info, reason)
    _require(set(info) == {"Identity", "Mode", "Size", "Modified", "Changed", "Links"}, reason)
    mode = _uint(info["Mode"], reason, (1 << 32) - 1)
    _uint(info["Size"], reason)
    _require(_uint(info["Links"], reason, U64_MAX) != 0, reason)
    _timestamp(info["Modified"], reason)
    _timestamp(info["Changed"], reason)
    _require(mode & GO_TYPE_MASK in (0, TRASH_DIR, TRASH_SYMLINK), reason)
    return inode, mode & GO_TYPE_MASK


class _Workspace:
    def __init__(self, old, new, options):
        self.old, self.new, self.options = old, new, options
        self.count = Counter(dict.fromkeys(COUNTERS, 0))
        self.owners = {row[0] for row in new.execute("SELECT id FROM users")}
        self.sources, self.roots = {}, {}
        sources = options.get("sources", {})
        _require(isinstance(sources, dict), "workspace source mapping invalid")
        for legacy_name, source in sources.items():
            reason = "workspace source mapping invalid"
            _text(legacy_name, reason, blank=False)
            _require(isinstance(source, dict), reason)
            root = _path(source.get("root"), reason)
            real = _path(source.get("real_root", root), reason)
            name = _text(source.get("name", legacy_name), reason, blank=False)
            _require(name not in self.sources and root not in self.roots, reason)
            _require(legacy_name not in self.sources, reason)
            self.sources[name] = self.sources[legacy_name] = (name, root, real, source)
            self.roots[root] = self.sources[name]
            if real != root:
                _require(real not in self.roots, reason)
                self.roots[real] = self.sources[name]
        self.jobs = {}
        self.trash = {}
        self.linked_trash = {}

    def source(self, name):
        _require(isinstance(name, str) and name in self.sources, "workspace source unmapped")
        return self.sources[name]

    def owner(self, value):
        _require(isinstance(value, str) and value in self.owners, "workspace owner unmapped")
        return value

    def scope(self, owner, job_id, name):
        reason = "workspace historical job scope unmapped"
        scopes = self.options.get("job_scopes", {}).get(job_id, {})
        if name in scopes:
            return _path(scopes[name], reason)
        scopes = self.options.get("owner_scopes", {}).get(owner, {})
        return _path(scopes.get(name), reason)

    @staticmethod
    def match_historical_device(value, source, reason):
        legacy_device = _decimal(value, reason)
        return source.get("verified_snapshot", False) or legacy_device in source.get("devices", ())

    def read_trash(self):
        seen = {entry[1]: set() for entry in self.roots.values()}
        for row in self.old.execute("SELECT * FROM finder_trash ORDER BY id"):
            reason = "workspace trash row unmapped"
            trash_id = _text(row["id"], reason, blank=False)
            _require(not any(char in trash_id for char in "/\\") and trash_id not in (".", ".."), reason)
            owner = self.owner(row["owner"])
            name, root, real, source = self.source(row["source"])
            scope = _path(row["scope"], reason)
            original = _join(scope, _path(row["path"], reason))
            _require(original != "/" and row["source_root"] in (root, real) and
                     row["original"] in (_join(real, original), _join(root, original)), reason)
            state = row["state"]
            _require(state in ("trashed", "restored", "purged"), "workspace trash has unresolved state")
            seconds, ns = _timestamp(row["deleted_at"], reason)
            deleted = seconds * 1_000_000_000 + ns
            _require(-I64_MAX - 1 <= deleted <= I64_MAX, reason)
            size = _uint(row["size"], reason)
            is_dir = _flag(row["is_dir"], reason)
            vault = source.get("vault")
            _require(isinstance(vault, dict), "workspace vault inventory missing")
            inode = generation = vault_path = None
            if state == "trashed":
                meta_reason = "workspace active vault identity unverified"
                roots = source.get("vault_roots", (source.get("vault_root"),))
                allowed = {_join(_path(vault_root, meta_reason), "/" + trash_id) for vault_root in roots}
                _require(row["vault"] in allowed, meta_reason)
                info = vault.get(trash_id)
                inode, kind = _write_info(info, meta_reason)
                born = _timestamp(info["Identity"]["BirthTime"], meta_reason)
                _require(inode == row["inode"] and self.match_historical_device(row["device"], source, meta_reason)
                         and (born == (-62135596800, 0) or born <= (seconds, ns))
                         and bool(is_dir) == (kind == TRASH_DIR) and
                         (kind != 0 or info["Size"] == size), meta_reason)
                generation, vault_path = _dump(info), trash_id
                seen[root].add(trash_id)
            else:
                _require(trash_id not in vault, "workspace terminal trash remains in vault")
                if row["inode"] not in (None, ""):
                    inode = str(_decimal(row["inode"], reason))
            self.trash[trash_id] = (owner, name, original, deleted, size, is_dir, state, vault_path, inode, generation)
            self.count["trash_" + state] += 1
        for root, records in seen.items():
            source = self.roots[root][3]
            vault = source.get("vault")
            _require(isinstance(vault, dict) and vault.keys() == records, "workspace vault inventory mismatch")

    def groups(self, table, kind):
        groups = {}
        order = "job,ordinal" if kind == "parts" else "job"
        for row in self.old.execute(f"SELECT * FROM {table} ORDER BY {order}"):
            job_id = row["job"]
            _require(job_id in self.jobs, "workspace orphan job metadata")
            if kind == "parts":
                ordinal = _uint(row["ordinal"], "workspace job ordinal invalid")
                group = groups.setdefault(job_id, {})
                _require(ordinal not in group, "workspace job ordinal duplicated")
                group[ordinal] = row
            else:
                _require(job_id not in groups, "workspace job metadata duplicated")
                groups[job_id] = row
        return groups

    def target(self, raw, owner, job_id, override=None):
        reason = "workspace job item unmapped"
        _require(isinstance(raw, dict), reason)
        options = {}
        nullable = {"paths": list, "enabled": bool, "size": int, "directory": bool}
        strings = {"archiveFormat", "conflictPolicy", "alias", "trashId", "tag"}
        _require(raw.keys() <= strings | nullable.keys() | {"fromSource", "fromPath", "toSource", "toPath"}, reason)
        endpoints = []
        scope_from = None
        for endpoint in ("from", "to"):
            legacy = raw.get(endpoint + "Source") or ""
            path = raw.get(endpoint + "Path") or ""
            if endpoint == "to" and override is not None:
                path = override
            if not path:
                _require(not legacy or endpoint == "to", reason)
                endpoints.extend(("", ""))
                continue
            name = self.source(legacy)[0]
            scope = self.scope(owner, job_id, legacy)
            if endpoint == "from":
                scope_from = scope
            endpoints.extend((name, _join(scope, _path(path, reason))))
        _require(endpoints[0] or endpoints[2], reason)
        for key in sorted(strings | nullable.keys()):
            value = raw.get(key)
            if value is None:
                continue
            _require(type(value) is nullable.get(key, str), reason)
            if key == "size":
                _uint(value, reason)
            elif key == "paths":
                _require(scope_from is not None, reason)
                value = [_join(scope_from, _path(item, reason)) for item in value]
            elif isinstance(value, str):
                _text(value, reason)
            options[key] = value
        return (*endpoints, options)

    def read_jobs(self):
        for row in self.old.execute("SELECT * FROM finder_copies ORDER BY id"):
            job_id = row["id"]
            _require(isinstance(job_id, str) and JOB_ID.fullmatch(job_id), "workspace job identity invalid")
            state = row["state"]
            _require(state not in ACTIVE, "workspace has active legacy jobs")
            _require(state in TERMINAL, "workspace legacy job state unmapped")
            self.jobs[job_id] = row

        commands = self.groups("finder_commands", "single")
        intents = self.groups("finder_copy_intents", "single")
        parts = self.groups("finder_copy_parts", "parts")
        command_parts = self.groups("finder_command_parts", "parts")
        dependencies = self.groups("finder_job_dependencies", "single")
        self.count.update({"copy_intents": len(intents), "job_dependencies": len(dependencies)})

        for table in SIDECARS[-3:]:
            for record in self.old.execute(f"SELECT * FROM {table}"):
                job_id = record["job"]
                _require(job_id in self.jobs, "workspace orphan job metadata")
                reconciled = job_id in self.options.get("settled_jobs", ())
                if table == "finder_transfer_conflicts":
                    _require(reconciled and bool(record["choice"]), "workspace unresolved legacy transfer conflict")
                else:
                    _require(reconciled, "workspace legacy transfer journal requires reconciliation")
                self.count["superseded_" + table.removeprefix("finder_")] += 1

        undo_parents = {}
        for child, link in dependencies.items():
            parent = link["parent"]
            valid = (parent in commands and child in commands and parent != child and
                     commands[parent]["kind"] == "trash" and commands[child]["kind"] == "restore" and
                     self.jobs[parent]["owner"] == self.jobs[child]["owner"] and parent not in undo_parents)
            _require(valid, "workspace job dependency unmapped")
            undo_parents[parent] = child

        for job_id, row in self.jobs.items():
            self.write_job(job_id, row, commands.get(job_id), intents.get(job_id), parts.get(job_id, {}),
                           command_parts.get(job_id, {}), job_id in undo_parents or job_id in dependencies)

    def write_job(self, job_id, row, command, intent, parts, command_parts, has_dependency):
        reason = "workspace historical job unmapped"
        state, owner = row["state"], self.owner(row["owner"])
        kind = command["kind"] if command else "copy"
        _require(kind in LABELS and (command is None or kind != "copy"), reason)
        _require(not (command and intent) and (command is not None or not command_parts), reason)
        restart = _flag(row["restart"], reason)
        if state != "completed" or restart:
            _require(job_id in self.options.get("settled_jobs", ()), "workspace legacy job requires reconciliation")
            self.count["superseded_jobs"] += 1
        spec = _json(row["spec"], list, reason)
        _require(spec, reason)
        if intent:
            original = _json(intent["input"], list, reason)
            _require(len(original) == len(spec) and all(isinstance(item, dict) for item in original), reason)
        ordinals = set(range(len(spec)))
        _require(parts.keys() == ordinals and (not command or command_parts.keys() == ordinals), reason)
        completed = _uint(row["completed"], reason)
        finished = sum(_flag(part["finished"], reason) for part in parts.values())
        _require(completed == finished and (state != "completed" or finished == len(spec)),
                 "workspace job item progress mismatch")
        details = {"undoable": False}
        focus_ordinal = 0
        if command:
            code = _uint(command["code"], reason, 599)
            focus_ordinal = _uint(command["ordinal"], reason)
            _require(focus_ordinal < len(spec), reason)
            if code:
                details["code"] = code
            if focus_ordinal:
                details["ordinal"] = focus_ordinal
        items = []
        undo = []
        for ordinal, raw in enumerate(spec):
            part = command_parts.get(ordinal)
            override = None
            if part:
                _flag(part["ready"], reason)
                _uint(part["received"], reason)
                override = _text(part["destination"], reason) or None
            target = self.target(raw, owner, job_id, override)
            src, src_path, dst, dst_path, opts = target
            item_state = "completed" if parts[ordinal]["finished"] else (
                "failed" if state == "failed" and ordinal == focus_ordinal else "cancelled"
            )
            if part and kind == "upload" and item_state == "completed":
                expected = opts.get("size", 0)
                _require(part["ready"] == 1 and part["received"] == expected, "workspace upload receipt unmapped")
                details["received"] = details.get("received", 0) + part["received"]
                details["expected"] = details.get("expected", 0) + expected
            if part and kind in ("trash", "restore", "purge", "empty"):
                trash_id = _text(part["trash_id"], reason)
                entry = self.trash.get(trash_id)
                supplied = opts.get("trashId", "")
                _require(not supplied or trash_id == supplied, reason)
                if entry:
                    _require((owner, src, src_path) == entry[:3], "workspace trash job identity mismatch")
                if kind == "trash" and item_state == "completed":
                    _require(trash_id, reason)
                    if entry:
                        _require(trash_id not in self.linked_trash, "workspace trash job identity mismatch")
                        self.linked_trash[trash_id] = job_id
                    if entry and entry[6] == "trashed" and not has_dependency:
                        undo.append((ordinal, {"kind": "restore", "item": {
                            "fromSource": src, "fromPath": src_path, "toSource": src,
                            "toPath": src_path, "trashId": trash_id,
                        }}))
                    else:
                        self.count["retired_trash_undo_steps"] += 1
            items.append((item_state, src, src_path, dst, dst_path, _dump(opts)))

        _, src, src_path, dst, dst_path, _ = items[0]
        name = posixpath.basename(src_path or dst_path) or (src or dst)
        destination = posixpath.dirname(dst_path) if dst else ""
        hidden = _flag(row["hidden"], reason)
        created, updated = _uint(row["created"], reason), _uint(row["updated"], reason)
        _require(created <= updated, reason)
        details.update(legacyCreatedMs=created, legacyUpdatedMs=updated, undoable=bool(undo and not hidden))
        actions = ["dismiss"]
        if details["undoable"]:
            actions.append("undo")
        rate = row["rate"]
        _require(type(rate) in (int, float) and math.isfinite(rate) and rate >= 0, reason)
        icon, verb = LABELS[kind]
        if kind == "copy" and len(items) > 1:
            icon = "zip"
        elif kind == "upload":
            icon = "document"
        self.new.execute(
            """INSERT INTO finder_jobs(id,user_id,kind,state,source_name,path,destination,name,icon,verb,
                   actions,count,completed,total,copied,known,current,reason,created,updated,details,dismissed)
               VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)""",
            (job_id, owner, kind, state, dst or src, dst_path or src_path, destination, name, icon, verb,
             _dump(actions), len(items), completed, _uint(row["total"], reason), _uint(row["copied"], reason),
             _flag(row["known"], reason), _text(row["current"], reason), _text(row["reason"], reason),
             created // 1000, updated // 1000, _dump(details), hidden),
        )
        self.new.executemany(
            """INSERT INTO finder_job_items(job_id,ordinal,state,from_source,from_path,to_source,to_path,target)
               VALUES (?,?,?,?,?,?,?,?)""",
            ((job_id, ordinal, *item) for ordinal, item in enumerate(items)),
        )
        # Terminal records require the execution marker for Dismiss/Undo.
        # Without work rows the legacy operation has no claimable items.
        request_hash = hashlib.sha256(b"finder/p5/legacy-job\0" + job_id.encode("ascii")).digest()
        self.new.execute("INSERT INTO finder_job_execution(job_id,request_hash) VALUES (?,?)", (job_id, request_hash))
        if undo and not hidden:
            self.new.executemany("INSERT INTO finder_job_undo_steps(job_id,ordinal,step) VALUES (?,?,?)",
                                 ((job_id, ordinal, _dump(step)) for ordinal, step in undo))
        self.count.update({"jobs": 1, "command_jobs" if command else "copy_jobs": 1,
                           "job_items": len(items), "completed_job_items": completed,
                           "dismissed_jobs": hidden, "copy_parts": len(parts),
                           "command_parts": len(command_parts),
                           "undo_jobs": int(details["undoable"]), "undo_steps": len(undo) if not hidden else 0})

    def write_trash(self):
        self.new.executemany(
            """INSERT INTO finder_trash(id,user_id,source_name,original_path,deleted_ns,size,is_dir,
                   state,vault_path,inode,generation,job_id) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)""",
            ((key, *entry, self.linked_trash.get(key)) for key, entry in self.trash.items()),
        )
        self.count["trash_rows"] = len(self.trash)

    def write_library(self):
        for row in self.old.execute("SELECT * FROM finder_library ORDER BY owner,source,path"):
            reason = "workspace library identity unverified"
            owner = self.owner(row["owner"])
            _require(row["source"] in self.roots, "workspace library source unmapped")
            name, _, _, source = self.roots[row["source"]]
            path = _path(row["path"], reason)
            tags = _json(row["tags"], list, reason, null=[])
            _require(all(isinstance(tag, str) and "\0" not in tag for tag in tags), reason)
            favorite, opened = _flag(row["favorite"], reason), _uint(row["opened"], reason)
            if not (favorite or opened or tags):
                self.count["library_inactive_rows"] += 1
                continue
            observations = source.get("library", {})
            observation = observations.get((owner, path), observations.get(path))
            if observation == "stale":
                # This prefix cannot match workspaceGeneration's numeric components.
                # Retain the old association while keeping it out of the live Library.
                old_inode = row["inode"]
                if not isinstance(old_inode, str) or not old_inode.isascii() or not old_inode.isdecimal():
                    old_inode = ""
                inode = old_inode if 0 < len(old_inode) <= 20 and 0 < int(old_inode) <= U64_MAX else str(U64_MAX)
                guard = _dump([row["source"], path, row["device"], row["inode"]])
                generation = "legacy-unverified:" + hashlib.sha256(guard.encode("utf-8")).hexdigest()
                observed_path = path
                self.count["library_archived_rows"] += 1
            else:
                _require(isinstance(observation, dict), reason)
                inode, generation = _identity(observation.get("info"), reason)
                _require(inode == row["inode"] and self.match_historical_device(row["device"], source, reason), reason)
                observed_path = _path(observation.get("path"), reason)
                self.count["library_relocated_rows"] += int(observed_path != path)
            self.new.execute(
                """INSERT INTO finder_library(user_id,source_name,inode,generation,path,opened,favorite,tags)
                   VALUES (?,?,?,?,?,?,?,?)""",
                (owner, name, inode, generation, observed_path, opened // 1000, favorite, _dump(tags)),
            )
            self.count["library_rows"] += 1

    def write_retention(self):
        for row in self.old.execute("SELECT * FROM finder_retention ORDER BY source,source_root"):
            reason = "workspace retention rule unmapped"
            name, root, real, _ = self.source(row["source"])
            days = _uint(row["days"], reason, 3650)
            _require(row["source_root"] in (root, real) and days >= 1, reason)
            self.new.execute("INSERT INTO retention(source,enabled,days) VALUES (?,?,?)",
                             (name, _flag(row["enabled"], reason), days))
            self.count["retention_rows"] += 1


def migrate(old, new, ctx):
    """Copy workspace rows into the driver transaction, returning counts only."""
    try:
        _require(new.in_transaction, "workspace requires driver transaction")
        if old.execute("SELECT 1 FROM finder_copies WHERE state NOT IN ('completed','cancelled','failed') LIMIT 1").fetchone():
            states = {row[0] for row in old.execute("SELECT DISTINCT state FROM finder_copies")}
            _require(not (states & ACTIVE), "workspace has active legacy jobs")
            raise ValueError("workspace legacy job state unmapped")
        options = ctx.get("workspace")
        if options is None:
            options = _observe(old, new, ctx)
        ws = _Workspace(old, new, options)
        ws.read_trash()
        ws.read_jobs()
        ws.write_trash()
        ws.write_library()
        ws.write_retention()
        _account(ctx, ws.count)
        return dict(ws.count)
    except OSError:
        raise ValueError("workspace source observation failed") from None
    except sqlite3.Error:
        raise ValueError("workspace database conversion failed") from None
    except (AttributeError, KeyError, OverflowError, TypeError, UnicodeError):
        raise ValueError("workspace input format unmapped") from None


def _account(ctx, count):
    account = getattr(ctx, "account", None)
    if account is None:
        return
    migrated = {
        "finder_copies": "jobs", "finder_copy_parts": "copy_parts", "finder_commands": "command_jobs",
        "finder_command_parts": "command_parts", "finder_trash": "trash_rows",
        "finder_library": "library_rows", "finder_retention": "retention_rows",
    }
    retired = {
        "finder_copy_intents": "copy_intents", "finder_job_dependencies": "job_dependencies",
        "finder_transfer_parts": "superseded_transfer_parts", "finder_transfer_rules": "superseded_transfer_rules",
        "finder_transfer_conflicts": "superseded_transfer_conflicts", "finder_library": "library_inactive_rows",
    }
    for table in sorted(migrated.keys() | retired.keys()):
        account(table, migrated=count[migrated[table]] if table in migrated else 0,
                retired=count[retired[table]] if table in retired else 0)


def _format_epoch(seconds, ns):
    stamp = datetime.fromtimestamp(seconds).astimezone()
    raw_offset = stamp.strftime("%z")
    offset = "Z" if raw_offset == "+0000" else raw_offset[:3] + ":" + raw_offset[3:5]
    return f"{stamp.year:04d}-{stamp.month:02d}-{stamp.day:02d}T{stamp:%H:%M:%S}.{ns:09d}{offset}"


def _go_mode(mode):
    kind = 0
    if stat.S_ISDIR(mode):
        kind = TRASH_DIR
    elif stat.S_ISLNK(mode):
        kind = TRASH_SYMLINK
    elif not stat.S_ISREG(mode):
        raise ValueError("workspace source object type unsupported")
    for bit, go_bit in ((stat.S_ISUID, 23), (stat.S_ISGID, 22), (stat.S_ISVTX, 20)):
        if mode & bit:
            kind |= 1 << go_bit
    return kind | (mode & 0o777)


class _PhysicalIdentity:
    """Read the same nanosecond birth time, generation and mount as the backend."""
    def __init__(self):
        self.libc = ctypes.CDLL(None, use_errno=True)
        if sys.platform == "darwin":
            self.read = self.darwin
            self.fstatat = self.libc.fstatat
            self.fstatat.argtypes = (ctypes.c_int, ctypes.c_char_p, ctypes.c_void_p, ctypes.c_int)
        elif sys.platform.startswith("linux"):
            self.read = self.linux
            self.statx = self.libc.statx
            self.statx.argtypes = (ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_uint, ctypes.c_void_p)
        else:
            raise ValueError("workspace source observation platform unsupported")

    @staticmethod
    def checked(result):
        if result != 0:
            raise OSError(ctypes.get_errno(), "workspace metadata read failed")

    def darwin(self, fd, leaf):
        # Darwin's 64-bit ino64 ABI. Cross-check the values against os.stat
        # before using fields Python 3.9 does not expose at full precision.
        data = ctypes.create_string_buffer(144)
        self.checked(self.fstatat(fd, os.fsencode(leaf), data, 0x20))
        info = os.stat(leaf, dir_fd=fd, follow_symlinks=False)
        device, mode, links, inode = struct.unpack_from("=IHHQ", data)
        modified, changed, born = (struct.unpack_from("=qq", data, offset) for offset in (48, 64, 80))
        size = struct.unpack_from("=q", data, 96)[0]
        generation = struct.unpack_from("=I", data, 120)[0]
        _require((device, mode, links, inode, size, generation) ==
                 (info.st_dev, info.st_mode, info.st_nlink, info.st_ino, info.st_size, info.st_gen) and
                 modified[0] * 10**9 + modified[1] == info.st_mtime_ns and
                 changed[0] * 10**9 + changed[1] == info.st_ctime_ns,
                 "workspace source metadata changed")
        return self.result(device, inode, born if any(born) else None,
                           generation, mode, size, links, modified, changed), device

    def linux(self, fd, leaf):
        # Linux statx UAPI layout, including mount ID for same-device bind mounts.
        data = ctypes.create_string_buffer(256)
        required = 0x13c7  # MNT_ID, SIZE, INO, CTIME, MTIME, NLINK, MODE, TYPE
        nofollow_noautomount = 0x100 | 0x800
        self.checked(self.statx(fd, os.fsencode(leaf), nofollow_noautomount, required | 0x800, data))
        mask = struct.unpack_from("=I", data)[0]
        _require(mask & required == required, "workspace source metadata unavailable")
        links = struct.unpack_from("=I", data, 16)[0]
        mode = struct.unpack_from("=H", data, 28)[0]
        inode, size = struct.unpack_from("=QQ", data, 32)
        changed, modified = (struct.unpack_from("=qI", data, offset) for offset in (96, 112))
        born = struct.unpack_from("=qI", data, 80) if mask & 0x800 else None
        major, minor, mount = struct.unpack_from("=IIQ", data, 136)
        return self.result(os.makedev(major, minor), inode, born,
                           0, mode, size, links, modified, changed), mount

    @staticmethod
    def result(device, inode, born, generation, mode, size, links, modified, changed):
        return {
            "Identity": {"Device": device, "Inode": inode, "Generation": generation,
                         "BirthTime": _format_epoch(*born) if born else "0001-01-01T00:00:00Z"},
            "Mode": _go_mode(mode), "Size": size, "Links": links,
            "Modified": _format_epoch(*modified), "Changed": _format_epoch(*changed),
        }


@contextmanager
def _directory(path, base=None):
    flags = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
    fd = os.open("/", flags) if base is None else os.dup(base)
    try:
        for part in path.strip("/").split("/") if path != "/" else ():
            # Listing the pinned parent also rejects case/normalization aliases.
            if part not in os.listdir(fd):
                raise FileNotFoundError
            child = os.open(part, flags, dir_fd=fd)
            os.close(fd)
            fd = child
        yield fd
    finally:
        os.close(fd)


def _configured_sources(old, ctx):
    reason = "workspace source mapping invalid"
    source_map = dict(ctx.get("source_map", {}))
    paths = ctx.get("source_paths", {})
    config = ctx.get("source_config", {})
    configured = config.get("server", {}).get("sources", config.get("sources", []))
    sources = {}
    legacy_names = {}
    for entry in configured:
        legacy = _text(entry.get("name"), reason, blank=False)
        root = _path(entry.get("path"), reason)
        opts = entry.get("config") or {}
        if opts.get("disabled"):
            continue
        name = source_map.get(legacy, source_map.get(root, legacy))
        _require(name in paths and name not in sources, reason)
        sources[name] = (legacy, root, opts.get("trashPath"))
        legacy_names[legacy] = name

    for table in ("finder_trash", "finder_retention"):
        for legacy, root in old.execute(f"SELECT DISTINCT source,source_root FROM {table}"):
            _path(root, reason)
            name = legacy_names.get(legacy, source_map.get(legacy, source_map.get(root, legacy)))
            _require(name in paths, "workspace source unmapped")
            record = sources.setdefault(name, (legacy, root, None))
            _require(record[0] == legacy and record[1] == root, reason)
            legacy_names[legacy] = name

    for (root,) in old.execute("SELECT DISTINCT source FROM finder_library"):
        _path(root, reason)
        names = [name for name, path in paths.items() if
                 source_map.get(root) == name or root == os.fspath(path) or
                 name in sources and sources[name][1] == root]
        _require(len(names) == 1, "workspace library source unmapped")
        name = names[0]
        sources.setdefault(name, (name, root, None))
    return sources


def _matches_library(info, device, inode, opened):
    identity = info["Identity"]
    if (device, inode) != (identity["Device"], identity["Inode"]):
        return False
    birthday, nanoseconds = _timestamp(identity["BirthTime"], "workspace library identity unverified")
    # The strict bound avoids aliasing a reused inode born within the same
    # millisecond as the legacy observation.
    return (opened and birthday * 10**9 + nanoseconds < opened * 10**6
            and (birthday != -62135596800 or identity["Generation"] != 0)
            and info["Mode"] & GO_TYPE_MASK != TRASH_SYMLINK)


def _observe_library(observer, files, mount, device, source, rows):
    observations, lookups = {}, {}
    reason = "workspace library identity unverified"
    for row in rows:
        if not (row["favorite"] or row["opened"] or row["tags"] not in ("[]", "null")):
            continue
        path = _path(row["path"], reason)
        key = row["owner"], path
        observations[key] = "stale"
        # Nullable/empty pre-identity marks cannot be bound to an occupant.
        if not row["device"] or not row["inode"] or not row["opened"]:
            continue
        inode = _decimal(row["inode"], reason)
        if not _Workspace.match_historical_device(row["device"], source, reason) or not inode:
            continue
        opened = _uint(row["opened"], reason)
        directory, leaf = posixpath.split(path)
        try:
            with _directory(directory or "/", files) as parent:
                if leaf and leaf not in os.listdir(parent):
                    raise FileNotFoundError
                data, found_mount = observer.read(parent, leaf or ".")
        except (FileNotFoundError, NotADirectoryError):
            pass
        else:
            if mount == found_mount and _matches_library(data, device, inode, opened):
                observations[key] = {"path": path, "info": data}
                continue
        lookups.setdefault(inode, []).append((key, opened))

    if not lookups:
        return observations
    matches = {}
    _scan_library_inodes(observer, files, "/", mount, device, lookups, matches)
    for inode, requests in lookups.items():
        candidates = matches.get(inode, ())
        for key, opened in requests:
            eligible = [(path, info) for path, info in candidates if _matches_library(info, device, inode, opened)]
            if len(eligible) == 1:
                path, info = eligible[0]
                observations[key] = {"path": path, "info": info}
    return observations


def _scan_library_inodes(observer, directory, path, mount, device, lookups, matches):
    """Search metadata only when the original path no longer identifies the mark."""
    for leaf in sorted(os.listdir(directory)):
        info = os.stat(leaf, dir_fd=directory, follow_symlinks=False)
        if info.st_dev != device or not (stat.S_ISREG(info.st_mode) or stat.S_ISDIR(info.st_mode)):
            continue
        current = _join(path, "/" + leaf)
        if "\\" in current:  # Not a backend address.
            continue
        if info.st_ino in lookups or stat.S_ISDIR(info.st_mode):
            data, actual_mount = observer.read(directory, leaf)
            if actual_mount != mount:
                continue
            _require(data["Identity"]["Inode"] == info.st_ino, "workspace source metadata changed")
            if info.st_ino in lookups:
                matches.setdefault(info.st_ino, []).append((current, data))
        if stat.S_ISDIR(info.st_mode):
            with _directory(leaf, directory) as child:
                confirmed, child_mount = observer.read(child, ".")
                _require(child_mount == mount and confirmed == data, "workspace source metadata changed")
                _scan_library_inodes(observer, child, current, mount, device, lookups, matches)


def _observe(old, new, ctx):
    paths = ctx.get("source_paths", {})
    configured = _configured_sources(old, ctx)
    sources = {}
    observer = _PhysicalIdentity() if paths else None
    aliases = {name: entry[0] for name, entry in configured.items()}

    journal_is_clear = True
    for name, path in sorted(paths.items()):
        physical = _path(os.fspath(path), "workspace source path invalid")
        parent, files_name = posixpath.split(physical)
        legacy_name, root, configured_vault = configured.get(name, (name, physical, None))
        # A migration on a remounted copy still recognizes both the legacy
        # spelling and the physical root supplied by configuration.
        source = {"name": name, "root": root, "real_root": physical, "vault": {}, "library": {}}
        with _directory(parent) as volume, _directory(files_name, volume) as files:
            volume_info, volume_mount = observer.read(volume, ".")
            files_info, files_mount = observer.read(files, ".")
            _require(volume_mount == files_mount and
                     volume_info["Identity"]["Device"] == files_info["Identity"]["Device"],
                     "workspace source mount mismatch")
            # Parent custody establishes the selected dataset lineage. The
            # observer independently pins both the configured root and the
            # immutable mount. Numeric st_dev can differ across ZFS snapshots.
            attested = ctx.get("source_devices", {}).get(name, ())
            source["devices"] = [_uint(item, "workspace source device mapping invalid", U64_MAX)
                                 for item in (*attested, files_info["Identity"]["Device"])]
            source["verified_snapshot"] = bool(
                ctx.get("source_config") and name in configured
                and os.fstatvfs(volume).f_flag & os.ST_RDONLY
                and os.fstatvfs(files).f_flag & os.ST_RDONLY
            )
            for area in ("park", "stage"):
                try:
                    with _directory(area, volume) as directory:
                        journal_is_clear = journal_is_clear and not os.listdir(directory)
                except FileNotFoundError:
                    continue
            if configured_vault:
                _path(configured_vault, "workspace vault configuration invalid")
            vault_leaf = posixpath.basename(configured_vault) if configured_vault else "trash"
            with _directory(vault_leaf, volume) as vault:
                vault_info, vault_mount = observer.read(vault, ".")
                _require(vault_mount == volume_mount and (vault_info["Mode"] & 0o777) == 0o700,
                         "workspace vault mount or permissions invalid")
                physical_vault = _join(parent, "/" + vault_leaf)
                legacy_vault = configured_vault or _join(posixpath.dirname(root), "/" + vault_leaf)
                source["vault_roots"] = (physical_vault, legacy_vault)
                for name_in_vault in sorted(os.listdir(vault)):
                    info, mount = observer.read(vault, name_in_vault)
                    _require(mount == vault_mount, "workspace vault nested mount")
                    source["vault"][name_in_vault] = info
            rows = old.execute("SELECT * FROM finder_library WHERE source IN (?,?) ORDER BY owner,path", (root, physical))
            source["library"] = _observe_library(observer, files, files_mount,
                                                   files_info["Identity"]["Device"], source, rows)
            _require(observer.read(volume, ".") == (volume_info, volume_mount) and
                     observer.read(files, ".") == (files_info, files_mount),
                     "workspace source metadata changed")
        sources[legacy_name] = source

    scopes = {}
    for owner, name, scope in new.execute("SELECT user_id,source,path FROM path_acls WHERE is_scope=1"):
        legacy_name = aliases.get(name, name)
        scopes.setdefault(owner, {})[legacy_name] = scope
    # Cleanroom policy grants administrators source-root scope in the absence
    # of an explicit migrated scope; the legacy jobs must use that same basis.
    for owner, in new.execute("SELECT id FROM users WHERE admin=1"):
        for legacy_name in sources:
            scopes.setdefault(owner, {}).setdefault(legacy_name, "/")

    settled = set()
    if journal_is_clear and paths:
        for row in old.execute("""SELECT j.id FROM finder_copies j
            WHERE j.state IN ('failed','cancelled') AND
                NOT EXISTS (SELECT 1 FROM finder_copy_parts p WHERE p.job=j.id AND p.finished=0
                            AND (coalesce(p.publish_id,'')<>'' OR coalesce(p.size,0)<>0)) AND
                NOT EXISTS (SELECT 1 FROM finder_command_parts p JOIN finder_copy_parts c USING(job,ordinal)
                            WHERE p.job=j.id AND c.finished=0
                            AND (coalesce(p.received,0)<>0 OR coalesce(p.trash_id,'')<>'')) AND
                NOT EXISTS (SELECT 1 FROM finder_transfer_parts p WHERE p.job=j.id) AND
                NOT EXISTS (SELECT 1 FROM finder_transfer_conflicts p WHERE p.job=j.id) AND
                NOT EXISTS (SELECT 1 FROM finder_transfer_rules p WHERE p.job=j.id)"""):
            settled.add(row["id"])
    _require(journal_is_clear, "workspace staging or park requires reconciliation")
    return {"sources": sources, "owner_scopes": scopes, "settled_jobs": settled}
