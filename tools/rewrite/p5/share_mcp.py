"""Move legacy share state and Finder-issued MCP authorization into P5 SQLite.

The driver supplies snapshot_time, source_map and source_paths, and owns both
transactions. Configure mcp_resource_url to the exact destination audience
when the snapshot has live authorizations or unredeemed authorization codes.
Short-lived consent forms must restart. Legacy MCP request IDs survive as
owner-wide replay markers because the prior request namespace was owner-wide.
"""

import base64
import binascii
import json
import re
import sqlite3
from urllib.parse import urlsplit
from uuid import UUID


LEGACY_REQUESTS = "finder_mcp_legacy_requests"
LEGACY_CODES = "mcp_legacy_oauth_code_replays"
SCOPES = frozenset("finder:" + scope for scope in
                   ("read", "create", "modify", "delete", "download", "share",
                    "revoke", "purge", "admin"))
HEX_DIGEST = re.compile(r"[0-9a-f]{64}\Z", re.ASCII)
BCRYPT = re.compile(r"\$2[abxy]?\$(?:0[4-9]|[12][0-9]|3[01])\$[./0-9A-Za-z]{53}\Z")
CLIENT_UNAPPROVED_LIFE = 86400
CLIENT_APPROVED_LIFE = 30 * CLIENT_UNAPPROVED_LIFE


def require(test, reason):
    if not test:
        raise ValueError(reason)


def tables(db):
    return {row["name"] for row in db.execute("SELECT name FROM main.sqlite_schema WHERE type='table'")}


def text(value):
    return isinstance(value, str) and bool(value) and "\x00" not in value


def integer(value, *, minimum=0):
    return type(value) is int and minimum <= value <= 9223372036854775807


def hex_digest(value):
    return isinstance(value, str) and HEX_DIGEST.fullmatch(value) is not None


def opaque(value, prefix, size):
    if not isinstance(value, str) or not value.startswith(prefix):
        return False
    encoded = value[len(prefix):]
    try:
        raw = base64.urlsafe_b64decode(encoded + "=" * (-len(encoded) % 4))
    except (binascii.Error, ValueError):
        return False
    return len(raw) == size and base64.urlsafe_b64encode(raw).decode().rstrip("=") == encoded


def uuid_text(value):
    try:
        return str(UUID(value)) == value
    except (ValueError, AttributeError, TypeError):
        return False


def canonical_owner(value):
    if type(value) is int:
        value = str(value)
    require(isinstance(value, str) and re.fullmatch(r"0|[1-9][0-9]{0,19}", value)
            and int(value) <= 18446744073709551615, "unsupported legacy share or MCP owner")
    return value


def canonical_path(value):
    return (text(value) and value.startswith("/") and "\\" not in value
            and (value == "/" or all(part not in ("", ".", "..") for part in value[1:].split("/"))))


def share_key(value):
    return (text(value) and len(value.encode("utf-8")) <= 255
            and value not in (".", "..") and "/" not in value and "\\" not in value)


def utf8_text(value, reason):
    if isinstance(value, bytes):
        try:
            return value.decode("utf-8", errors="strict")
        except UnicodeError:
            raise ValueError(reason) from None
    require(isinstance(value, str), reason)
    return value


def json_value(value, reason):
    def unique_object(pairs):
        result = {}
        for key, item in pairs:
            require(key not in result, reason)
            result[key] = item
        return result

    def invalid_constant(_):
        raise ValueError(reason)

    try:
        return json.loads(value, object_pairs_hook=unique_object, parse_constant=invalid_constant)
    except (ValueError, TypeError, RecursionError):
        raise ValueError(reason) from None


def json_text(value):
    return json.dumps(value, sort_keys=True, ensure_ascii=False, separators=(",", ":"))


def normalized_scope(value):
    require(text(value) and set(value.split()) <= SCOPES and bool(value.split()),
            "unsupported legacy MCP scopes")
    return " ".join(value.split())


