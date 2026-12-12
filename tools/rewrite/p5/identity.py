"""Offline Build 17 identity and policy import.

The caller supplies a pinned Unix-second snapshot_time, the legacy source/auth
configuration (source_config), source_map aliases, and source_paths keyed
by candidate source name. An explicit targets list can also carry candidate
read-only flags. Alias values are candidate source names.
For encrypted TOTP, verify_totp must authenticate the stored nonce/ciphertext
with the effective candidate keys and confirm a valid seed, returning True.
The caller owns the database transaction and all output publication.
"""

import base64
import binascii
import hashlib
import json
import re
import sqlite3
import struct
import unicodedata
from urllib.parse import urlsplit


MAX_OWNER = (1 << 64) - 1
MAX_SQL_INT = (1 << 63) - 1
SESSION_GRACE = 120
RIGHTS = ("view", "download", "create", "modify", "delete")
ALL = (1 << len(RIGHTS)) - 1
SHA256 = re.compile(r"[a-f0-9]{64}")
BCRYPT = re.compile(r"\$2[aby]\$(?:0[4-9]|[12][0-9]|3[01])\$[./A-Za-z0-9]{53}")
STANDARD_BASE64 = re.compile(r"(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?")
DEFAULT_TOOLS = {
    "activityViewer", "advancedSearch", "duplicateFinder", "fileWatcher",
    "materialIconPicker", "sizeViewer",
}
COUNTERS = (
    "signing_keys", "users", "scope_rows", "groups", "group_members",
    "acl_rows", "acl_deny_all", "source_defaults", "avatars",
    "native_credentials", "platform_credentials", "totp_plaintext",
    "totp_encrypted", "auth_methods_inactive", "revocations",
    "tokens_revoked", "tokens_expired", "sessions_active", "sessions_grace",
    "settings_rows", "acl_paths",
)


def _object(value, reason):
    if not isinstance(value, dict):
        raise ValueError(reason)
    return value


def _optional_object(value, reason):
    return {} if value is None else _object(value, reason)


def _pairs(pairs):
    value = {}
    for key, item in pairs:
        if key in value:
            raise ValueError("duplicate identity JSON field")
        value[key] = item
    return value


def _json(value, reason):
    def reject_constant(_):
        raise ValueError(reason)

    try:
        if isinstance(value, bytes):
            value = value.decode("utf-8")
        return json.loads(value, object_pairs_hook=_pairs, parse_constant=reject_constant)
    except (ValueError, TypeError, RecursionError):
        raise ValueError(reason) from None


def _dump(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False)


def _flag(value, reason):
    if value is None:
        return False
    if type(value) is not bool:
        raise ValueError(reason)
    return value


def _bit(value, reason):
    if type(value) is not int or value not in (0, 1):
        raise ValueError(reason)
    return value


def _text(value, reason, *, empty=False):
    if not isinstance(value, str) or "\x00" in value or (not empty and not value):
        raise ValueError(reason)
    return value


def canonical_owner(value):
    """Normalize full decimal uint64 without passing through SQLite numbers."""
    if type(value) is int:
        number = value
    elif isinstance(value, str) and re.fullmatch(r"[0-9]{1,20}", value):
        number = int(value)
    else:
        raise ValueError("invalid identity owner")
    if not 0 <= number <= MAX_OWNER:
        raise ValueError("invalid identity owner")
    return str(number)


def _existing_owner(value, owners):
    owner = canonical_owner(value)
    if owner not in owners:
        raise ValueError("unmapped identity owner")
    return owner


def _path(value, reason):
    value = _text(value, reason)
    if value == "/":
        return value
    if "\\" in value or not value.startswith("/") or any(
        part in ("", ".", "..") for part in value[1:].split("/")
    ):
        raise ValueError(reason)
    return value


def _scope_path(value):
    # Build 17 treats an empty configured scope as its source root.
    return _path("/" if value == "" else value, "invalid account scope path")


