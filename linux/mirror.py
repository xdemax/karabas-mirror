#!/usr/bin/env python3
"""Karabas Go core update mirror.

Mirrors the HTTP layout used by the boot menu (karabas-go-core-menu, Setup > Updates):

    GET /dl/cores/index.txt
    GET /dl/cores/<file>.kg[?v=<first 8 hex of sha256>]
    GET /dl/cores/<file>.kgfw[?v=<first 8 hex of sha256>]

The index is copied byte for byte from the upstream mirror, so the board masks,
builds and sha256 values stay exactly as the official server publishes them.
Every file named by the index is downloaded first, verified (size + sha256) and
only then the local index is switched atomically.

Only the Python standard library is used.  Linux/POSIX is assumed (atomic
rename, optional flock); the server also works on other systems without the
sync lock.

    python3 mirror.py sync  --data-dir ./data
    python3 mirror.py serve --data-dir ./data --bind 0.0.0.0 --port 8095 \
                            --sync-every 600
"""

from __future__ import annotations

import argparse
import hashlib
import hmac
import http.server
import ipaddress
import json
import logging
import os
import re
import secrets
import socket
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from email.utils import formatdate
from pathlib import Path
from typing import Iterable, Optional

try:  # POSIX only; a missing flock just means no protection between processes
    import fcntl
except ImportError:  # pragma: no cover
    fcntl = None

__version__ = "1.1"

LOG = logging.getLogger("karabas-mirror")

DEFAULT_UPSTREAMS = (
    "http://dl.karabas.uk/dl/cores/",
    "http://karabas.uk/dl/cores/",
)
INDEX_NAME = "index.txt"
MANIFEST_NAME = "manifest.json"
MANIFEST_VERSION = 1
VISITORS_NAME = "visitors.json"
VISITORS_VERSION = 1
CHUNK = 64 * 1024
USER_AGENT = "karabas-mirror/%s" % __version__
INDEX_MAGIC = b"# karabas.uk core mirror"
SHA256_RE = re.compile(r"^[0-9a-fA-F]{64}$")


class SyncError(RuntimeError):
    """The mirror could not be brought to a consistent state."""


@dataclass(frozen=True)
class MirrorFile:
    name: str
    size: int
    sha256: str
    kind: str  # "core" or "fwimage"


@dataclass
class SyncStats:
    files: int = 0
    downloaded: int = 0
    skipped: int = 0
    bytes: int = 0
    index_size: int = 0
    index_sha256: str = ""
    upstream: str = ""

    def summary(self) -> str:
        return (
            "%d files, %d downloaded (%d bytes), %d already current, index %d bytes"
            % (self.files, self.downloaded, self.bytes, self.skipped, self.index_size)
        )


def safe_name(name: str) -> bool:
    """A file name the mirror is willing to put on disk and serve.

    The boot menu only asks for names of the card root; reject anything that
    could escape the data directory.  The firmware has the same idea in
    kg_update_core_name_ok(), but .kgfw is accepted here too.
    """
    if not name or len(name) > 64:
        return False
    if name != name.strip() or name.startswith("."):
        return False
    if any(c in name for c in '/\\:*?"<>|'):
        return False
    if any(ord(c) < 0x20 or ord(c) == 0x7F for c in name):
        return False
    return name.lower().endswith((".kg", ".kgfw"))


def canonical_address(value: str) -> Optional[str]:
    """Normalise a client address for uniqueness checks.

    IPv4 is used as is; IPv6 is folded to its /64 prefix, because privacy
    addresses inside one LAN rotate while the subscriber prefix stays.
    """
    text = (value or "").strip()
    if not text:
        return None
    if text.startswith("["):
        text = text[1:].split("]", 1)[0]
    text = text.split("%", 1)[0]
    try:
        addr = ipaddress.ip_address(text)
    except ValueError:
        return None
    if isinstance(addr, ipaddress.IPv6Address):
        mapped = addr.ipv4_mapped
        if mapped is not None:
            return str(mapped)
        return str(ipaddress.IPv6Network((addr, 64), strict=False).network_address)
    return str(addr)


