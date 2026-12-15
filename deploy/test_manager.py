"""Exercise update recovery on temporary data without a daemon or network."""
import hashlib
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import patch

import manager


class UpdateTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        base = Path(temp.name)
        for directory in ("home/data", "state", "backups", "requests", "config"):
            (base / directory).mkdir(parents=True)
        paths = patch.multiple(
            manager, HOME_DIR=base / "home", REQUEST=base / "requests/request",
            PENDING=base / "pending", STATUS=base / "state/status.json",
            BACKUPS=base / "backups", TRANSACTION=base / "backups/transaction.json",
            CONFIG=base / "config", BINARY=base / "console",
        )
        paths.start()
        self.addCleanup(paths.stop)
        self.database = manager.HOME_DIR / "data/console.db"
        self.config = manager.CONFIG / "console.env"
        self.config.write_text("old config")
        manager.BINARY.write_text("old binary")
        self.write_db(1)
        manager.status({"mode": "systemd", "version": "v1.0.0"}, "idle")
        for name in ("fetch", "start", "stop"):
            mock = patch.object(manager, name)
            mock.start()
            self.addCleanup(mock.stop)
        manager.fetch.side_effect = [
            b'{"tag_name":"v1.1.0"}',
            f"{hashlib.sha256(b'new').hexdigest()}  colab-console-linux-amd64\n".encode(),
            b"new",
        ]
        arch = patch.object(manager.platform, "machine", return_value="x86_64")
        arch.start()
        self.addCleanup(arch.stop)

    def write_db(self, number):
        db = sqlite3.connect(self.database)
        db.execute("PRAGMA journal_mode=WAL")
        db.execute(f"PRAGMA user_version={number}")
        db.close()

    def request(self, text):
        manager.REQUEST.write_text(text + "\n")
        manager.update()
        return json.loads(manager.STATUS.read_text())

    def assert_restored(self):
        self.assertEqual(manager.BINARY.read_text(), "old binary")
        self.assertEqual(self.config.read_text(), "old config")
        db = sqlite3.connect(self.database)
        self.assertEqual(db.execute("PRAGMA user_version").fetchone(), (1,))
        db.close()
        self.assertFalse(manager.TRANSACTION.exists())

    def test_upgrade_then_rollback(self):
        state = self.request("upgrade v1.1.0")
        self.assertEqual(state["previous"], "v1.0.0")
        self.assertEqual(manager.BINARY.read_text(), "new")
        self.write_db(2)
        self.config.write_text("new config")
        state = self.request("rollback v1.0.0")
        self.assertEqual(state["version"], "v1.0.0")
        self.assertNotIn("previous", state)
        self.assert_restored()

    def test_failed_start_restores_before_restart(self):
        def start(mode):
            if manager.BINARY.read_text() == "new":
                self.write_db(3)
                raise RuntimeError("simulated failure")
            self.assertEqual(manager.BINARY.read_text(), "old binary")
        manager.start.side_effect = start
        with patch.object(manager.traceback, "print_exc"):
            self.assertEqual(self.request("upgrade v1.1.0")["phase"], "recovered")
        self.assert_restored()

    def test_docker_pins_manifest_digest_and_restores_previous_pin(self):
        pin = manager.CONFIG / ".env"
        pin.write_text("CC_IMAGE=previous\n")
        manager.status({"mode": "docker", "version": "v1.0.0"}, "idle")
        digest = "sha256:" + "a" * 64
        data = (digest + "\n").encode()
        manager.fetch.side_effect = [
            b'{"tag_name":"v1.1.0"}',
            f"{hashlib.sha256(data).hexdigest()}  image-digest.txt\n".encode(),
            data,
        ]
        real_run = manager.run

        def fake_run(*args):
            if args[0] == "docker":
                self.assertEqual(args, ("docker", "pull", manager.IMAGE + "@" + digest))
            else:
                real_run(*args)

        with patch.object(manager, "run", fake_run):
            self.assertEqual(self.request("upgrade v1.1.0")["phase"], "succeeded")
            self.assertEqual(pin.read_text(), f"CC_IMAGE={manager.IMAGE}@{digest}\n")
            self.assertEqual(self.request("rollback v1.0.0")["phase"], "succeeded")
            self.assertEqual(pin.read_text(), "CC_IMAGE=previous\n")

    def test_bad_checksum_or_request_never_stops_service(self):
        manager.fetch.side_effect = [b'{"tag_name":"v1.1.0"}', b"bad checksum", b"new"]
        with patch.object(manager.traceback, "print_exc"):
            for text in ("upgrade v1.1.0", "upgrade ../../x", "rollback v0.1.0", "upgrade v1.0.0"):
                self.assertEqual(self.request(text)["phase"], "failed")
        manager.stop.assert_not_called()
        self.assert_restored()