def _rights(value):
    value = _object(value, "invalid account scope permissions")
    if value.keys() - {*RIGHTS, "configured"}:
        raise ValueError("unsupported account scope permissions")
    mask = sum(1 << i for i, key in enumerate(RIGHTS)
               if _flag(value.get(key), "invalid account scope permission"))
    return mask, _flag(value.get("configured"), "invalid account scope configuration")


def _source_configuration(ctx, settings):
    config = _object(ctx.get("source_config", {}), "invalid legacy source configuration")
    server = _object(config.get("server", {}), "invalid legacy source configuration")
    raw_sources = server.get("sources", config.get("sources"))
    if not isinstance(raw_sources, list):
        raise ValueError("legacy identity sources missing")
    source_map = _object(ctx.get("source_map", {}), "invalid identity source mapping")
    paths = _object(ctx.get("source_paths", {}), "invalid candidate identity sources")
    targets = ctx.get("targets")
    if targets is not None and not isinstance(targets, list):
        raise ValueError("invalid candidate identity sources")
    target_by_name = {}
    for raw in targets or ():
        raw = _object(raw, "invalid candidate identity source")
        name = _text(raw.get("name"), "invalid candidate identity source")
        files = _path(raw.get("files"), "invalid candidate source root")
        if name in target_by_name:
            raise ValueError("duplicate candidate identity source")
        target_by_name[name] = (files, _flag(raw.get("readOnly"), "invalid candidate read-only state"))

    defaults = _object(settings.get("sourceAccessDefaults", {}), "invalid source permission defaults")
    if any(value is not None for value in
           _optional_object(defaults.get("enforcedPermissions"), "invalid enforced source permissions").values()):
        raise ValueError("unsupported enforced source permissions")
    aliases, policies = {}, {}
    for raw in raw_sources:
        raw = _object(raw, "invalid legacy identity source")
        name = _text(raw.get("name"), "invalid legacy identity source")
        root = _path(raw.get("path"), "invalid legacy source root")
        options = _optional_object(raw.get("config"), "invalid legacy source options")
        mapped = {source_map[alias] for alias in (name, root) if alias in source_map}
        if len(mapped) > 1:
            raise ValueError("conflicting identity source mapping")
        target = _text(next(iter(mapped), name), "invalid identity source mapping")
        if _flag(options.get("disabled"), "invalid legacy disabled state"):
            if targets is None or target in target_by_name:
                raise ValueError("unmapped disabled identity source")
            continue
        if _flag(options.get("private"), "invalid legacy source restriction"):
            raise ValueError("unsupported legacy source restriction")
        if options.get("rules"):
            raise ValueError("unsupported legacy source visibility rules")
        readonly = _flag(options.get("readOnly"), "invalid legacy read-only state")
        files, target_readonly = target_by_name.get(target, (paths.get(target, root), readonly))
        files = _path(files, "unmapped candidate source root")
        if targets is not None and target not in target_by_name:
            raise ValueError("unmapped identity source")
        if readonly and not target_readonly:
            raise ValueError("candidate source would expand write permissions")
        if target in policies:
            raise ValueError("ambiguous identity source mapping")
        def install_alias(alias):
            if alias in aliases and aliases[alias] != target:
                raise ValueError("ambiguous identity source alias")
            aliases[alias] = target

        for alias in (name, root, target, files):
            install_alias(alias)
        for alias, destination in source_map.items():
            if destination == target:
                install_alias(_text(alias, "invalid identity source alias"))
        default_rights = options.get("defaultPermissions", defaults.get("defaultPermissions"))
        default_mask = None if default_rights is None else _rights(default_rights)[0]
        policies[target] = (
            files, _flag(options.get("denyByDefault"), "invalid source default ACL"),
            default_mask,
        )
    if (targets is not None and target_by_name.keys() != policies.keys()
            or paths and paths.keys() != policies.keys()):
        raise ValueError("unmapped candidate identity source")
    if any(not isinstance(value, str) or value not in policies for value in source_map.values()):
        raise ValueError("unmapped identity source alias")
    return aliases, policies, _optional_object(config.get("auth"), "invalid legacy auth configuration")


