"""Content identity of nonignored source; never exports file contents."""

import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import stat
import subprocess


HASH = re.compile(r"^[0-9a-f]{64}$")
BLOB = re.compile(r"^(?:[0-9a-f]{40}|[0-9a-f]{64})$")
SECRET_ENV = re.compile(
    r"TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL|API_KEY|APIKEY|DSN|"
    r"DATABASE_URL|PGPASS|AUTHORIZATION|COOKIE|PRIVATE_KEY"
)
SECRET_PREFIXES = (
    "TOKAMAK_", "OPENAI_", "ANTHROPIC_", "AWS_", "AZURE_", "STRIPE_",
    "AIRWALLEX_", "GOOGLE_APPLICATION_", "TEST_GATEWAY_", "TEST_ACCESS_",
)


def canonical(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def digest(value):
    return hashlib.sha256(canonical(value)).hexdigest()


def reject_inherited_settings(environment=None):
    """Fail closed; report variable names, never their values. No env-file loading."""
    environment = os.environ if environment is None else environment
    denied = sorted(name for name, value in environment.items() if value and (
        SECRET_ENV.search(name.upper()) or name.upper().startswith(SECRET_PREFIXES)
        or name.upper() in {"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"}
    ))
    if denied:
        raise ValueError("inherited secret/provider/proxy settings are forbidden: " + ", ".join(denied))


def safe_path(value, committed=False):
    """Reject paths that must never enter an inventory.

    The name heuristic below guards material that has not been committed yet
    (staged-only or untracked). A path already in HEAD is published source -
    a migration named after credentials, a secret-store manifest - and the
    inventory only records its hash, so `committed=True` skips that heuristic
    while every structural, directory and data-file check still applies.
    """
    if not isinstance(value, str) or not value or "\\" in value or any(ord(c) < 32 for c in value):
        raise ValueError("invalid source path")
    path = PurePosixPath(value)
    if path.is_absolute() or any(part in {".", ".."} for part in path.parts) or str(path) != value:
        raise ValueError("source paths must be canonical and repository-relative")
    denied = {".git", ".secrets", "todos", "node_modules", "customer-data", "dumps", "backups", "restored"}
    if any(part.lower() in denied or part.lower().startswith(".env") and not part.lower().endswith(".example") for part in path.parts):
        raise ValueError("sensitive/generated source paths are forbidden")
    if not committed and re.search(r"(?:secret|credential|private[-_]key|customer[-_]records|restored[-_]sql)", path.name, re.I):
        # Source code naming a credential domain is normal; secret material is not.
        if path.suffix.lower() not in {".go", ".py", ".ts", ".tsx", ".rs", ".md"}:
            raise ValueError("sensitive source material is forbidden")
    if path.suffix.lower() in {".dump", ".backup", ".sqlite", ".db", ".pem", ".key", ".p12", ".pfx"}:
        raise ValueError("data/credential files are forbidden")
    return value


def _git(root, *arguments):
    # Fixed inventory commands only. No shell, user command, hooks, pager,
    # fsmonitor, global config, HTTP, provider discovery or database connection.
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
    env.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_SYSTEM=os.devnull, GIT_CONFIG_NOSYSTEM="1")
    return subprocess.check_output(
        ["git", "--no-pager", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.devnull,
         "-C", str(root), *arguments], env=env, timeout=60,
    )


def snapshot_source(root):
    # Two full inventories reject a changing tree instead of calling a mixed
    # revision complete. Writers must still be quiesced for evidence capture.
    first = _snapshot_once(root)
    second = _snapshot_once(root)
    if first != second:
        raise ValueError("source changed during inventory; stop writers and retry")
    return second


def _snapshot_once(root):
    root = Path(root).resolve(strict=True)
    reported_root = Path(os.fsdecode(_git(root, "rev-parse", "--show-toplevel")).strip()).resolve()
    if root != reported_root:
        raise ValueError("--repo must name the repository root")
    commit = _git(root, "rev-parse", "HEAD").decode().strip()
    branch = _git(root, "rev-parse", "--abbrev-ref", "HEAD").decode().strip()
    algorithm = _git(root, "rev-parse", "--show-object-format").decode().strip()
    if algorithm not in {"sha1", "sha256"}:
        raise ValueError("unsupported Git object format")
    head = {}
    for record in _git(root, "ls-tree", "-r", "-z", "HEAD").split(b"\0"):
        if not record:
            continue
        meta, path = record.split(b"\t", 1)
        mode, kind, oid = meta.decode().split()
        if kind != "blob" or mode not in {"100644", "100755"}:
            raise ValueError("submodules and symlinks cannot qualify a complete source snapshot")
        head[safe_path(os.fsdecode(path), committed=True)] = (mode, oid)
    index = {}
    for record in _git(root, "ls-files", "--stage", "-z").split(b"\0"):
        if not record:
            continue
        meta, path = record.split(b"\t", 1)
        mode, oid, stage = meta.decode().split()
        if stage != "0" or mode not in {"100644", "100755"}:
            raise ValueError("unmerged, submodule or symlink source cannot qualify")
        decoded = os.fsdecode(path)
        index[safe_path(decoded, committed=decoded in head)] = (mode, oid)
    tracked = []
    for path in sorted(head.keys() | index.keys()):
        working_hash, working_blob, working_mode = _working_file(root, path, algorithm)
        head_mode, head_blob = head.get(path, (None, None))
        index_mode, index_blob = index.get(path, (None, None))
        tracked.append({
            "path": path, "head_blob": head_blob, "index_blob": index_blob,
            "head_mode": head_mode, "index_mode": index_mode,
            "working_sha256": working_hash, "working_mode": working_mode,
            "dirty": (head_blob, head_mode) != (index_blob, index_mode)
            or (working_blob, working_mode) != (index_blob, index_mode),
        })
    untracked = []
    for path in sorted(os.fsdecode(item) for item in _git(root, "ls-files", "--others", "--exclude-standard", "-z").split(b"\0") if item):
        safe_path(path)
        # SQL migrations are source; untracked/restored SQL elsewhere is not.
        if path.endswith(".sql") and "/migrations/" not in path:
            raise ValueError("untracked SQL outside migrations is forbidden")
        working_hash, _, mode = _working_file(root, path, algorithm)
        if working_hash is None:
            raise ValueError("source changed during inventory; retry after writers stop")
        untracked.append({"path": path, "working_sha256": working_hash, "working_mode": mode})
    if _git(root, "rev-parse", "HEAD").decode().strip() != commit:
        raise ValueError("HEAD changed during inventory")
    source = {"commit": commit, "branch": branch, "complete": True,
              "policy": "nonignored-source-v1", "tracked": tracked, "untracked": untracked}
    source.update(_hashes(tracked, untracked))
    return source