def visitor_digest(salt: str, address: str) -> Optional[str]:
    canon = canonical_address(address)
    if canon is None:
        return None
    return hmac.new(salt.encode("utf-8"), canon.encode("utf-8"),
                    hashlib.sha256).hexdigest()[:16]


class VisitorCounter:
    """Persistent count of unique clients, without storing their addresses.

    Only a truncated HMAC of the address is kept, with a random salt, so the
    file cannot be turned back into a list of visitors.  The counter lives in
    visitors.json next to the mirror data and is rewritten atomically whenever
    a new visitor appears.
    """

    def __init__(self, data_dir: Path):
        self.path = Path(data_dir) / VISITORS_NAME
        self._lock = threading.Lock()
        self._salt = ""
        self._seen: set[str] = set()
        self._unique = 0
        self._load()

    @property
    def unique(self) -> int:
        with self._lock:
            return self._unique

    def add(self, address: str) -> bool:
        with self._lock:
            if not self._salt:
                self._salt = secrets.token_hex(16)
            digest = visitor_digest(self._salt, address)
            if digest is None or digest in self._seen:
                return False
            self._seen.add(digest)
            self._unique += 1
            self._save()
            LOG.info("unique visitors: %d", self._unique)
            return True

    def _load(self) -> None:
        try:
            data = json.loads(self.path.read_text("utf-8"))
        except (OSError, ValueError):
            data = None
        if data is None:
            try:
                if self.path.exists():
                    backup = self.path.with_name(self.path.name + ".bak")
                    os.replace(self.path, backup)
                    LOG.warning("unreadable %s moved to %s", self.path, backup)
            except OSError:
                pass
            return
        if not isinstance(data, dict) or data.get("version") != VISITORS_VERSION:
            LOG.warning("%s has an unknown format, starting a new counter", self.path)
            return
        salt = data.get("salt")
        seen = data.get("seen")
        if isinstance(salt, str) and salt:
            self._salt = salt
        if isinstance(seen, list):
            self._seen = {item for item in seen if isinstance(item, str)}
        try:
            stored = int(data.get("unique") or 0)
        except (TypeError, ValueError):
            stored = 0
        self._unique = max(stored, len(self._seen))

    def _save(self) -> None:
        data = {
            "version": VISITORS_VERSION,
            "salt": self._salt,
            "unique": self._unique,
            "seen": list(self._seen),
        }
        payload = json.dumps(data, separators=(",", ":")).encode("utf-8")
        tmp = self.path.with_name(self.path.name + ".tmp")
        try:
            self.path.parent.mkdir(parents=True, exist_ok=True)
            tmp.write_bytes(payload)
            os.replace(tmp, self.path)
        except OSError as exc:
            LOG.warning("cannot save %s: %s", self.path, exc)


