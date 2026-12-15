#!/usr/bin/env python3
"""Colab Studio ComfyUI plugin worker."""

import atexit
from contextlib import contextmanager
from functools import lru_cache
import hashlib
import http.client
import json
from pathlib import Path
import re
import urllib.error
import os
import shlex
import signal
import subprocess
import sys
import threading
import time
import urllib.parse
import urllib.request

E = os.environ.get
RUN_DIR = E("PLUGIN_RUN_DIR", "/root/.colab-studio/runs/manual")
STATUS_FILE = E("PLUGIN_STATUS_FILE", os.path.join(RUN_DIR, "status.json"))
HEARTBEAT = E("PLUGIN_HEARTBEAT", "")
COMFY_DIR = "/content/ComfyUI"
NVIDIA_LIB = "/usr/lib64-nvidia"

HF_TOKEN = E("PLUGIN_HF_TOKEN", "")
CKPT_URL = E("PLUGIN_INPUT_CHECKPOINT_URL", "").strip()
PORT = int(float(E("PLUGIN_INPUT_PORT", "8188") or 8188))
EXTRA = E("PLUGIN_INPUT_EXTRA_ARGS", "")

_current_stage = ["detect"]
_server = [None]


def status(state, stage=None, message="", progress=None, outputs=None, *, log=True):
    if stage:
        _current_stage[0] = stage
    doc = {"state": state, "stage": _current_stage[0], "message": message}
    if progress is not None:
        doc["progress"] = max(0.0, min(1.0, float(progress)))
    if outputs is not None:
        doc["outputs"] = outputs
    if log:
        print("[%s] %s/%s: %s" % (time.strftime("%H:%M:%S"), state, doc["stage"], doc["message"]), flush=True)
    tmp = STATUS_FILE + ".tmp"
    with open(tmp, "w") as fh:
        json.dump(doc, fh)
    os.replace(tmp, STATUS_FILE)


def fail(msg):
    status("failed", message=msg)
    sys.exit(1)


def touch_heartbeat():
    if not HEARTBEAT:
        return
    try:
        os.makedirs(os.path.dirname(HEARTBEAT), exist_ok=True)
        with open(HEARTBEAT, "a"):
            pass
        os.utime(HEARTBEAT, None)
    except OSError:
        pass


def heartbeat_while(ev):
    def loop():
        while not ev.wait(30):
            touch_heartbeat()
    touch_heartbeat()
    threading.Thread(target=loop, daemon=True).start()


def gpu_info():
    try:
        out = subprocess.run(
            ["nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits"],
            capture_output=True, text=True, check=True,
        ).stdout.strip().splitlines()[0]
        name, mem = [x.strip() for x in out.split(",")[:2]]
        return name, int(float(mem))
    except Exception:
        return None, 0


# Each plugin is shipped as a single standalone script.
PID_FILE = "/content/.colab-console-model.pid"


@contextmanager
def pid_lock():
    with open(PID_FILE + ".lock", "a") as lock:
        if os.name == "posix":
            import fcntl
            fcntl.flock(lock, fcntl.LOCK_EX)
        yield


def publish_server(process):
    _server[0] = process
    tmp = PID_FILE + ".%d" % process.pid
    with open(tmp, "w") as handle:
        handle.write(str(process.pid) + "\n")
    with pid_lock():
        os.replace(tmp, PID_FILE)


def stop_server():
    process = _server[0]
    if process is None:
        return
    if process.poll() is None:
        try:
            os.killpg(process.pid, signal.SIGTERM)
            process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            os.killpg(process.pid, signal.SIGKILL)
            process.wait()
        except ProcessLookupError:
            pass
    with pid_lock():
        try:
            with open(PID_FILE) as handle:
                owner = handle.read().strip()
            if owner == str(process.pid):
                os.unlink(PID_FILE)
        except FileNotFoundError:
            pass
    _server[0] = None


atexit.register(stop_server)


def on_sigterm(*_):
    status("failed", message="stopped")
    sys.exit(143)


