import json
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

from assets import drive_api as api


class DriveTests(unittest.TestCase):
    def setUp(self):
        self.vault = Mock(VAULT_SERVICE="test", Fail=RuntimeError)
        self.vault.kr_get.return_value = None
        self.vault.refreshed.return_value = (SimpleNamespace(token="token"), "raw")
        self.request = {"accountId": "first", "email": "first@example.com"}

    @patch.object(api.Drive, "scan")
    @patch.object(api.Drive, "quota", return_value={"total": 100, "free": 60})
    def test_cli_scope_only_returns_quota(self, quota, scan):
        result = api.run("list", self.request, self.vault)
        self.assertEqual(result["free"], 60)
        self.assertFalse(result["connected"])
        self.assertNotIn("files", result)
        with self.assertRaises(api.DriveError):
            api.run("delete", self.request, self.vault)
        scan.assert_not_called()
        self.vault.kr_set_verified.assert_not_called()

    @patch.object(api.requests, "post")
    @patch.object(api.Drive, "request")
    def test_authorization_checks_identity_before_saving(self, request, post):
        self.vault.kr_get.return_value = json.dumps({"client_id": "client", "client_secret": "test"})
        post.return_value.status_code = 200
        post.return_value.json.return_value = dict(access_token="token", refresh_token="grant", scope=api.SCOPE)
        self.request.update(clientId="client", code="test", verifier="test", redirect="https://console.test/")
        about = dict(storageQuota={"usage": "5"}, user={"emailAddress": "other@example.com"})
        request.return_value.json.return_value = about
        with self.assertRaises(api.DriveError):
            api.run("authorize", self.request, self.vault)
        self.vault.kr_set_verified.assert_not_called()
        about["user"]["emailAddress"] = self.request["email"]
        result = api.run("authorize", self.request, self.vault)
        self.assertNotIn("grant", json.dumps(result))
        self.assertEqual(self.vault.kr_set_verified.call_args.args[1], "drive:first")

    def test_scan_and_trash_only_selected_owned_files(self):
        drive = api.Drive("test")

        def folder(name, parent):
            return dict(id=name, name=name, parents=[parent], mimeType=api.FOLDER, ownedByMe=True)

        file = dict(id="one", name="a.gguf", parents=["models"], mimeType="application/octet-stream",
                    size="123", modifiedTime="2024-01-01T00:00:00Z", version="7", ownedByMe=True, sha256Checksum="abc")
        pages = [
            {"files": [folder("ColabStudio", "root")]},
            {"files": [folder("models", "ColabStudio"), folder(".pins", "ColabStudio"), folder("private", "ColabStudio")]},
            {"nextPageToken": "2", "files": [file, dict(file, name="x.part"), dict(file, name="borrowed", ownedByMe=False)]},
            {"files": [dict(file, id="two", name="b.gguf"), dict(file, name="shortcut", mimeType="application/vnd.google-apps.shortcut")]},
        ]
        drive.request = Mock(side_effect=[Mock(**{"json.return_value": page}) for page in pages])
        drive.scan()
        rows = drive.inventory()
        self.assertEqual([row["path"] for row in rows], ["models/a.gguf", "models/b.gguf"])
        self.assertTrue(all(row["duplicate"] for row in rows))
        self.assertNotIn("private", drive.folders)
        self.assertEqual(drive.request.call_args.kwargs["params"]["pageToken"], "2")
        drive.trash = Mock()
        drive.pins[api.pin_name(rows[1]["path"])] = {}
        for selection in [rows, [dict(rows[0], version="6")], [dict(rows[0], id="moved")]]:
            with self.assertRaises(api.DriveError):
                drive.update("delete", {"selection": selection})
        drive.trash.assert_not_called()
        drive.update("expire", {"selection": rows[:1], "days": 7})
        drive.trash.assert_called_once_with(file)

    @patch.object(api.requests, "get")
    def test_catalog_shards_and_component_checks(self, get):
        catalog = Path(__file__).resolve().parents[1] / "internal/catalog/catalog.json"
        templates = json.loads(catalog.read_text(encoding="utf-8"))
        total = 0
        for template in templates:
            model = {**template["inputs"], "pluginId": template["pluginId"]}
            names = [part["filename"] for part in api.model_parts(model)]
            self.assertEqual(len(names), len(set(names)))
            total += len(names)
            get.return_value.status_code = 200
            get.return_value.json.return_value = {"sha": "sha", "siblings": [
                {"rfilename": name, "size": 10, "lfs": {"sha256": "abc"}} for name in names
            ]}
            checks = api.check_cache(model, {}, self.vault)
            self.assertTrue(all(c["status"] == "missing" for c in checks))
            first = checks[0]
            files = {"models/" + first["path"]: {"size": str(first["size"])}}
            self.assertEqual(api.check_cache(model, files, self.vault)[0]["status"], "present")
            files["models/" + first["path"]]["size"] = "0"
            self.assertEqual(api.check_cache(model, files, self.vault)[0]["status"], "mismatch")
        self.assertEqual(total, 16)


if __name__ == "__main__":
    unittest.main()