def _check_setting_policy(name, value):
    if name == "shareDefaults.enforced.default":
        if _optional_object(value, "invalid legacy enforced share defaults"):
            raise ValueError("unsupported legacy enforced share defaults")
    if name == "toolAccessDefaults":
        reason = "unsupported legacy tool access policy"
        policy = _object(value, reason)
        items = policy.get("items")
        if policy.keys() != {"items"} or not isinstance(items, list):
            raise ValueError(reason)
        tools = set()
        for item in items:
            item = _object(item, reason)
            tool = _text(item.get("toolId"), reason)
            if (item.keys() != {"toolId", "enabled", "enforced"} or tool in tools
                    or tool not in DEFAULT_TOOLS
                    or item["enabled"] is not True or item["enforced"] is not False):
                raise ValueError(reason)
            tools.add(tool)
        if tools != DEFAULT_TOOLS:
            raise ValueError(reason)


def _settings(old, new, ctx, counts):
    handled = {
        "auth.signingKey", "sourceAccessDefaults", "userDefaults.enforced.default",
        "access_rules_lowercase_migrated",
    }
    retained = {
        *handled, "auth.signingKeyDigest", "shareDefaults.default",
        "shareDefaults.enforced.default", "sidebarLinkDefaults", "toolAccessDefaults",
        "userDefaults.default",
    }
    settings = {}
    for row in old.execute("SELECT key,value FROM settings ORDER BY key"):
        name = _text(row["key"], "invalid legacy setting key")
        value = row["value"]
        if isinstance(value, bytes):
            try:
                value = value.decode("utf-8")
            except UnicodeError:
                raise ValueError("invalid legacy identity setting encoding") from None
        if name in handled:
            if name in settings:
                raise ValueError("duplicate identity setting")
            settings[name] = _json(value, "invalid legacy identity setting")
        elif name not in retained:
            raise ValueError("unsupported legacy identity setting")
        if name not in ("auth.signingKey", "auth.signingKeyDigest"):
            parsed = settings[name] if name in settings else _json(value, "invalid legacy identity setting")
            _check_setting_policy(name, parsed)
            new.execute("INSERT INTO settings(key,value) VALUES (?,?)", (name, value))
        counts["settings_rows"] += 1
    key_text = settings.get("auth.signingKey")
    if not isinstance(key_text, str) or not key_text:
        raise ValueError("missing or invalid legacy signing key")
    try:
        key = _b64(key_text)
    except ValueError:
        key = key_text.encode("utf-8")
    if not key:
        raise ValueError("missing or invalid legacy signing key")
    persisted = hashlib.sha256(key).hexdigest()
    prior_check = old.execute("SELECT value FROM settings WHERE key='auth.signingKeyDigest'").fetchone()
    if prior_check is not None and prior_check[0] not in (persisted, persisted.encode("ascii")):
        raise ValueError("legacy signing key integrity mismatch")
    new.executemany("INSERT INTO settings(key,value) VALUES (?,?)",
                    (("auth.signingKey", _dump(key_text)), ("auth.signingKeyDigest", persisted)))
    aliases, policies, auth = _source_configuration(ctx, settings)
    if auth.get("key") and ctx.get("effective_signing_key") != key:
        raise ValueError("unverified configured signing key")
    enforced = _optional_object(settings.get("userDefaults.enforced.default"), "invalid enforced account preferences")
    enforced_account = _optional_object(enforced.get("account"), "invalid enforced account preferences")
    if any(value not in (None, {}) for value in enforced_account.values()):
        raise ValueError("unsupported enforced account preferences")
    return key, aliases, policies, auth