# Keep this block identical in both workers. Colab receives only worker.py.
DRIVE_ROOT = Path("/content/drive/MyDrive")
DRIVE_CACHE = E("PLUGIN_INPUT_DRIVE_CACHE", "").lower() in ("true", "1")
DRIVE_SOURCE = E("PLUGIN_INPUT_DRIVE_SOURCE", "").strip()
MODEL_URL = E("PLUGIN_INPUT_MODEL_URL", "").strip()
FILENAME = E("PLUGIN_INPUT_FILENAME", "").strip()
REVISION = E("PLUGIN_INPUT_REVISION", "").strip() or "main"


def relative(value):
    if not value or "\\" in value or ":" in value or any(p in ("", ".", "..") for p in value.split("/")):
        raise ValueError("expected a relative model path")
    return value


def inside(root, name):
    root = Path(root).resolve()
    path = root / relative(name)
    if not path.resolve().is_relative_to(root):
        raise ValueError("model path escapes its directory")
    return path


def drive_path(name):
    if not DRIVE_ROOT.is_dir():
        raise ValueError("mount Google Drive before using the model cache")
    return inside(DRIVE_ROOT, "ColabStudio/models/" + relative(name))


def open_model(url, headers=None):
    parts = urllib.parse.urlsplit(url)
    if parts.scheme != "https" or not parts.hostname or parts.username is not None:
        raise ValueError("model URL must use HTTPS")
    req = urllib.request.Request(url, headers=headers or {})
    if HF_TOKEN and parts.netloc == "huggingface.co":
        # Never forward HF credentials to a storage redirect or a custom host.
        req.add_unredirected_header("Authorization", "Bearer " + HF_TOKEN)
    return urllib.request.urlopen(req, timeout=120)


def retry(operation, label):
    for attempt in range(3):
        try:
            return operation()
        except urllib.error.HTTPError as exc:
            if exc.code in (401, 403):
                raise ValueError("model access denied: check the license and Hugging Face token") from None
            if exc.code == 404:
                raise ValueError("model file or revision not found: " + label) from None
            error = "HTTP %d" % exc.code
        except (OSError, http.client.HTTPException, json.JSONDecodeError) as exc:
            error = type(exc).__name__
            if type(exc) is OSError or getattr(exc, "strerror", None):
                error += ": " + str(exc.strerror or exc)
        if attempt < 2:
            print("retrying %s (%s)" % (label, error), flush=True)
            time.sleep(2 ** attempt)
    raise ValueError("transfer failed: %s (%s)" % (label, error))


@lru_cache(maxsize=32)
def repository(repo, revision):
    if not re.fullmatch(r"[\w.-]+/[\w.-]+", relative(repo), re.ASCII):
        raise ValueError("expected Hugging Face owner/repository")
    url = "https://huggingface.co/api/models/%s/revision/%s?blobs=true" % (repo, urllib.parse.quote(revision, safe=""))

    def metadata():
        with open_model(url) as response:
            data = json.load(response)
        return data["sha"], {f["rfilename"]: f for f in data["siblings"]}

    return retry(metadata, repo)


def hf_file(repo, revision, name):
    sha, entries = repository(repo, revision)
    entry = entries.get(relative(name))
    if not entry:
        raise ValueError("missing file in %s: %s" % (repo, name))
    return dict(url="https://huggingface.co/%s/resolve/%s/%s" % (repo, sha, urllib.parse.quote(name)),
                cache_name="hf/%s/%s/%s" % (repo, sha, name), size=entry.get("size", 0),
                sha256=(entry.get("lfs") or {}).get("sha256", ""))


def file_digest(handle, label, size, output=None):
    digest = hashlib.sha256()
    transferred = 0
    next_update = 0
    for block in iter(lambda: handle.read(4 * 1024 * 1024), b""):
        digest.update(block)
        if output is not None:
            output.write(block)
        transferred += len(block)
        now = time.monotonic()
        if now >= next_update or transferred == size:
            next_update = now + 2
            scale, unit = (1e9, "GB") if (size or transferred) >= 1e9 else (1e6, "MB")
            amount = f"{transferred / scale:.2f}"
            if size:
                amount += f" / {size / scale:.2f}"
            status("running", message=f"{label} · {amount} {unit}",
                   progress=transferred / size if size else None, log=False)
    return digest.hexdigest()


