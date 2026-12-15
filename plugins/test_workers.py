"""Offline checks for the single-file workers shipped to Colab."""

import hashlib
import io
import json
import os
from pathlib import Path
import runpy
import tempfile
import unittest
from unittest.mock import Mock, patch


PLUGINS = Path(__file__).resolve().parent


def worker(name):
    with patch.dict(os.environ, {}, clear=True):
        return runpy.run_path(str(PLUGINS / name / "worker.py"))["main"].__globals__


class ModelDeploymentTests(unittest.TestCase):
    def test_standalone_transfer_code_matches(self):
        def block(plugin):
            text = (PLUGINS / plugin / "worker.py").read_text(encoding="utf-8")
            return text.split("# Keep this block identical")[1].split("# End standalone model transfer.")[0]

        self.assertEqual(block("llama-cpp"), block("comfyui"))

    def test_single_file_reports_bytes_before_completion(self):
        w = worker("llama-cpp")
        data = b"GGUF" + bytes(8 * 1024 * 1024 - 4)
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp, "model.gguf")
            report = Mock()
            for known_size in (True, False):
                with self.subTest(known_size=known_size):
                    stream = io.BytesIO(data)
                    if known_size:
                        stream.headers = {"Content-Length": str(len(data))}
                    w.update(open_model=Mock(return_value=stream), status=report)
                    report.reset_mock()
                    source = {"url": "https://example.org/model.gguf"}
                    w["stage_files"]("download", [(path, source)])
                    self.assertEqual(source["size"], len(data))
                    update = report.call_args_list[1].kwargs
                    self.assertIn("4.19", update["message"])
                    self.assertEqual(update["progress"], 0.5 if known_size else None)
                    path.unlink()

    @patch("time.sleep")
    def test_retry_restore_and_repair(self, _sleep):
        w = worker("llama-cpp")
        content = b"GGUFtest-data"
        source = dict(url="https://example.org/model.gguf", size=len(content),
                      sha256=hashlib.sha256(content).hexdigest())
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            target = root / "model.gguf"
            fetch = Mock(side_effect=[io.BytesIO(b"GGUF"), io.BytesIO(content), io.BytesIO(content)])
            w.update(DRIVE_ROOT=root, DRIVE_CACHE=True, open_model=fetch, STATUS_FILE=str(root / "status.json"))
            w["stage_file"](target, **source)
            self.assertEqual(fetch.call_count, 2)
            cache = next((root / "ColabStudio/models").rglob("*.gguf"))
            target.unlink()
            w["stage_file"](target, **source)
            self.assertEqual(fetch.call_count, 2)
            self.assertEqual(target.read_bytes(), content)
            cache.write_bytes(b"x" * len(content))
            target.unlink()
            w["stage_file"](target, **source)
            self.assertEqual(cache.read_bytes(), content)
            self.assertEqual(fetch.call_count, 3)
            self.assertFalse(list(root.rglob("*.part")))
            with self.assertRaises(ValueError):
                w["stage_file"](target, drive_source="../outside.gguf")

    def test_shards_must_share_a_stem(self):
        w = worker("llama-cpp")
        first = "A-UD-Q3_K_XL-00001-of-00002.gguf"
        other = "B-UD-Q3_K_XL-00002-of-00002.gguf"
        self.assertEqual(w["group"]([(first, 100), (other, 50)])[0], [])
        second = first.replace("00001", "00002")
        variants, _ = w["group"]([(second, 50), (first, 100)])
        self.assertEqual(variants, [{"quant": "UD-Q3_K_XL", "size": 150, "files": [first, second]}])

    def test_worker_exit_preserves_new_pid(self):
        for name in ["comfyui", "llama-cpp", "ollama", "vllm"]:
            with self.subTest(plugin=name), tempfile.TemporaryDirectory() as tmp:
                w = worker(name)
                pid = Path(tmp, "model.pid")
                w["PID_FILE"] = str(pid)
                process = Mock(pid=43)
                process.poll.return_value = 0
                w["publish_server"](process)
                self.assertEqual(pid.read_text().strip(), "43")
                pid.write_text("44")
                w["stop_server"]()
                self.assertEqual(pid.read_text(), "44")

    def test_catalog_graphs_match_worker_assets(self):
        catalog = json.loads((PLUGINS.parent / "internal/catalog/catalog.json").read_bytes())
        for template in catalog:
            if template["pluginId"] != "comfyui":
                continue
            inputs = template["inputs"]
            models = json.loads(inputs["models_json"])
            names = {Path(item["path"]).name for item in models}
            for key, mapping, setting in [("workflow", "mapping", "workflow_json"),
                                          ("editWorkflow", "editMapping", "edit_workflow_json")]:
                graph = template[key]
                self.assertEqual(graph, json.loads(inputs[setting]))
                for value in template[mapping].values():
                    node, field = value.split(".", 1)
                    self.assertIn(field, graph[node]["inputs"])
                for node in graph.values():
                    for field, value in node["inputs"].items():
                        if field in ("unet_name", "clip_name", "vae_name", "lora_name"):
                            self.assertIn(value, names)
                        if isinstance(value, list):
                            self.assertIn(value[0], graph)


if __name__ == "__main__":
    unittest.main()