def _auth_methods(old, new, auth, counts):
    reason = "unsupported active authentication method"
    methods = _optional_object(auth.get("methods"), "invalid legacy auth methods")
    for name, config in methods.items():
        if name == "password":
            continue
        if isinstance(config, dict):
            active = _flag(config.get("enabled"), "invalid legacy auth method state")
        else:
            active = _flag(config, "invalid legacy auth method state")
        if active:
            raise ValueError(reason)
    password = _optional_object(methods.get("password"), "invalid legacy password configuration")
    if ("enabled" in password and not _flag(password["enabled"], reason)) or (
        password.get("recaptcha") or _flag(password.get("signup"), reason)
    ):
        raise ValueError(reason)
    inactive = {}
    for row in old.execute("SELECT type,config FROM auth_methods ORDER BY type"):
        name = _text(row["type"], "invalid legacy auth method")
        config = _json(row["config"], "invalid legacy auth method configuration")
        if name == "password" or config not in (None, False, {}) and (
            not isinstance(config, dict) or config.get("enabled") is not False
        ):
            raise ValueError(reason)
        inactive[name] = config
        counts["auth_methods_inactive"] += 1
    if inactive:
        new.execute("INSERT INTO settings(key,value) VALUES (?,?)", ("auth.legacyInactiveMethods", _dump(inactive)))
    return _flag(password.get("enforcedOtp"), "invalid legacy OTP enforcement")


def _b64(value, *, strict=False):
    encoded = value.replace("\r", "").replace("\n", "")
    if STANDARD_BASE64.fullmatch(encoded) is None:
        raise ValueError("invalid identity base64")
    try:
        result = base64.b64decode(encoded, validate=True)
    except (ValueError, binascii.Error):
        raise ValueError("invalid identity base64") from None
    if strict and base64.b64encode(result).decode("ascii") != encoded:
        raise ValueError("invalid identity base64")
    return result


def _base32_seed(value):
    seed = value.strip().upper().rstrip("=")
    try:
        return bool(base64.b32decode(seed + "=" * (-len(seed) % 8)))
    except (ValueError, binascii.Error):
        return False


def _totp(data, owner, key, ctx, counts):
    reason = "invalid stored TOTP fields"
    # Older snapshots can encode absent strings as JSON null. The target
    # reader distinguishes absent fields from typed fields.
    secret, nonce = data.pop("totpSecret", None), data.pop("totpNonce", None)
    secret = _text("" if secret is None else secret, reason, empty=True)
    nonce = _text("" if nonce is None else nonce, reason, empty=True)
    enabled = data.get("otpEnabled")
    _flag(enabled, reason)
    if not secret:
        if nonce or enabled:
            raise ValueError(reason)
        return
    if enabled is False:
        raise ValueError("unsupported pending legacy TOTP enrollment")
    if nonce:
        nonce_bytes, ciphertext = _b64(nonce, strict=True), _b64(secret, strict=True)
        if len(nonce_bytes) != 12 or len(ciphertext) <= 16:
            raise ValueError(reason)
        verify = ctx.get("verify_totp")
        try:
            verified = callable(verify) and verify(owner, nonce_bytes, ciphertext, key) is True
        except Exception:
            verified = False
        if not verified:
            raise ValueError("encrypted TOTP key or seed not verified")
        data["totpNonce"] = nonce
        counts["totp_encrypted"] += 1
    else:
        if not _base32_seed(secret):
            raise ValueError(reason)
        counts["totp_plaintext"] += 1
    data["totpSecret"] = secret


def _source(value, aliases):
    if not isinstance(value, str) or value not in aliases:
        raise ValueError("unmapped identity source")
    return aliases[value]