def parse_index(data: bytes) -> dict[str, MirrorFile]:
    """Parse the tab separated index of karabas-go-promo (format 3/4).

    Lines:
        # comment
        firmware <tag> <date>
        fwimage <file> <board> <version> <size> <sha256>
        core <file> <id> <build> <board mask hex> <size> <sha256> <name> <group>

    One core file has one line per board section, so the same name repeats.
    The same name must always carry the same size and sha256.
    """
    try:
        text = data.decode("utf-8")
    except UnicodeDecodeError as exc:
        raise SyncError("the index is not UTF-8: %s" % exc) from exc

    files: dict[str, MirrorFile] = {}
    for lineno, line in enumerate(text.splitlines(), 1):
        if not line.strip() or line.startswith("#"):
            continue
        fields = line.split("\t")
        kind = fields[0]
        if kind == "firmware":
            continue
        if kind == "core":
            if len(fields) < 8:
                raise SyncError("index line %d: a short core line" % lineno)
            name, size_s, sha = fields[1], fields[5], fields[6]
            entry_kind = "core"
        elif kind == "fwimage":
            if len(fields) < 6:
                raise SyncError("index line %d: a short fwimage line" % lineno)
            name, size_s, sha = fields[1], fields[4], fields[5]
            entry_kind = "fwimage"
        else:
            raise SyncError("index line %d: unknown kind %r" % (lineno, kind))

        if not safe_name(name):
            raise SyncError("index line %d: unsafe file name %r" % (lineno, name))
        try:
            size = int(size_s)
        except ValueError as exc:
            raise SyncError("index line %d: bad size %r" % (lineno, size_s)) from exc
        if size <= 0:
            raise SyncError("index line %d: size must be positive" % lineno)
        if not SHA256_RE.match(sha):
            raise SyncError("index line %d: bad sha256" % lineno)

        item = MirrorFile(name, size, sha.lower(), entry_kind)
        old = files.get(name)
        if old is not None and (old.size != item.size or old.sha256 != item.sha256):
            raise SyncError(
                "index line %d: %s is listed with two different versions" % (lineno, name)
            )
        files[name] = item

    if not files:
        raise SyncError("the index names no files")
    return files


