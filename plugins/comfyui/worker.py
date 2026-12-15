#!/usr/bin/env python3
"""Colab Studio ComfyUI plugin worker."""

import atexit
from contextlib import contextmanager
import json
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

CKPT_URL = E("PLUGIN_INPUT_CHECKPOINT_URL", "").strip()
PORT = int(float(E("PLUGIN_INPUT_PORT", "8188") or 8188))
EXTRA = E("PLUGIN_INPUT_EXTRA_ARGS", "")

_current_stage = ["detect"]
_server = [None]


def status(state, stage=None, message="", progress=None, outputs=None):
    if stage:
        _current_stage[0] = stage
    doc = {"state": state, "stage": _current_stage[0], "message": message}
    if progress is not None:
        doc["progress"] = max(0.0, min(1.0, float(progress)))
    if outputs is not None:
        doc["outputs"] = outputs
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
    if not os.path.exists(COMFY_DIR):
        subprocess.run(["git", "clone", "--depth", "1", "https://github.com/comfyanonymous/ComfyUI.git", COMFY_DIR], check=True)
    mgr_dir = os.path.join(COMFY_DIR, "custom_nodes", "ComfyUI-Manager")
    if not os.path.exists(mgr_dir):
        os.makedirs(os.path.dirname(mgr_dir), exist_ok=True)
        subprocess.run(["git", "clone", "--depth", "1", "https://github.com/ltdrdata/ComfyUI-Manager.git", mgr_dir], check=True)
    subprocess.run([sys.executable, "-m", "pip", "install", "-q", "-r", os.path.join(COMFY_DIR, "requirements.txt")], check=True)

    ckpt_name = None
    if CKPT_URL:
        status("running", "models", "downloading checkpoint", progress=0.55)
        ckpt_dir = os.path.join(COMFY_DIR, "models", "checkpoints")
        os.makedirs(ckpt_dir, exist_ok=True)
        ckpt_name = os.path.basename(urllib.parse.urlparse(CKPT_URL).path) or "model.safetensors"
        subprocess.run(["curl", "-fsSL", "-L", "-o", os.path.join(ckpt_dir, ckpt_name), CKPT_URL], check=True)
    else:
        status("running", "models", "no checkpoint URL provided, skipping download", progress=0.6)

    status("running", "serve", "starting ComfyUI on port %d" % PORT, progress=0.8)
    env = {k: v for k, v in os.environ.items() if not k.startswith("PLUGIN_") or k == "PLUGIN_RUN_ID"}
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
    except Exception as exc:
        fail("ComfyUI worker error: %s" % type(exc).__name__)
