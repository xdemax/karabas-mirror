#!/usr/bin/env python3
"""Tests for the Karabas mirror (no network, no dependencies)."""

from __future__ import annotations

import hashlib
import http.client
import http.server
import json
import logging
import tempfile
import threading
import unittest
import urllib.error
import urllib.request
from pathlib import Path

import mirror


def sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def make_index(files: dict[str, bytes]) -> bytes:
    lines = ["# karabas.uk core mirror, format 4"]
    for name, data in files.items():
        if name.endswith(".kgfw"):
            lines.append("fwimage\t%s\t1\t26120517\t%d\t%s" %
                         (name, len(data), sha(data)))
        else:
            lines.append("core\t%s\ttest\t26120520\te\t%d\t%s\tTest\tComputers" %
                         (name, len(data), sha(data)))
            lines.append("core\t%s\ttest\t26120519\t8\t%d\t%s\tTest\tComputers" %
                         (name, len(data), sha(data)))
    return ("\n".join(lines) + "\n").encode()


class Upstream:
    """A tiny static file server rooted at a temporary directory."""

    def __init__(self, root: Path):
        self.root = root

        class Handler(http.server.SimpleHTTPRequestHandler):
            def __init__(self, *a, **kw):
                super().__init__(*a, directory=str(root), **kw)

            def log_message(self, *a):
                pass

            def do_GET(self):
                self.server.seen.append(self.path)
                super().do_GET()

        self.server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.server.seen = []
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    @property
    def base(self) -> str:
        return "http://127.0.0.1:%d/dl/cores/" % self.server.server_address[1]

    def close(self) -> None:
        self.server.shutdown()
        self.server.server_close()


class MirrorServer:
    def __init__(self, data_dir: Path):
        self.server = mirror.make_server(data_dir, "127.0.0.1", 0, quiet=True)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()

    @property
    def base(self) -> str:
        return "http://127.0.0.1:%d" % self.server.server_address[1]

    def close(self) -> None:
        self.server.shutdown()
        self.server.server_close()


class MirrorTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        self.upstream_root = self.root / "upstream"
        self.data = self.root / "data"
        (self.upstream_root / "dl" / "cores").mkdir(parents=True)
        self.files = {"test.kg": b"hello world", "karabas_go.kgfw": b"firmware"}
        self.index = make_index(self.files)
        store = self.upstream_root / "dl" / "cores"
        (store / "index.txt").write_bytes(self.index)
        for name, data in self.files.items():
            (store / name).write_bytes(data)
        self.up = Upstream(self.upstream_root)
        mirror.LOG.setLevel(logging.CRITICAL)

    def tearDown(self) -> None:
        self.up.close()
        mirror.LOG.setLevel(logging.NOTSET)
        self.tmp.cleanup()

    def sync(self):
        return mirror.Syncer(self.data, [self.up.base], retries=1).sync()

    def test_sync_and_skip(self) -> None:
        stats = self.sync()
        self.assertEqual(stats.files, 2)
        self.assertEqual(stats.downloaded, 2)
        self.assertEqual((self.data / "index.txt").read_bytes(), self.index)
        for name, data in self.files.items():
            self.assertEqual((self.data / name).read_bytes(), data)
        self.assertTrue((self.data / "manifest.json").is_file())
        # the same ?v=<sha8> URL the menu uses, so the CDN cache key is the build
        file_requests = [p for p in self.up.server.seen if not p.startswith("/dl/cores/index.txt")]
        self.assertEqual(len(file_requests), 2)
        for path in file_requests:
            self.assertIn("?v=", path)
        # a second sync fetches only the index, not the files (manifest.json cache)
        before = len(self.up.server.seen)
        again = self.sync()
        self.assertEqual(again.downloaded, 0)
        self.assertEqual(again.skipped, 2)
        self.assertEqual(self.up.server.seen[before:], ["/dl/cores/index.txt"])

    def test_force_redownloads(self) -> None:
        self.sync()
        again = mirror.Syncer(self.data, [self.up.base], retries=1, force=True).sync()
        self.assertEqual(again.downloaded, 2)
        self.assertEqual(again.skipped, 0)

    def test_bad_hash_does_not_publish_index(self) -> None:
        bad = make_index({"test.kg": b"x"}).replace(
            sha(b"x").encode(), b"0" * 64
        )
        (self.upstream_root / "dl" / "cores" / "index.txt").write_bytes(bad)
        with self.assertRaises(mirror.SyncError):
            self.sync()
        self.assertFalse((self.data / "index.txt").exists())

    def test_server_paths_and_range(self) -> None:
        self.sync()
        srv = MirrorServer(self.data)
        try:
            with urllib.request.urlopen(srv.base + "/dl/cores/index.txt") as r:
                self.assertEqual(r.status, 200)
                self.assertEqual(r.read(), self.index)
                self.assertEqual(r.headers["Content-Type"], "text/plain")

            body = self.files["test.kg"]
            with urllib.request.urlopen(srv.base + "/dl/cores/test.kg?v=deadbeef") as r:
                self.assertEqual(r.status, 200)
                self.assertEqual(r.read(), body)
                self.assertEqual(int(r.headers["Content-Length"]), len(body))

            req = urllib.request.Request(
                srv.base + "/dl/cores/test.kg",
                headers={"Range": "bytes=2-6"},
            )
            with urllib.request.urlopen(req) as r:
                self.assertEqual(r.status, 206)
                self.assertEqual(r.read(), body[2:7])
                self.assertEqual(r.headers["Content-Range"], "bytes 2-6/%d" % len(body))

            req = urllib.request.Request(srv.base + "/dl/cores/test.kg", method="HEAD")
            with urllib.request.urlopen(req) as r:
                self.assertEqual(r.status, 200)
                self.assertEqual(int(r.headers["Content-Length"]), len(body))
                self.assertEqual(r.read(), b"")

            with self.assertRaises(urllib.error.HTTPError) as ctx:
                urllib.request.urlopen(srv.base + "/dl/cores/nope.kg")
            self.assertEqual(ctx.exception.code, 404)
            ctx.exception.close()

            conn = http.client.HTTPConnection("127.0.0.1", srv.server.server_address[1])
            conn.request("GET", "/dl/cores/../index.txt")
            response = conn.getresponse()
            self.assertEqual(response.status, 404)
            response.close()
            conn.close()

            visitors = json.loads((self.data / "visitors.json").read_text("utf-8"))
            self.assertEqual(visitors["unique"], 1)
            self.assertNotIn("127.0.0.1", json.dumps(visitors))
        finally:
            srv.close()

    def test_health(self) -> None:
        srv = MirrorServer(self.data)
        try:
            with self.assertRaises(urllib.error.HTTPError) as ctx:
                urllib.request.urlopen(srv.base + "/healthz")
            self.assertEqual(ctx.exception.code, 503)
            ctx.exception.close()
        finally:
            srv.close()
        self.sync()
        srv = MirrorServer(self.data)
        try:
            with urllib.request.urlopen(srv.base + "/healthz") as r:
                self.assertEqual(r.status, 200)
                self.assertIn(b'"ok": true', r.read())
        finally:
            srv.close()