def _map_scopes(new, data, owner, admin, aliases, policies, counts):
    reason = "invalid account scopes"
    scopes = data.get("backendScopes")
    if scopes is None:
        scopes = []
    if not isinstance(scopes, list) or data.get("scopes"):
        raise ValueError(reason)
    source_permissions = _optional_object(data.get("backendSourcePermissions"), reason)
    permissions = {}
    for alias, value in source_permissions.items():
        source = _source(alias, aliases)
        if source in permissions:
            raise ValueError("duplicate legacy account source permissions")
        permissions[source] = _rights(value)
    seen = set()
    for scope in scopes:
        scope = _object(scope, reason)
        source = _source(scope.get("path"), aliases)
        target, _, default_mask = policies[source]
        if source in seen:
            raise ValueError("multiple account scopes for one source")
        seen.add(source)
        path = _scope_path(scope.get("scope"))
        quota = _optional_object(scope.get("quota"), "invalid account scope quota")
        limit = quota.get("limitBytes")
        if limit is not None and (type(limit) is not int or limit != 0):
            raise ValueError("unsupported active account scope quota")
        raw_rights = scope.get("permissions")
        if raw_rights is None:
            if source not in permissions and default_mask is None:
                raise ValueError("unresolved legacy account scope permissions")
            mask, configured = permissions.get(source, (default_mask, False))
        else:
            mask, configured = _rights(raw_rights)
            if source in permissions and permissions[source] != (mask, configured):
                raise ValueError("conflicting legacy account scope permissions")
        if admin and (path != "/" or mask != ALL):
            raise ValueError("unsupported restricted administrator scope")
        scope["path"], scope["scope"] = target, path
        scope["permissions"] = {key: bool(mask & (1 << i)) for i, key in enumerate(RIGHTS)}
        if configured:
            scope["permissions"]["configured"] = True
        new.execute(
            "INSERT INTO path_acls(source,path,user_id,rights,is_scope) VALUES(?,?,?,?,1)",
            (source, path, owner, mask),
        )
        counts["scope_rows"] += 1
    if permissions.keys() - seen:
        raise ValueError("unmapped legacy account source permissions")
    if admin and policies.keys() - seen:
        raise ValueError("unmapped administrator source scope")


def _users(old, new, key, aliases, policies, totp_required, ctx, counts):
    reason = "invalid legacy account preferences"
    owners, by_name = set(), {}
    for row in old.execute("SELECT * FROM users ORDER BY user_id"):
        owner = canonical_owner(row["user_id"])
        username = _text(row["username"], "invalid legacy username")
        if (username == "self" or len(username.encode("utf-8")) > 128 or username.strip() != username
                or any(unicodedata.category(char) == "Cc" for char in username)):
            raise ValueError("invalid legacy username")
        if owner in owners or username in by_name:
            raise ValueError("duplicate identity account")
        data = _object(_json(row["user_data"], "invalid legacy account JSON"), reason)
        password = data.pop("password", None)
        if not isinstance(password, str) or BCRYPT.fullmatch(password) is None:
            raise ValueError("unsupported legacy password hash")
        if data.get("loginMethod") not in (None, "", "password"):
            raise ValueError("unsupported account authentication method")
        if data.get("tokens"):
            raise ValueError("unsupported legacy named API tokens")
        profile = _optional_object(data.get("profile"), reason)
        account = _optional_object(profile.get("account"), reason)
        listing = _optional_object(profile.get("listing"), reason)
        permissions = _optional_object(account.get("permissions"), reason)
        for flag in ("api", "admin", "share", "realtime"):
            _flag(permissions.get(flag), reason)
        for col in ("perm_api", "perm_admin", "perm_realtime"):
            _bit(row[col], "invalid legacy account permission")
        admin = row["perm_admin"]
        if not admin and permissions.get("admin") is True:
            raise ValueError("conflicting legacy administrator permission")
        if data.get("share") is not None and _flag(data["share"], reason) != (bool(admin) or bool(permissions.get("share"))):
            raise ValueError("conflicting legacy share permission")
        if _flag(account.get("lockPassword"), reason):
            raise ValueError("unsupported locked legacy password")
        show_hidden = _flag(listing.get("showHidden"), reason)
        change_required = _flag(account.get("requirePasswordChange"), reason)
        _totp(data, owner, key, ctx, counts)
        version = data.get("authVersion", 1)
        if type(version) is not int or not 1 <= version <= MAX_SQL_INT:
            raise ValueError("invalid legacy authentication generation")
        new.execute(
            """INSERT INTO users(id,username,password_hash,admin,show_hidden,change_required,
                                 require_totp,auth_version,user_data) VALUES (?,?,?,?,?,?,?,?,?)""",
            (owner, username, password, admin, show_hidden, change_required, totp_required, version, _dump(data)),
        )
        _map_scopes(new, data, owner, admin, aliases, policies, counts)
        new.execute("UPDATE users SET user_data=? WHERE id=?", (_dump(data), owner))
        owners.add(owner)
        by_name[username] = owner
        counts["users"] += 1
    if not owners:
        raise ValueError("legacy identity has no accounts")
    return owners, by_name