def receipt(path):
    try:
        digest, source = Path(str(path) + ".sha256").read_text().split()
        return digest, source
    except (FileNotFoundError, ValueError):
        return "", ""


def write_model(path, reader, expected, size, source, label):
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_name(path.name + ".%d.part" % os.getpid())
    try:
        with reader() as stream, temporary.open("wb") as output:
            length = getattr(stream, "headers", {}).get("Content-Length")
            digest = file_digest(stream, label, size or int(length or 0), output)
        written = temporary.stat().st_size
        if (not written or (size and written != size) or (length and written != int(length))
                or (expected and digest != expected)):
            raise OSError("model size or SHA-256 mismatch")
        with temporary.open("rb") as saved:
            header = saved.read(9)
        if path.suffix.lower() == ".gguf" and not header.startswith(b"GGUF"):
            raise OSError("invalid GGUF header")
        if path.suffix.lower() == ".safetensors" and (header[8:] != b"{" or int.from_bytes(header[:8], "little") + 8 > written):
            raise OSError("invalid safetensors header")
        temporary.replace(path)
        temporary.write_text(digest + " " + source + "\n")
        temporary.replace(str(path) + ".sha256")
        return digest
    finally:
        temporary.unlink(missing_ok=True)


def stage_file(path, *, url="", drive_source="", cache_name="", size=0, sha256="", position=""):
    path = Path(path)
    name = position + path.name
    if drive_source and url:
        raise ValueError("choose a single model source")
    source = hashlib.sha256((drive_source or url).encode()).hexdigest()

    def copy_file(origin, destination, expected, action):
        def copy():
            return write_model(destination, lambda: origin.open("rb"), expected,
                               size or origin.stat().st_size, source, action + name)
        retry(copy, path.name)

    cache = None
    if drive_source:
        cache = drive_path(drive_source)
        if not cache.is_file():
            raise ValueError("model missing on Drive: " + drive_source)
        size = size or cache.stat().st_size
        sha256 = sha256 or receipt(cache)[0]
        if not sha256:
            copy_file(cache, path, "", "从 Drive 读取 ")
            return path
    elif DRIVE_CACHE:
        cache = drive_path(cache_name or "url/%s/%s" % (source, path.name))
    if not sha256:
        for candidate in (cache, path):
            if candidate and candidate.is_file():
                stored, origin = receipt(candidate)
                if origin == source:
                    sha256 = stored
                    break
    if sha256 and path.is_file() and (not size or path.stat().st_size == size):
        with path.open("rb") as stream:
            if file_digest(stream, "校验 " + name, path.stat().st_size) == sha256:
                if cache is None or drive_source:
                    return path
                if cache.is_file() and cache.stat().st_size == path.stat().st_size:
                    with cache.open("rb") as stream:
                        if file_digest(stream, "校验 Drive 缓存 " + name, cache.stat().st_size) == sha256:
                            return path
                copy_file(path, cache, sha256, "写入 Drive ")
                return path
    if cache and cache.is_file() and sha256:
        try:
            copy_file(cache, path, sha256, "从 Drive 读取 ")
            return path
        except ValueError:
            if drive_source:
                raise
    digest = retry(lambda: write_model(path, lambda: open_model(url), sha256, size, source, "下载 " + name), path.name)
    if cache:
        copy_file(path, cache, digest, "写入 Drive ")
    return path


def stage_files(stage, files):
    for index, (path, source) in enumerate(files, 1):
        position = f"({index}/{len(files)}) " if len(files) > 1 else ""
        status("running", stage, "准备 " + position + path.name)
        stage_file(path, position=position, **source)
        if not source.get("size"):
            source["size"] = path.stat().st_size


# End standalone model transfer.


REPO = E("PLUGIN_INPUT_REPO", "").strip()
COMFY_REVISION = E("PLUGIN_INPUT_COMFY_REVISION", "").strip() or "d165b10a4d38dd71a2e3202429fe8ce187b2cfb5"
MANAGER_REVISION = "cdac2620c0bf8d2622782f4fd3115c005372cbb2"