def sha256_of(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        while True:
            block = f.read(CHUNK)
            if not block:
                break
            h.update(block)
    return h.hexdigest()


def file_is_current(path: Path, size: int, sha: str) -> bool:
    try:
        if not path.is_file() or path.stat().st_size != size:
            return False
    except OSError:
        return False
    return sha256_of(path) == sha


def url_for(base: str, name: str) -> str:
    if not base.endswith("/"):
        base += "/"
    return urllib.parse.urljoin(base, urllib.parse.quote(name, safe=""))


def open_url(url: str, timeout: float, headers: Optional[dict] = None):
    all_headers = {"User-Agent": USER_AGENT, "Accept-Encoding": "identity"}
    if headers:
        all_headers.update(headers)
    req = urllib.request.Request(url, headers=all_headers)
    return urllib.request.urlopen(req, timeout=timeout)


def _env_float(name: str, default: float) -> float:
    try:
        return float(os.environ.get(name, "").strip() or default)
    except ValueError:
        return default


def _env_int(name: str, default: int) -> int:
    try:
        return int(os.environ.get(name, "").strip() or default)
    except ValueError:
        return default


class Syncer:
    def __init__(
        self,
        data_dir: Path,
        upstreams: Iterable[str] = DEFAULT_UPSTREAMS,
        timeout: float = 30.0,
        retries: int = 3,
        verify: bool = False,
        force: bool = False,
    ):
        self.data_dir = Path(data_dir)
        self.upstreams = tuple(u if u.endswith("/") else u + "/" for u in upstreams)
        if not self.upstreams:
            raise ValueError("at least one upstream is required")
        self.timeout = timeout
        self.retries = max(1, retries)
        self.verify = verify
        self.force = force
        self._lock = threading.Lock()

    # ---- public ----

    def sync(self) -> SyncStats:
        with self._lock:
            try:
                self.data_dir.mkdir(parents=True, exist_ok=True)
            except OSError as exc:
                raise SyncError("cannot create %s: %s" % (self.data_dir, exc)) from exc
            with self._process_lock():
                return self._sync()

    # ---- internals ----

    def _sync(self) -> SyncStats:
        index_data, upstream = self._fetch_index()
        files = parse_index(index_data)
        stats = SyncStats(files=len(files), index_size=len(index_data), upstream=upstream)
        manifest = self._load_manifest()
        LOG.info("index from %s: %d files, %d bytes", upstream, stats.files, len(index_data))

        for item in files.values():
            if self._file_is_current(item, manifest):
                stats.skipped += 1
                LOG.debug("current: %s", item.name)
                continue
            LOG.info("download: %s (%d bytes)", item.name, item.size)
            self._download(item)
            stats.downloaded += 1
            stats.bytes += item.size
            if not file_is_current(self.data_dir / item.name, item.size, item.sha256):
                raise SyncError("%s did not verify after the download" % item.name)
            self._remember(item, manifest)

        index_sha = hashlib.sha256(index_data).hexdigest()
        self._write_atomic(self.data_dir / INDEX_NAME, index_data)
        stats.index_sha256 = index_sha
        # Drop entries of files that left the index, then keep the cache for the next
        # 10-minute run.  A failure here only means re-hashing next time.
        for name in list(manifest):
            if name not in files:
                del manifest[name]
        try:
            self._save_manifest(manifest)
        except SyncError as exc:
            LOG.warning("manifest: %s", exc)
        self._write_state(stats)
        LOG.info("sync done: %s", stats.summary())
        return stats

    def _file_is_current(self, item: MirrorFile, manifest: dict) -> bool:
        if self.force:
            return False
        path = self.data_dir / item.name
        try:
            st = path.stat()
        except OSError:
            return False
        if path.is_symlink() or not path.is_file() or st.st_size != item.size:
            return False
        cached = manifest.get(item.name)
        if (
            not self.verify
            and isinstance(cached, dict)
            and cached.get("size") == item.size
            and cached.get("sha256") == item.sha256
            and cached.get("mtime_ns") == st.st_mtime_ns
        ):
            return True
        if sha256_of(path) != item.sha256:
            return False
        self._remember(item, manifest, st.st_mtime_ns)
        return True

    def _remember(self, item: MirrorFile, manifest: dict, mtime_ns: Optional[int] = None) -> None:
        if mtime_ns is None:
            try:
                mtime_ns = (self.data_dir / item.name).stat().st_mtime_ns
            except OSError:
                mtime_ns = 0
        manifest[item.name] = {
            "size": item.size,
            "sha256": item.sha256,
            "mtime_ns": mtime_ns,
        }

    def _load_manifest(self) -> dict:
        try:
            data = json.loads((self.data_dir / MANIFEST_NAME).read_text("utf-8"))
        except (OSError, ValueError):
            return {}
        if not isinstance(data, dict) or data.get("version") != MANIFEST_VERSION:
            return {}
        files = data.get("files")
        return files if isinstance(files, dict) else {}

    def _save_manifest(self, manifest: dict) -> None:
        data = json.dumps(
            {"version": MANIFEST_VERSION, "files": manifest},
            indent=2,
            sort_keys=True,
        ).encode("utf-8")
        self._write_atomic(self.data_dir / MANIFEST_NAME, data)

    def _fetch_index(self) -> tuple[bytes, str]:
        errors = []
        for base in self.upstreams:
            url = url_for(base, INDEX_NAME)
            try:
                with open_url(
                    url,
                    self.timeout,
                    {"Cache-Control": "no-cache", "Pragma": "no-cache"},
                ) as response:
                    data = response.read()
                if not data.startswith(INDEX_MAGIC):
                    raise SyncError("not a Karabas index (bad first line)")
                parse_index(data)  # validate before touching the store
                return data, base
            except (OSError, urllib.error.URLError, SyncError) as exc:
                LOG.warning("index %s: %s", url, exc)
                errors.append("%s: %s" % (url, exc))
        raise SyncError("no upstream index: " + "; ".join(errors))

    def _download(self, item: MirrorFile) -> None:
        """Download one file, resuming a .part when possible, then verify it."""
        path = self.data_dir / item.name
        part = path.with_name(path.name + ".part")
        if part.is_file() and file_is_current(part, item.size, item.sha256):
            os.replace(part, path)  # a complete part from a previous interrupted run
            return
        errors = []
        for attempt in range(1, self.retries + 1):
            if part.is_file() and file_is_current(part, item.size, item.sha256):
                os.replace(part, path)  # complete before a timeout / interruption
                return
            for base in self.upstreams:
                try:
                    self._download_from(base, item, part)
                    if not file_is_current(part, item.size, item.sha256):
                        part.unlink(missing_ok=True)
                        raise SyncError("size or sha256 mismatch")
                    os.replace(part, path)
                    return
                except (OSError, urllib.error.URLError, SyncError) as exc:
                    LOG.warning("download %s from %s (try %d): %s",
                                item.name, base, attempt, exc)
                    errors.append("%s: %s" % (base, exc))
            if attempt < self.retries:
                time.sleep(min(2 * attempt, 10))
        raise SyncError("cannot download %s: %s" % (item.name, "; ".join(errors[-3:])))

    def _download_from(self, base: str, item: MirrorFile, part: Path) -> None:
        start = part.stat().st_size if part.is_file() else 0
        if start >= item.size:
            part.unlink(missing_ok=True)
            start = 0
        headers = {"Range": "bytes=%d-" % start} if start else None
        # The menu appends ?v=<first 8 hash>; the CDN keys .kg by the query string, so
        # without it a new build could be served from an old cache entry.
        url = url_for(base, item.name) + "?v=" + item.sha256[:8]
        try:
            response = open_url(url, self.timeout, headers)
        except urllib.error.HTTPError as exc:
            if exc.code == 416 and start:
                part.unlink(missing_ok=True)
            raise
        with response:
            status = getattr(response, "status", response.getcode())
            if start and status == 206:
                mode = "ab"
            elif status in (200, 206):
                mode = "wb"
                start = 0
            else:
                raise SyncError("unexpected HTTP status %s" % status)
            with part.open(mode) as out:
                while True:
                    block = response.read(CHUNK)
                    if not block:
                        break
                    out.write(block)  # type: ignore[arg-type]
                out.flush()
                os.fsync(out.fileno())
        if not part.is_file():
            raise SyncError("the server sent no data")
        actual = part.stat().st_size
        if actual != item.size:
            # A half file is kept for the next attempt unless it is already too long.
            if actual > item.size:
                part.unlink(missing_ok=True)
            raise SyncError("size %d, expected %d" % (actual, item.size))

    def _write_state(self, stats: SyncStats) -> None:
        state = {
            "last_sync": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
            "index_size": stats.index_size,
            "index_sha256": stats.index_sha256,
            "files": stats.files,
            "downloaded": stats.downloaded,
            "skipped": stats.skipped,
            "bytes": stats.bytes,
            "upstream": stats.upstream,
            "version": __version__,
        }
        self._write_atomic(
            self.data_dir / "state.json",
            (json.dumps(state, indent=2, sort_keys=True) + "\n").encode("utf-8"),
        )

    def _write_atomic(self, path: Path, data: bytes) -> None:
        tmp = path.with_name(path.name + ".tmp")
        try:
            with tmp.open("wb") as f:
                f.write(data)
                f.flush()
                os.fsync(f.fileno())
            os.replace(tmp, path)
        except OSError as exc:
            tmp.unlink(missing_ok=True)
            raise SyncError("cannot write %s: %s" % (path, exc)) from exc

    def _process_lock(self):
        """A best-effort lock so a cron sync and the server do not overlap."""
        if fcntl is None:
            return _NullContext()
        lock_path = self.data_dir / ".sync.lock"
        return _FileLock(lock_path)


class _NullContext:
    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False


class _FileLock:
    def __init__(self, path: Path):
        self.path = path
        self.file = None

    def __enter__(self):
        try:
            self.path.parent.mkdir(parents=True, exist_ok=True)
            self.file = self.path.open("a+")
        except OSError as exc:
            raise SyncError("cannot open the sync lock: %s" % exc) from exc
        try:
            fcntl.flock(self.file.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            self.file.close()
            self.file = None
            raise SyncError("another sync is already running")
        return self

    def __exit__(self, *exc):
        if self.file is not None:
            try:
                fcntl.flock(self.file.fileno(), fcntl.LOCK_UN)
            finally:
                self.file.close()
                self.file = None
        return False


class MirrorStore:
    def __init__(self, data_dir: Path):
        self.data_dir = Path(data_dir)

    @property
    def index_path(self) -> Path:
        return self.data_dir / INDEX_NAME

    @property
    def state_path(self) -> Path:
        return self.data_dir / "state.json"

    def index(self) -> Optional[bytes]:
        try:
            return self.index_path.read_bytes()
        except OSError:
            return None

    def file(self, name: str) -> Optional[Path]:
        if not safe_name(name):
            return None
        path = self.data_dir / name
        if path.is_symlink() or not path.is_file():
            return None
        return path

    def state(self) -> dict:
        try:
            return json.loads(self.state_path.read_text("utf-8"))
        except (OSError, ValueError):
            return {}


class MirrorHTTPServer(http.server.ThreadingHTTPServer):
    daemon_threads = True
    allow_reuse_address = True

    def __init__(self, address, handler, store: MirrorStore, quiet: bool = False):
        super().__init__(address, handler)
        self.store = store
        self.quiet = quiet
        self.visitors = VisitorCounter(store.data_dir)


class MirrorHandler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "karabas-mirror/%s" % __version__

    def version_string(self) -> str:
        return self.server_version

    def log_message(self, fmt: str, *args) -> None:
        if not getattr(self.server, "quiet", False):
            super().log_message(fmt, *args)

    def handle_one_request(self) -> None:
        try:
            super().handle_one_request()
        except (BrokenPipeError, ConnectionResetError):
            self.close_connection = True

    def log_request(self, code="-", size="-") -> None:
        # Successful mirror requests are counted by the visitor counter; the
        # per-request access log is kept for errors only.
        try:
            status = int(code)
        except (TypeError, ValueError):
            status = 0
        if status < 400:
            return
        super().log_request(code, size)

    def do_GET(self) -> None:  # noqa: N802 (http.server API)
        self._handle(head=False)

    def do_HEAD(self) -> None:  # noqa: N802
        self._handle(head=True)

    # ---- routing ----

    def _handle(self, head: bool) -> None:
        path = urllib.parse.urlsplit(self.path).path
        if path == "/healthz":
            self._health()
            return
        if path == "/dl/cores/index.txt":
            self._index(head)
            return
        prefix = "/dl/cores/"
        if path.startswith(prefix):
            name = urllib.parse.unquote(path[len(prefix):])
            if "/" in name or not safe_name(name):
                self._error(404, "not found")
                return
            self._file(name, head)
            return
        self._error(404, "not found")

    def _health(self) -> None:
        state = self.server.store.state()  # type: ignore[attr-defined]
        state["unique_visitors"] = self.server.visitors.unique  # type: ignore[attr-defined]
        ok = self.server.store.index() is not None  # type: ignore[attr-defined]
        body = (json.dumps({"ok": ok, **state}, indent=2, sort_keys=True) + "\n").encode("utf-8")
        self._bytes(200 if ok else 503, body, "application/json", "no-cache")

    def _count_visitor(self) -> None:
        try:
            self.server.visitors.add(self.client_address[0])  # type: ignore[attr-defined]
        except Exception:  # never fail a request because of statistics
            LOG.debug("cannot count visitor", exc_info=True)

    def _index(self, head: bool) -> None:
        data = self.server.store.index()  # type: ignore[attr-defined]
        if data is None:
            self._error(503, "the mirror has not been synced yet")
            return
        self._count_visitor()
        try:
            mtime = self.server.store.index_path.stat().st_mtime  # type: ignore[attr-defined]
        except OSError:
            mtime = None
        self._bytes(200, data, "text/plain", "no-cache", head=head,
                    last_modified=mtime)

    def _file(self, name: str, head: bool) -> None:
        path = self.server.store.file(name)  # type: ignore[attr-defined]
        if path is None:
            self._error(404, "not found")
            return
        try:
            st = path.stat()
        except OSError:
            self._error(404, "not found")
            return
        self._count_visitor()
        total = st.st_size
        start, end = 0, total - 1
        status = 200
        range_header = self.headers.get("Range")
        if range_header:
            parsed = self._parse_range(range_header, total)
            if parsed is None:
                self._error(416, "range not satisfiable", content_range="bytes */%d" % total)
                return
            start, end = parsed
            status = 206

        length = end - start + 1 if total else 0
        self.send_response(status)
        self.send_header("Content-Type", "application/octet-stream")
        self.send_header("Content-Length", str(length))
        self.send_header("Accept-Ranges", "bytes")
        self.send_header("Last-Modified", formatdate(st.st_mtime, usegmt=True))
        self.send_header("Cache-Control", "public, max-age=14400")
        if status == 206:
            self.send_header("Content-Range", "bytes %d-%d/%d" % (start, end, total))
        self.end_headers()
        if head or not length:
            return
        try:
            with path.open("rb") as f:
                f.seek(start)
                left = length
                while left:
                    block = f.read(min(CHUNK, left))
                    if not block:
                        break
                    self.wfile.write(block)
                    left -= len(block)
        except (BrokenPipeError, ConnectionResetError):
            pass

    @staticmethod
    def _parse_range(value: str, total: int) -> Optional[tuple[int, int]]:
        match = re.fullmatch(r"bytes=(\d*)-(\d*)", value.strip())
        if not match:
            return None
        first, last = match.groups()
        if not first and not last:
            return None
        if not first:
            suffix = int(last)
            if suffix <= 0 or total == 0:
                return None
            start = max(0, total - suffix)
            end = total - 1
        else:
            start = int(first)
            end = int(last) if last else total - 1
        if total == 0 or start >= total or end < start:
            return None
        return start, min(end, total - 1)

    # ---- responses ----

    def _bytes(
        self,
        status: int,
        body: bytes,
        content_type: str,
        cache: str,
        head: bool = False,
        content_range: Optional[str] = None,
        last_modified: Optional[float] = None,
    ) -> None:
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Accept-Ranges", "bytes")
        self.send_header("Cache-Control", cache)
        if last_modified is not None:
            self.send_header("Last-Modified", formatdate(last_modified, usegmt=True))
        if content_range:
            self.send_header("Content-Range", content_range)
        self.end_headers()
        if not head:
            try:
                self.wfile.write(body)
            except (BrokenPipeError, ConnectionResetError):
                pass

    def _error(self, status: int, message: str, content_range: Optional[str] = None) -> None:
        body = (message + "\n").encode("utf-8")
        self._bytes(status, body, "text/plain; charset=utf-8", "no-cache",
                    content_range=content_range)


def make_server(
    data_dir: Path,
    bind: str = "0.0.0.0",
    port: int = 8095,
    quiet: bool = False,
) -> MirrorHTTPServer:
    store = MirrorStore(data_dir)
    return MirrorHTTPServer((bind, port), MirrorHandler, store, quiet=quiet)


def _sync_loop(syncer: Syncer, interval: float, initial: bool, stop: threading.Event) -> None:
    if initial:
        try:
            syncer.sync()
        except Exception as exc:  # keep serving the previous data
            LOG.error("initial sync failed: %s", exc)
    if interval <= 0:
        return
    while not stop.wait(interval):
        try:
            syncer.sync()
        except Exception as exc:
            LOG.error("sync failed: %s", exc)


# ---- command line ----


def _add_common(parser: argparse.ArgumentParser) -> None:
    parser.add_argument(
        "--data-dir",
        default=os.environ.get("KARABAS_MIRROR_DIR", "mirror-data"),
        help="local store (default: $KARABAS_MIRROR_DIR or ./mirror-data)",
    )
    parser.add_argument(
        "--upstream",
        action="append",
        metavar="URL",
        help="upstream /dl/cores/ base; may be repeated (default: %s)" % ", ".join(DEFAULT_UPSTREAMS),
    )
    parser.add_argument("--timeout", type=float, default=_env_float("KARABAS_MIRROR_TIMEOUT", 30.0),
                        help="HTTP timeout, seconds")
    parser.add_argument("--retries", type=int, default=_env_int("KARABAS_MIRROR_RETRIES", 3),
                        help="download attempts per file")
    parser.add_argument(
        "--verify",
        action="store_true",
        help="re-hash every local file instead of trusting manifest.json",
    )
    parser.add_argument(
        "--force",
        action="store_true",
        help="re-download every file, even when the local copy is current",
    )
    parser.add_argument("-q", "--quiet", action="store_true", help="only warnings and errors")
    parser.add_argument("--version", action="version", version="%(prog)s " + __version__)


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Mirror the Karabas Go core update server.",
        formatter_class=argparse.RawDescriptionHelpFormatter,
        epilog=(
            "The menu requests:\n"
            "  GET /dl/cores/index.txt\n"
            "  GET /dl/cores/<file>.kg?v=<first 8 hex of sha256>\n"
            "  GET /dl/cores/<file>.kgfw?v=<first 8 hex of sha256>\n"
            "Range requests are supported for interrupted downloads."
        ),
    )
    sub = parser.add_subparsers(dest="command", required=True)

    sync = sub.add_parser("sync", help="download the upstream index and all files once")
    _add_common(sync)

    serve = sub.add_parser("serve", help="serve the local store over HTTP")
    _add_common(serve)
    serve.add_argument("--bind", default="0.0.0.0", help="listen address (default: 0.0.0.0)")
    serve.add_argument("--port", type=int, default=8095, help="listen port (default: 8095)")
    serve.add_argument(
        "--sync-every",
        type=float,
        default=600,
        metavar="SECONDS",
        help="sync interval, 0 disables periodic sync (default: 600)",
    )
    serve.add_argument(
        "--no-initial-sync",
        action="store_true",
        help="do not sync when the server starts",
    )

    return parser


def _configure_logging(args: argparse.Namespace) -> None:
    logging.basicConfig(
        level=logging.WARNING if args.quiet else logging.INFO,
        format="%(asctime)s %(levelname)s %(message)s",
    )


def _syncer(args: argparse.Namespace) -> Syncer:
    if args.upstream:
        upstreams = tuple(args.upstream)
    else:
        env_upstream = os.environ.get("KARABAS_MIRROR_UPSTREAM", "").strip()
        upstreams = (
            tuple(u for u in re.split(r"[,\s]+", env_upstream) if u)
            if env_upstream
            else DEFAULT_UPSTREAMS
        )
    return Syncer(
        Path(args.data_dir).expanduser().resolve(),
        upstreams,
        timeout=args.timeout,
        retries=args.retries,
        verify=args.verify,
        force=args.force,
    )


def cmd_sync(args: argparse.Namespace) -> int:
    stats = _syncer(args).sync()
    print(stats.summary())
    return 0


def cmd_serve(args: argparse.Namespace) -> int:
    data_dir = Path(args.data_dir).expanduser().resolve()
    data_dir.mkdir(parents=True, exist_ok=True)
    server = make_server(data_dir, bind=args.bind, port=args.port, quiet=args.quiet)
    LOG.info("unique visitors: %d", server.visitors.unique)
    stop = threading.Event()

    if args.sync_every > 0 or not args.no_initial_sync:
        syncer = _syncer(args)
        thread = threading.Thread(
            target=_sync_loop,
            args=(syncer, max(0.0, args.sync_every), not args.no_initial_sync, stop),
            name="karabas-sync",
            daemon=True,
        )
        thread.start()

    LOG.info("serving %s on http://%s:%d/dl/cores/", data_dir, args.bind, args.port)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        stop.set()
        server.server_close()
    return 0


def main(argv: Optional[list[str]] = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    _configure_logging(args)
    try:
        if args.command == "sync":
            return cmd_sync(args)
        if args.command == "serve":
            return cmd_serve(args)
    except SyncError as exc:
        LOG.error("%s", exc)
        return 1
    except OSError as exc:
        LOG.error("%s", exc)
        return 1
    return 2


if __name__ == "__main__":
    sys.exit(main())