def _digest(value):
    if not isinstance(value, str) or SHA256.fullmatch(value) is None:
        raise ValueError("unsupported legacy session digest")
    return value


def _sessions(old, new, owners, as_of, counts):
    revoked = {}
    for row in old.execute("SELECT token_hash,revoked_at FROM revoked_tokens ORDER BY token_hash"):
        token = _digest(row["token_hash"])
        timestamp = row["revoked_at"]
        if type(timestamp) is not int or timestamp < 0 or timestamp > as_of:
            raise ValueError("invalid legacy token revocation time")
        if token in revoked:
            raise ValueError("duplicate legacy token revocation")
        revoked[token] = timestamp
    if revoked:
        # The runtime only accepts allowlisted digests. Preserve revocation
        # evidence in the private database as well as excluding matching rows.
        new.execute("INSERT INTO settings(key,value) VALUES (?,?)",
                    ("auth.legacyRevocations", _dump(revoked)))
    counts["revocations"] = len(revoked)
    for row in old.execute("SELECT * FROM hashed_tokens ORDER BY token_hash"):
        session = _bit(row["is_session"], "invalid legacy token kind")
        expires = row["expires_at"]
        if type(expires) is not int or expires < 0:
            raise ValueError("invalid legacy session expiry")
        token = _digest(row["token_hash"])
        if token in revoked:
            counts["tokens_revoked"] += 1
            continue
        if (session or expires != 0) and expires <= as_of - (SESSION_GRACE if session else 0):
            counts["tokens_expired"] += 1
            continue
        if not session:
            raise ValueError("unsupported active legacy API token")
        owner = _existing_owner(row["user_id"], owners)
        new.execute(
            "INSERT INTO sessions(digest,user_id,audience,expires_at,legacy) VALUES(?,?,'',?,1)",
            (token, owner, expires),
        )
        counts["sessions_active" if expires > as_of else "sessions_grace"] += 1


def _subject_name(name):
    return _text(name, "invalid legacy ACL subject").lower()


def _subjects(values, kind):
    if values is None:
        return []
    if kind == "members":
        if not isinstance(values, list):
            raise ValueError("invalid legacy group membership")
        return [_subject_name(name) for name in values]
    values = _object(values, "invalid legacy ACL subjects")
    if any(value != {} for value in values.values()):
        raise ValueError("unsupported legacy ACL subject payload")
    return [_subject_name(name) for name in values]