def array_input(key):
    data = json.loads(E("PLUGIN_INPUT_" + key, "") or "[]")
    if not isinstance(data, list):
        raise ValueError(key + " must be a JSON array")
    return data


def checkout(repo, revision, directory, env):
    if not re.fullmatch(r"[a-fA-F0-9]{40}", revision):
        raise ValueError("provide a full git commit SHA for " + directory.name)
    if not re.fullmatch(r"https://[\w.-]+/[\w./-]+", repo):
        raise ValueError("provide an HTTPS git repository")
    if directory.exists() and not (directory / ".git").is_dir():
        raise ValueError("expected a git checkout: " + directory.name)
    directory.mkdir(parents=True, exist_ok=True)

    def git(*args, check=True):
        return subprocess.run(["git", *args], cwd=directory, env=env, check=check,
                              stdout=subprocess.PIPE, text=True)

    if not (directory / ".git").exists():
        git("init", "-q")
        git("remote", "add", "origin", repo)
    head = git("rev-parse", "--verify", "--quiet", "HEAD", check=False)
    if head.stdout.strip() != revision:
        git("fetch", "--depth=1", repo, revision)
        git("checkout", "--detach", revision)


def install_comfy(env):
    root = Path(COMFY_DIR)
    checkout("https://github.com/Comfy-Org/ComfyUI.git", COMFY_REVISION, root, env)
    args = [sys.executable, "-m", "pip", "install", "-q", "-r", str(root / "requirements.txt")]
    nodes = [{"repo": "https://github.com/Comfy-Org/ComfyUI-Manager.git", "revision": MANAGER_REVISION}]
    nodes.extend(array_input("CUSTOM_NODES_JSON"))
    for node in nodes:
        repo = node["repo"]
        name = repo.rstrip("/").rsplit("/", 1)[-1].removesuffix(".git")
        directory = inside(root / "custom_nodes", name)
        checkout(repo, node["revision"], directory, env)
        requirements = node.get("requirements", "requirements.txt")
        if requirements:
            file = inside(directory, requirements)
            if file.is_file() or "requirements" in node:
                args.extend(["-r", str(file)])
    dependencies = array_input("REQUIREMENTS_JSON")
    if dependencies:
        args.extend(["--", *dependencies])
    subprocess.run(args, check=True, env=env)


def restore_workflows():
    for key, name in [("WORKFLOW_JSON", "Colab Console"), ("EDIT_WORKFLOW_JSON", "Colab Console Edit")]:
        raw = E("PLUGIN_INPUT_" + key, "").strip()
        if not raw:
            continue
        data = json.loads(raw)
        if not isinstance(data, dict) or not data:
            raise ValueError(key + " must be a workflow object")
        folder = Path(COMFY_DIR, "user/default/workflows")
        folder.mkdir(parents=True, exist_ok=True)
        temporary = folder / (name + ".%d.tmp" % os.getpid())
        temporary.write_text(json.dumps(data), encoding="utf-8")
        temporary.replace(folder / (name + ".json"))


def checkpoint():
    url = MODEL_URL or CKPT_URL
    if url or DRIVE_SOURCE:
        return {"model_url": url, "drive_source": DRIVE_SOURCE}
    if REPO:
        filename = FILENAME
        if not filename:
            _, entries = repository(REPO, REVISION)
            candidates = [name for name in entries if name.lower().endswith((".ckpt", ".safetensors"))]
            if len(candidates) != 1:
                raise ValueError("select a single checkpoint with filename or configure models_json")
            filename = candidates[0]
        return {"filename": filename}
    return None