def valid_redirect(value):
    if (not text(value) or len(value.encode()) > 2048
            or any(ch in value for ch in "#\\ \t\r\n")
            or re.search(r"%(?![0-9a-fA-F]{2})", value)):
        return False
    try:
        uri = urlsplit(value)
        port = uri.port
        return (uri.hostname is not None and uri.username is None and uri.password is None
                and not uri.netloc.endswith(":") and port != 0 and ";" not in uri.query
                and (uri.scheme == "https" or uri.scheme == "http" and port is not None
                     and uri.hostname in ("127.0.0.1", "::1")))
    except ValueError:
        return False


class Import:
    def __init__(self, old, new, ctx):
        self.old, self.new, self.ctx = old, new, ctx
        self.old_tables, self.new_tables = tables(old), tables(new)
        self.now = ctx.get("snapshot_time")
        require(integer(self.now, minimum=1), "missing snapshot time for share and MCP migration")
        self.owners = {row["id"] for row in new.execute("SELECT id FROM main.users")}
        self.legacy_owners = None
        self.source_map = ctx.get("source_map", {})
        self.source_paths = ctx.get("source_paths", {})
        require(isinstance(self.source_map, dict) and isinstance(self.source_paths, dict),
                "invalid share source configuration")
        self.audience = ctx.get("mcp_resource_url")
        self.counts = {}

    def rows(self, table, columns, order):
        if table in self.old_tables:
            return self.old.execute(f"SELECT {columns} FROM main.{table} ORDER BY {order}")
        return ()

    def record(self, table, migrated=0, retired=0):
        if table in self.old_tables:
            account = getattr(self.ctx, "account", None)
            if account is not None:
                account(table, migrated=migrated, retired=retired)
        self.counts[table + "_migrated"] = migrated
        self.counts[table + "_retired"] = retired

    def owner(self, value):
        owner = canonical_owner(value)
        require(owner in self.owners, "unmapped legacy share or MCP owner")
        return owner

    def historical_owner(self, value):
        owner = canonical_owner(value)
        # An absent legacy account is historical evidence only. A new account
        # assigned the same numeric ID must never inherit the old reservation.
        if self.legacy_owners is None:
            self.legacy_owners = {
                canonical_owner(row["user_id"]) for row in self.old.execute("SELECT user_id FROM main.users")
            }
        return self.owner(owner) if owner in self.legacy_owners else None

    def check_audience(self, value, live):
        require(text(value), "invalid legacy MCP audience")
        if live:
            require(value == self.audience, "unmapped active legacy MCP audience")

    def source(self, legacy, *, active):
        require(text(legacy), "invalid legacy share source")
        mapped = self.source_map.get(legacy, legacy)
        require(text(mapped), "invalid share source mapping")
        if mapped in self.source_paths:
            return mapped
        matches = [name for name, path in self.source_paths.items() if path == legacy]
        if len(matches) == 1:
            return matches[0]
        require(not active, "unmapped active legacy share source")
        return mapped

    def shares(self):
        disabled = set()
        for (key,) in self.rows("finder_disabled_shares", "hash", "hash"):
            require(share_key(key), "invalid legacy disabled share key")
            self.new.execute("INSERT INTO finder_disabled_shares(hash) VALUES(?)", (key,))
            disabled.add(key)
        self.record("finder_disabled_shares", len(disabled))
        migrated = overlap = 0
        for row in self.rows("shares", "hash,user_id,source,path,expire,downloads,password_hash,"
                             "user_downloads,share_settings,version", "hash"):
            key, owner_value, source, path, expires, downloads, password, user_downloads, raw, version = row
            require(share_key(key) and integer(expires) and integer(downloads) and integer(version),
                    "invalid legacy share record")
            require(canonical_path(path), "unsupported legacy share path")
            active = key not in disabled and (expires == 0 or expires > self.now)
            mapped = self.source(source, active=active)
            settings = self.share_settings(raw, mapped, password, active)
            if user_downloads is not None:
                reason = "invalid legacy share download counters"
                user_downloads = utf8_text(user_downloads, reason)
                if user_downloads:
                    json_value(user_downloads, reason)
            if active:
                require(password in (None, "") or isinstance(password, str) and BCRYPT.fullmatch(password),
                        "unsupported active legacy share password")
            self.new.execute(
                "INSERT INTO shares(hash,user_id,source,path,expire,downloads,password_hash,"
                "user_downloads,share_settings,version) VALUES(?,?,?,?,?,?,?,?,?,?)",
                (key, self.owner(owner_value), mapped, path, expires, downloads, password,
                 user_downloads, json_text(settings), version))
            migrated += 1
            overlap += key in disabled
        self.record("shares", migrated)
        self.counts["shares_with_disabled_marker"] = overlap

    def share_settings(self, raw, mapped, password, active):
        reason = "unsupported legacy share settings"
        config = json_value(utf8_text(raw, reason), reason)
        require(isinstance(config, dict), reason)
        if not active:
            return config
        booleans = {"disableDownload", "disableFileViewer", "allowUpload", "allowCreate",
                    "hasPassword", "mcpManaged", "disableLoginOption", "disableSidebar"}
        quantities = {"maxDownloads", "maxUploadSize"}
        known = booleans | quantities | {"source", "title", "description", "shareType", "sidebarLinks"}
        require(all(key in known or value in (None, False, "", [], {}) for key, value in config.items()),
                reason)
        for key in booleans & config.keys():
            require(type(config[key]) is bool, reason)
        for key in quantities & config.keys():
            require(integer(config[key]), reason)
        for key in {"title", "description"} & config.keys():
            require(isinstance(config[key], str), reason)
        if "source" in config:
            require(self.source(config["source"], active=True) == mapped, reason)
            config["source"] = mapped
        require(config.get("shareType", "") in ("", "normal", "upload")
                and config.get("hasPassword", bool(password)) == bool(password)
                and not config.get("disableLoginOption") and not config.get("disableSidebar")
                and not config.get("sidebarLinks"), reason)
        if config.get("allowCreate"):
            require(config.get("allowUpload", True), reason)
            config["allowUpload"] = True
        return config

    def clients(self):
        clients = {}
        for row in self.rows("finder_mcp_oauth_clients",
                             "id,name,redirect_uris,refresh,created_at,expires_at", "id"):
            client, name, raw, refresh, created, expires = row
            require(text(client) and text(name) and refresh in (0, 1)
                    and integer(created) and integer(expires) and expires >= created,
                    "invalid legacy OAuth client")
            redirects = json_value(raw, "invalid legacy OAuth redirects")
            require(isinstance(redirects, list) and 1 <= len(redirects) <= 5,
                    "invalid legacy OAuth redirects")
            if expires > self.now:
                require(opaque(client, "fmoc_", 24) and all(map(valid_redirect, redirects)),
                        "unsupported active legacy OAuth client format")
                require(LEGACY_CODES in self.new_tables, "legacy OAuth runtime compatibility is unavailable")
            # The legacy table stores the precise expiry, while P4 computes it
            # from registration or approval. Preserve the boundary to the second.
            approved = None if expires - created == CLIENT_UNAPPROVED_LIFE else expires - CLIENT_APPROVED_LIFE
            self.new.execute("INSERT INTO mcp_oauth_clients(id,name,redirects,can_refresh,created_at,approved_at)"
                             " VALUES(?,?,?,?,?,?)", (client, name, json_text(redirects), refresh, created, approved))
            clients[client] = (name, redirects, refresh)
        self.record("finder_mcp_oauth_clients", len(clients))
        return clients

    def credential(self, digest, grant, kind, expires, rotated=None):
        require(hex_digest(digest) and integer(expires), "unsupported legacy MCP credential digest")
        self.new.execute("INSERT INTO mcp_credentials(digest,grant_id,kind,expires_at,rotated_at)"
                         " VALUES(?,?,?,?,?)", (digest, grant, kind, expires, rotated))

    def pats(self):
        count = 0
        for row in self.rows("finder_mcp_local_pat",
                             "id,owner,name,resource_url,scopes,token_hash,created_at,expires_at", "id"):
            grant, owner, name, audience, scope, token_hash, created, expires = row
            require(uuid_text(grant) and text(name) and integer(created) and integer(expires)
                    and expires >= created and isinstance(token_hash, bytes) and len(token_hash) == 32,
                    "unsupported legacy MCP PAT format")
            self.check_audience(audience, expires > self.now)
            self.new.execute("INSERT INTO mcp_grants(id,user_id,name,audience,scopes,created_at,expires_at)"
                             " VALUES(?,?,?,?,?,?,?)",
                             (grant, self.owner(owner), name, audience, normalized_scope(scope), created, expires))
            self.credential(token_hash.hex(), grant, "pat", expires)
            count += 1
        self.record("finder_mcp_local_pat", count)

    def grants(self, clients):
        grants = {}
        for row in self.rows("finder_mcp_oauth_grants",
                             "id,user_id,client_id,resource,scopes,created_at,expires_at,"
                             "access_hash,access_expires_at,generation", "id"):
            grant, owner_value, client, audience, scope, created, expires, digest, access_expires, generation = row
            require(client in clients and integer(created) and integer(expires) and expires >= created
                    and integer(access_expires, minimum=created) and access_expires <= expires
                    and integer(generation, minimum=1) and opaque(grant, "fmog_", 24),
                    "unsupported legacy OAuth grant")
            owner = self.owner(owner_value)
            self.check_audience(audience, expires > self.now)
            if expires > self.now:
                require(LEGACY_CODES in self.new_tables, "legacy OAuth runtime compatibility is unavailable")
                require(opaque(client, "fmoc_", 24) and all(map(valid_redirect, clients[client][1])),
                        "unsupported active legacy OAuth client format")
            self.new.execute("INSERT INTO mcp_grants(id,user_id,client_id,name,audience,scopes,created_at,expires_at)"
                             " VALUES(?,?,?,?,?,?,?,?)",
                             (grant, owner, client, clients[client][0], audience,
                              normalized_scope(scope), created, expires))
            self.credential(digest, grant, "access", access_expires)
            grants[grant] = (owner, client, audience, expires, created)
        self.record("finder_mcp_oauth_grants", len(grants))
        return grants

    def refreshes(self, clients, grants):
        available = set()
        count = 0
        for digest, grant, used in self.rows("finder_mcp_oauth_refreshes", "refresh_hash,grant_id,used", "refresh_hash"):
            require(grant in grants and used in (0, 1), "unmapped legacy OAuth refresh")
            _, client, _, expires, created = grants[grant]
            require(clients[client][2] and (used or grant not in available),
                    "inconsistent legacy OAuth refresh rotation")
            if not used:
                available.add(grant)
            self.credential(digest, grant, "refresh", expires, created if used else None)
            count += 1
        require(all(expires <= self.now or not clients[client][2] or grant in available
                    for grant, (_, client, _, expires, _) in grants.items()),
                "missing current legacy OAuth refresh")
        self.record("finder_mcp_oauth_refreshes", count)

    def authorize_artifacts(self, clients, grants):
        migrated = retired = 0
        for row in self.rows("finder_mcp_oauth_codes",
                             "code_hash,user_id,client_id,redirect_uri,resource,challenge,scopes,"
                             "expires_at,redeemed_grant_id", "code_hash"):
            digest, owner_value, client, redirect, audience, challenge, scope, expires, redeemed = row
            require(integer(expires), "invalid legacy OAuth code expiry")
            if expires <= self.now or redeemed and redeemed not in grants:
                # A consumed code without its grant can only fail.
                retired += 1
                continue
            owner = self.owner(owner_value)
            self.check_audience(audience, True)
            require(LEGACY_CODES in self.new_tables, "legacy OAuth runtime compatibility is unavailable")
            require(hex_digest(digest) and client in clients and redirect in clients[client][1]
                    and opaque(challenge, "", 32), "unsupported active legacy OAuth code")
            if redeemed:
                require(grants[redeemed][:3] == (owner, client, audience),
                        "inconsistent legacy OAuth code grant binding")
                self.new.execute(
                    "INSERT INTO mcp_legacy_oauth_code_replays(digest,grant_id,client_id,redirect_uri,"
                    "audience,challenge,expires_at) VALUES(?,?,?,?,?,?,?)",
                    (digest, redeemed, client, redirect, audience, challenge, expires))
            else:
                self.new.execute("INSERT INTO mcp_oauth_codes(digest,user_id,client_id,redirect_uri,"
                                 "audience,scopes,challenge,expires_at) VALUES(?,?,?,?,?,?,?,?)",
                                 (digest, owner, client, redirect, audience,
                                  normalized_scope(scope), challenge, expires))
            migrated += 1
        self.record("finder_mcp_oauth_codes", migrated, retired)
        self.record("finder_mcp_oauth_consents", retired=self.count("finder_mcp_oauth_consents"))

    def requests(self):
        count = orphaned = 0
        for owner_value, request_id, tool, binding, digest, result, job, timestamp in self.rows(
            "finder_mcp_requests", "owner,request_id,tool,binding,digest,result,job_id,updated",
            "owner,request_id"
        ):
            owner = self.historical_owner(owner_value)
            if owner is None:
                orphaned += 1
                continue
            require(LEGACY_REQUESTS in self.new_tables, "legacy MCP replay protection is unavailable")
            require(uuid_text(request_id) and text(tool) and text(binding) and text(digest)
                    and (result is None or type(result) is bytes and len(result) > 28)
                    and isinstance(job, str) and integer(timestamp),
                    "unsupported legacy MCP request record")
            self.new.execute("INSERT INTO finder_mcp_legacy_requests(owner,request_id) VALUES(?,?)",
                             (owner, request_id))
            count += 1
        self.record("finder_mcp_requests", count, orphaned)
        self.counts["finder_mcp_requests_orphaned_archive"] = orphaned

    def audit(self):
        count = orphaned = 0
        for entry, owner_value, client, tool, request, job, at, outcome in self.rows(
            "finder_mcp_audit", "id,owner,client_id,tool,request_id,job_id,at,outcome", "id"
        ):
            owner = self.historical_owner(owner_value)
            if owner is None:
                orphaned += 1
                continue
            require(integer(entry, minimum=1) and integer(at) and text(tool) and text(outcome)
                    and all(isinstance(value, str) for value in (client, request, job)),
                    "unsupported legacy MCP audit record")
            self.new.execute("INSERT INTO finder_mcp_audit(id,owner,grant_id,request_id,tool,job_id,created_at,outcome)"
                             " VALUES(?,?,?,?,?,?,?,?)",
                             (entry, owner, client, request, tool, job or None, at, outcome))
            count += 1
        self.record("finder_mcp_audit", count, orphaned)
        self.counts["finder_mcp_audit_orphaned_archive"] = orphaned

    def count(self, table):
        if table not in self.old_tables:
            return 0
        return self.old.execute(f"SELECT count(*) FROM main.{table}").fetchone()[0]

    def short_lived_receipts(self):
        receipts = 0
        for (expires,) in self.rows("finder_share_upload_receipts", "expires", "id"):
            require(integer(expires), "invalid legacy upload receipt expiry")
            require(expires <= self.now, "unexpired legacy public upload receipts must drain")
            receipts += 1
        self.record("finder_share_upload_receipts", retired=receipts)
        confirmations = self.count("finder_mcp_purge_confirmation")
        self.record("finder_mcp_purge_confirmation", retired=confirmations)
        references = 0
        for job, owner in self.rows("finder_mcp_job_auth", "job,owner", "job"):
            self.owner(owner)
            state = self.old.execute("SELECT state,owner FROM main.finder_copies WHERE id=?", (job,)).fetchone()
            require(state is not None and canonical_owner(state["owner"]) == canonical_owner(owner)
                    and state["state"] in ("completed", "failed", "canceled", "cancelled"),
                    "unsettled legacy MCP job authority")
            references += 1
        self.record("finder_mcp_job_auth", retired=references)


def migrate(old, new, ctx):
    """Return fixed, nonnegative counters, or fail with a safe ValueError."""
    try:
        job = Import(old, new, ctx)
        job.shares()
        clients = job.clients()
        job.pats()
        grants = job.grants(clients)
        job.refreshes(clients, grants)
        job.authorize_artifacts(clients, grants)
        job.requests()
        job.audit()
        job.short_lived_receipts()
        return job.counts
    except (sqlite3.Error, UnicodeError, OverflowError, RecursionError):
        raise ValueError("legacy share or MCP storage conversion failed") from None