def _access(old, new, aliases, policies, by_name, counts):
    users = {}
    for name, owner in by_name.items():
        key = _subject_name(name)
        if key in users:
            raise ValueError("ambiguous legacy ACL user")
        users[key] = owner
    groups = {}
    for row in old.execute("SELECT id,name,members FROM groups ORDER BY id"):
        group, name = row["id"], _text(row["name"], "invalid legacy group name")
        canonical = _subject_name(name)
        if type(group) is not int or canonical in groups:
            raise ValueError("invalid or duplicate legacy group")
        groups[canonical] = group
        new.execute("INSERT INTO groups(id,name) VALUES(?,?)", (group, name))
        counts["groups"] += 1
        members = _subjects(_json(row["members"], "invalid legacy group membership"), "members")
        for member in sorted(set(members)):
            if member not in users:
                raise ValueError("unmapped legacy group member")
            new.execute("INSERT INTO group_members(group_id,user_id) VALUES(?,?)", (group, users[member]))
            counts["group_members"] += 1

    for source, (_, deny_by_default, _) in sorted(policies.items()):
        if deny_by_default:
            new.execute("INSERT INTO source_acl_settings(source,deny_by_default) VALUES(?,1)", (source,))
            counts["source_defaults"] += 1
    paths = set()
    rules = []
    for row in old.execute("SELECT * FROM access_rules ORDER BY id"):
        source = _source(row["source"], aliases)
        raw_path = _text(row["path"], "invalid legacy ACL path")
        # Build 17 persists directory ACL keys with one trailing separator.
        path = _path(raw_path.removesuffix("/") if raw_path != "/" else raw_path,
                     "invalid legacy ACL path")
        if (source, path) in paths:
            raise ValueError("duplicate legacy ACL path")
        paths.add((source, path))
        counts["acl_paths"] += 1
        reason = "unsupported legacy ACL rule"
        doc = _object(_json(row["rule_data"], reason), reason)
        if doc.keys() - {"Allow", "Deny", "denyAll"}:
            raise ValueError(reason)
        deny_all = _flag(doc.get("denyAll"), reason)
        entries = {}
        for action in ("Allow", "Deny"):
            bucket = _optional_object(doc.get(action), reason)
            if bucket.keys() - {"Users", "Groups"}:
                raise ValueError(reason)
            entries[action] = [
                (group, name)
                for group, kind in ((False, "Users"), (True, "Groups"))
                for name in sorted(_subjects(bucket.get(kind), kind))
            ]
        if path != "/" and (deny_all or entries["Deny"] or policies[source][1]):
            # Build 17 folds directory ACL keys and resolves explicit child
            # allows before parent denies. Current candidate rules use exact
            # path spelling and inherited denies. Copying this policy could
            # grant access to a mixed-case spelling of a protected directory.
            raise ValueError("unsupported legacy descendant ACL semantics")
        rules.append((source, path, deny_all, entries))

    roots_with_deny = {source for source, path, deny_all, entries in rules
                       if path == "/" and (deny_all or entries["Deny"])}
    if any(source in roots_with_deny and path != "/" and entries["Allow"]
           for source, path, _, entries in rules):
        raise ValueError("unsupported legacy ACL inheritance")
    for source, path, deny_all, entries in rules:
        if deny_all:
            new.execute("INSERT INTO path_acl_policies(source,path,deny_all) VALUES(?,?,1)", (source, path))
            counts["acl_deny_all"] += 1
        seen = set()
        for action, deny in (("Allow", 0), ("Deny", 1)):
            for group, name in entries[action]:
                directory = groups if group else users
                if name not in directory or (group, name) in seen:
                    raise ValueError("unmapped or conflicting legacy ACL subject")
                seen.add((group, name))
                subject = directory[name]
                new.execute(
                    """INSERT INTO path_acls(source,path,user_id,group_id,rights,deny)
                       VALUES(?,?,?,?,?,?)""",
                    (source, path, None if group else subject, subject if group else None, ALL, deny),
                )
                counts["acl_rows"] += 1