def resolve_asset(item, lora=False):
    url = item.get("model_url", "")
    drive = item.get("drive_source", "")
    path = item.get("path", "")
    filename = item.get("filename") or path
    if url or drive:
        source = {"url": url, "drive_source": drive}
        basename = Path(drive or urllib.parse.unquote(urllib.parse.urlsplit(url).path)).name
    else:
        repo = item.get("repo", REPO)
        revision = item.get("revision") or (REVISION if repo == REPO else "main")
        source = hf_file(repo, revision, filename)
        basename = Path(filename).name
    for field in ("sha256", "size"):
        if item.get(field):
            if source.get(field) and source[field] != item[field]:
                raise ValueError("metadata mismatch for " + basename)
            source[field] = item[field]
    extensions = (".safetensors", ".sft", ".ckpt", ".gguf", ".bin", ".pt", ".pth")
    if not basename.lower().endswith(extensions):
        basename = "model.safetensors"
    if lora:
        path = "loras/" + (path or basename)
    elif not path:
        path = "checkpoints/" + basename
    if not path.lower().endswith(extensions):
        raise ValueError("unsupported model file extension")
    return inside(Path(COMFY_DIR, "models"), path), source


def prepare_assets():
    models = array_input("MODELS_JSON")
    if not models or MODEL_URL or DRIVE_SOURCE or CKPT_URL:
        primary = checkpoint()
        if primary and models:
            models[0] = {**primary, "path": models[0]["path"]}
        elif primary:
            models.append(primary)
    assets = [resolve_asset(item) for item in models]
    assets.extend(resolve_asset(item, lora=True) for item in array_input("LORAS_JSON"))
    if len(set(path for path, _ in assets)) != len(assets):
        raise ValueError("duplicate model destination")
    stage_files("models", assets)
    status("running", "models", "正在准备工作流")
    restore_workflows()
    return assets[0][0].name if models else None


def main():
    os.makedirs(RUN_DIR, exist_ok=True)
    signal.signal(signal.SIGTERM, on_sigterm)
    busy = threading.Event()
    heartbeat_while(busy)

    if PORT == 8080:
        fail("VM port 8080 belongs to Colab; choose another port")

    status("running", "detect", "checking GPU")
    gpu, vram = gpu_info()
    status("running", "detect", "%s (%d MiB)" % (gpu, vram) if gpu else "CPU mode")

    status("running", "install", "cloning ComfyUI & ComfyUI-Manager", progress=0.2)
    env = {k: v for k, v in os.environ.items() if not k.startswith("PLUGIN_") or k == "PLUGIN_RUN_ID"}
    install_comfy(env)
    ckpt_name = prepare_assets()
    status("running", "serve", "starting ComfyUI on port %d" % PORT, progress=0.8)
    env["LD_LIBRARY_PATH"] = "%s:%s" % (NVIDIA_LIB, env.get("LD_LIBRARY_PATH", ""))

    cmd = [sys.executable, os.path.join(COMFY_DIR, "main.py"), "--listen", "127.0.0.1", "--port", str(PORT)]
    cmd += shlex.split(EXTRA)
    srv_log = open(os.path.join(RUN_DIR, "comfyui.log"), "w")
    p = subprocess.Popen(cmd, cwd=COMFY_DIR, env=env, stdout=srv_log, stderr=subprocess.STDOUT,
                         stdin=subprocess.DEVNULL, start_new_session=True)
    publish_server(p)

    deadline = time.time() + 180
    while time.time() < deadline:
        if p.poll() is not None:
            fail("ComfyUI exited unexpectedly")
        try:
            with urllib.request.urlopen("http://127.0.0.1:%d/system_stats" % PORT, timeout=5) as r:
                if r.status == 200:
                    break
        except Exception:
            pass
        time.sleep(2)
    else:
        fail("ComfyUI did not become healthy")

    outputs = {
        "gpu": gpu,
        "vram_total_mib": vram,
        "checkpoint": ckpt_name,
        "port": PORT,
    }
    busy.set()
    status("ready", "serve", "ComfyUI ready on port %d" % PORT, progress=1.0, outputs=outputs)

    while True:
        time.sleep(30)
        if p.poll() is not None:
            fail("ComfyUI exited")


if __name__ == "__main__":
    try:
        main()
    except SystemExit:
        raise
    except ValueError as exc:
        fail(str(exc))
    except Exception as exc:
        fail("ComfyUI worker error: %s" % type(exc).__name__)