def _working_file(root, path, algorithm):
    file = root / path
    # Inspect each component to avoid following a directory symlink outside root.
    for ancestor in [file, *file.parents]:
        if ancestor == root:
            break
        if ancestor.is_symlink():
            raise ValueError("symlink source is forbidden")
    try:
        before = file.stat()
    except FileNotFoundError:
        return None, None, None
    if not stat.S_ISREG(before.st_mode):
        raise ValueError("source must be regular files")
    content = file.read_bytes()
    after = file.stat()
    if (before.st_ino, before.st_size, before.st_mtime_ns) != (after.st_ino, after.st_size, after.st_mtime_ns):
        raise ValueError("source changed during hashing")
    blob = hashlib.new(algorithm, b"blob " + str(len(content)).encode() + b"\0" + content).hexdigest()
    return hashlib.sha256(content).hexdigest(), blob, "100755" if before.st_mode & stat.S_IXUSR else "100644"


def _hashes(tracked, untracked):
    return {"tracked_sha256": digest(tracked), "dirty_sha256": digest([r for r in tracked if r["dirty"]]),
            "untracked_sha256": digest(untracked), "content_sha256": digest({"tracked": tracked, "untracked": untracked})}


def validate_source(source):
    expected = {"commit", "branch", "complete", "policy", "tracked", "untracked", *_hashes([], []).keys()}
    if not isinstance(source, dict) or set(source) != expected:
        raise ValueError("source identity fields are missing or unknown")
    if not isinstance(source["commit"], str) or not BLOB.fullmatch(source["commit"]) or not isinstance(source["branch"], str) or not source["branch"]:
        raise ValueError("invalid source revision")
    if source["complete"] is not True or source["policy"] != "nonignored-source-v1":
        raise ValueError("incomplete source identity")
    paths = set()
    for category in ("tracked", "untracked"):
        entries = source[category]
        if not isinstance(entries, list) or category == "tracked" and not entries:
            raise ValueError("missing source inventory")
        names = []
        fields = {"path", "working_sha256", "working_mode"}
        if category == "tracked":
            fields |= {"head_blob", "index_blob", "head_mode", "index_mode", "dirty"}
        for entry in entries:
            if not isinstance(entry, dict) or set(entry) != fields:
                raise ValueError("invalid source entry")
            # A path in HEAD is published source, as when the snapshot was taken.
            path = safe_path(entry["path"], committed=category == "tracked" and entry["head_blob"] is not None)
            if path in paths:
                raise ValueError("duplicate source path")
            paths.add(path)
            names.append(path)
            value = entry["working_sha256"]
            if value is not None and (not isinstance(value, str) or not HASH.fullmatch(value)):
                raise ValueError("invalid content hash")
            if entry["working_mode"] not in {None, "100644", "100755"} or (value is None) != (entry["working_mode"] is None):
                raise ValueError("invalid working source mode")
            if category == "untracked" and value is None:
                raise ValueError("missing untracked content hash")
            if category == "tracked":
                if type(entry["dirty"]) is not bool:
                    raise ValueError("invalid dirty marker")
                for prefix in ("head", "index"):
                    oid, mode = entry[prefix + "_blob"], entry[prefix + "_mode"]
                    if oid is not None and (not isinstance(oid, str) or not BLOB.fullmatch(oid)):
                        raise ValueError("invalid Git blob identity")
                    if mode not in {None, "100644", "100755"} or (oid is None) != (mode is None):
                        raise ValueError("invalid Git mode")
                if entry["head_blob"] is None and entry["index_blob"] is None:
                    raise ValueError("tracked entry lacks Git identity")
        if names != sorted(names):
            raise ValueError("source inventory must be sorted")
    if any(source[key] != value for key, value in _hashes(source["tracked"], source["untracked"]).items()):
        raise ValueError("source inventory hash mismatch")