class UnitTests(unittest.TestCase):
    def test_canonical_address(self) -> None:
        self.assertEqual(mirror.canonical_address("192.168.1.5"), "192.168.1.5")
        self.assertEqual(mirror.canonical_address("::ffff:192.168.0.1"), "192.168.0.1")
        self.assertEqual(mirror.canonical_address("2001:db8:1:2:3:4:5:6"), "2001:db8:1:2::")
        self.assertEqual(mirror.canonical_address("[2001:db8::1]"), "2001:db8::")
        self.assertIsNone(mirror.canonical_address("unknown"))

    def test_visitor_counter(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp)
            counter = mirror.VisitorCounter(path)
            self.assertTrue(counter.add("10.0.0.1"))
            self.assertFalse(counter.add("10.0.0.1"))
            self.assertTrue(counter.add("10.0.0.2"))
            self.assertTrue(counter.add("2001:db8::1"))
            self.assertFalse(counter.add("2001:db8::2"))  # same /64
            self.assertEqual(counter.unique, 3)

            raw = (path / mirror.VISITORS_NAME).read_text("utf-8")
            self.assertNotIn("10.0.0.1", raw)
            self.assertNotIn("2001:db8", raw)

            again = mirror.VisitorCounter(path)
            self.assertEqual(again.unique, 3)
            self.assertFalse(again.add("10.0.0.1"))
            self.assertTrue(again.add("10.0.0.3"))
            self.assertEqual(again.unique, 4)

    def test_safe_name(self) -> None:
        self.assertTrue(mirror.safe_name("boot.kg"))
        self.assertTrue(mirror.safe_name("karabas_go.kgfw"))
        for bad in ("../boot.kg", "/boot.kg", ".hidden.kg", "a:b.kg", "x.part"):
            self.assertFalse(mirror.safe_name(bad), bad)

    def test_parse_real_format(self) -> None:
        data = (
            b"# karabas.uk core mirror, format 4\n"
            b"firmware\tv1\t2026-12-05\n"
            b"fwimage\tkarabas_go.kgfw\t1\t26120517\t5\t" + sha(b"hello").encode() + b"\n"
            b"core\tboot.kg\tboot\t26120520\te\t5\t" + sha(b"hello").encode() + b"\tBoot\t\n"
        )
        files = mirror.parse_index(data)
        self.assertEqual(set(files), {"karabas_go.kgfw", "boot.kg"})
        self.assertEqual(files["boot.kg"].sha256, sha(b"hello"))


if __name__ == "__main__":
    unittest.main()