def _credential(row):
    reason = "invalid stored identity credential"
    scope = _text(row["scope"], reason)
    cred_id = _text(row["credential_id"], reason)
    record = row["record"]
    if not isinstance(record, bytes):
        raise ValueError(reason)
    if scope == "native":
        if (len(record) != 65 or record[0] != 4
                or _raw_url(hashlib.sha256(record).digest()) != cred_id):
            raise ValueError(reason)
        # P-256 coordinates must describe a point that Go can unmarshal.
        p = 0xFFFFFFFF00000001000000000000000000000000FFFFFFFFFFFFFFFFFFFFFFFF
        b = 0x5AC635D8AA3A93E7B3EBBD55769886BC651D06B0CC53B0F63BCE3C3E27D2604B
        x, y = int.from_bytes(record[1:33], "big"), int.from_bytes(record[33:], "big")
        if x >= p or y >= p or (y*y - x*x*x + 3*x - b) % p:
            raise ValueError(reason)
        return scope, cred_id, record, "native_credentials"
    try:
        parsed = urlsplit(scope)
        _ = parsed.port
    except ValueError:
        raise ValueError(reason) from None
    if (parsed.scheme not in ("http", "https") or not parsed.hostname or parsed.username is not None
            or scope != parsed.scheme + "://" + parsed.netloc):
        raise ValueError(reason)
    data = _object(_json(record, reason), reason)
    auth = _object(data.get("authenticator"), reason)
    count = auth.get("signCount", 0)
    if (type(count) is not int or not 0 <= count < 1 << 32 or
            _raw_url(_b64(_text(data.get("id"), reason))) != cred_id or
            not _b64(_text(data.get("publicKey"), reason))):
        raise ValueError(reason)
    return scope, cred_id, record, "platform_credentials"


def _raw_url(raw):
    return base64.urlsafe_b64encode(raw).rstrip(b"=").decode("ascii")


def _account_assets(old, new, owners, counts):
    for row in old.execute("SELECT * FROM finder_avatars ORDER BY user_id"):
        owner = _existing_owner(row["user_id"], owners)
        png = row["png"]
        if (not isinstance(png, bytes) or len(png) < 33
                or not png.startswith(b"\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR")
                or not all(1 <= side <= 1024 for side in struct.unpack_from(">II", png, 16))):
            raise ValueError("invalid legacy account avatar")
        new.execute("INSERT INTO avatars(user_id,png) VALUES(?,?)", (owner, png))
        counts["avatars"] += 1
    for row in old.execute("SELECT * FROM finder_credentials ORDER BY scope,credential_id"):
        owner = _existing_owner(row["user_id"], owners)
        scope, credential_id, record, counter = _credential(row)
        new.execute("INSERT INTO finder_credentials(user_id,scope,credential_id,record) VALUES(?,?,?,?)",
                    (owner, scope, credential_id, record))
        counts[counter] += 1


def migrate(old, new, ctx):
    """Import identity from read-only Build 17 state into a staged transaction."""
    try:
        if not new.in_transaction:
            raise ValueError("identity migration requires a destination transaction")
        as_of = ctx.get("snapshot_time", ctx.get("as_of"))
        if (type(as_of) is not int or not SESSION_GRACE < as_of <= MAX_SQL_INT
                or ctx.get("as_of", as_of) != as_of):
            raise ValueError("invalid identity migration as_of")
        counts = dict.fromkeys(COUNTERS, 0)
        key, aliases, policies, auth = _settings(old, new, ctx, counts)
        totp_required = _auth_methods(old, new, auth, counts)
        owners, names = _users(old, new, key, aliases, policies, totp_required, ctx, counts)
        _access(old, new, aliases, policies, names, counts)
        _sessions(old, new, owners, as_of, counts)
        _account_assets(old, new, owners, counts)
        counts["signing_keys"] = 1
        account = getattr(ctx, "account", None)
        if account is not None:
            for table, counter in (
                ("settings", "settings_rows"), ("users", "users"),
                ("groups", "groups"), ("access_rules", "acl_paths"),
                ("auth_methods", "auth_methods_inactive"), ("revoked_tokens", "revocations"),
                ("finder_avatars", "avatars"),
            ):
                account(table, migrated=counts[counter])
            account("hashed_tokens", migrated=counts["sessions_active"] + counts["sessions_grace"],
                    retired=counts["tokens_revoked"] + counts["tokens_expired"])
            account("finder_credentials", migrated=counts["native_credentials"] + counts["platform_credentials"])
        return counts
    except (sqlite3.Error, UnicodeError, OverflowError, TypeError, RecursionError):
        raise ValueError("identity migration storage or encoding error") from None
