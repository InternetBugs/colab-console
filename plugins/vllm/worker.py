#!/usr/bin/env python3
"""Colab Studio vLLM plugin worker."""

import atexit
from contextlib import contextmanager
import json
import os
import shlex
import shutil
import signal
import subprocess
import sys
import threading
import time
import urllib.request

E = os.environ.get
RUN_DIR = E("PLUGIN_RUN_DIR", "/root/.colab-studio/runs/manual")
STATUS_FILE = E("PLUGIN_STATUS_FILE", os.path.join(RUN_DIR, "status.json"))
HEARTBEAT = E("PLUGIN_HEARTBEAT", "")
NVIDIA_LIB = "/usr/lib64-nvidia"

MODEL = E("PLUGIN_INPUT_MODEL", "Qwen/Qwen3-8B").strip()
QUANT = E("PLUGIN_INPUT_QUANTIZATION", "auto").strip()
MAX_LEN = int(float(E("PLUGIN_INPUT_MAX_MODEL_LEN", "8192") or 8192))
UTIL = int(float(E("PLUGIN_INPUT_GPU_MEM_UTIL", "92") or 92))
PORT = int(float(E("PLUGIN_INPUT_PORT", "8000") or 8000))
API_KEY = E("PLUGIN_INPUT_API_KEY", "")
EXTRA = E("PLUGIN_INPUT_EXTRA_ARGS", "")
HF_TOKEN = E("PLUGIN_HF_TOKEN", "")
SECRETS = [s for s in (API_KEY, HF_TOKEN) if s]

_current_stage = ["detect"]
_server = [None]


def redact(text):
    for s in SECRETS:
        if len(s) >= 4:
            text = text.replace(s, "***")
    return text


def status(state, stage=None, message="", progress=None, outputs=None):
    if stage:
        _current_stage[0] = stage
    doc = {"state": state, "stage": _current_stage[0], "message": redact(message)}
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


def gpu_used_mib():
    try:
        out = subprocess.run(
            ["nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader,nounits"],
            capture_output=True, text=True, check=True,
        ).stdout.strip().splitlines()[0]
        return int(float(out.strip()))
    except Exception:
        return 0


def http_json(url, data=None, timeout=30, headers=None):
    h = {"Content-Type": "application/json", **(headers or {})}
    body = json.dumps(data).encode() if data is not None else None
    req = urllib.request.Request(url, data=body, headers=h)
    with urllib.request.urlopen(req, timeout=timeout) as r:
        raw = r.read().decode("utf-8", "replace")
        return json.loads(raw) if raw.strip() else {}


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

    if not MODEL:
        fail("missing model id")
    if PORT == 8080:
        fail("VM port 8080 belongs to Colab; choose another port")

    status("running", "detect", "checking GPU")
    gpu, vram = gpu_info()
    if not gpu:
        fail("vLLM requires a CUDA GPU runtime")
    status("running", "detect", "%s (%d MiB)" % (gpu, vram))

    status("running", "install", "installing vllm")
    if subprocess.run([sys.executable, "-c", "import vllm"], capture_output=True).returncode != 0:
        if shutil.which("uv"):
            subprocess.run(["uv", "pip", "install", "--system", "-q", "vllm"], check=True)
        else:
            subprocess.run([sys.executable, "-m", "pip", "install", "-q", "vllm"], check=True)

    env = {k: v for k, v in os.environ.items() if not k.startswith("PLUGIN_") or k == "PLUGIN_RUN_ID"}
    env["LD_LIBRARY_PATH"] = "%s:%s" % (NVIDIA_LIB, env.get("LD_LIBRARY_PATH", ""))
    if HF_TOKEN:
        env["HF_TOKEN"] = HF_TOKEN

    cmd = [
        sys.executable, "-m", "vllm.entrypoints.openai.api_server",
        "--model", MODEL,
        "--host", "127.0.0.1",
        "--port", str(PORT),
        "--max-model-len", str(MAX_LEN),
        "--gpu-memory-utilization", "%.2f" % (UTIL / 100.0),
        "--trust-remote-code",
    ]
    if QUANT not in ("auto", "none", ""):
        cmd += ["--quantization", QUANT]
    if API_KEY:
        cmd += ["--api-key", API_KEY]
    cmd += shlex.split(EXTRA)

    status("running", "serve", "starting vLLM for %s" % MODEL, progress=0.4)
    srv_log = open(os.path.join(RUN_DIR, "vllm.log"), "w")
    p = subprocess.Popen(cmd, env=env, stdout=srv_log, stderr=subprocess.STDOUT,
                         stdin=subprocess.DEVNULL, start_new_session=True)
    publish_server(p)

    deadline = time.time() + 1200
    while time.time() < deadline:
        if p.poll() is not None:
            fail("vLLM server exited")
        try:
            req = urllib.request.Request("http://127.0.0.1:%d/health" % PORT)
            with urllib.request.urlopen(req, timeout=5) as r:
                if r.status == 200:
                    break
        except Exception:
            pass
        time.sleep(4)
    else:
        fail("vLLM health check timed out")

    status("running", "warmup", "warming up vLLM", progress=0.9)
    hdrs = {"Authorization": "Bearer " + API_KEY} if API_KEY else {}
    t0 = time.time()
    r = http_json(
        "http://127.0.0.1:%d/v1/chat/completions" % PORT,
        {"model": MODEL, "messages": [{"role": "user", "content": "hi"}], "max_tokens": 32},
        timeout=120,
        headers=hdrs,
    )
    elapsed = max(0.1, time.time() - t0)
    tokens = (r.get("usage") or {}).get("completion_tokens") or 16
    tps = round(tokens / elapsed, 1)

    outputs = {
        "model_id": MODEL,
        "n_ctx": MAX_LEN,
        "gpu": gpu,
        "vram_used_mib": gpu_used_mib(),
        "vram_total_mib": vram,
        "tok_per_s": tps,
        "api_path": "/v1",
    }
    busy.set()
    status("ready", "warmup", "%s ready on vLLM (~%s tok/s)" % (MODEL, tps), progress=1.0, outputs=outputs)

    while True:
        time.sleep(30)
        if p.poll() is not None:
            fail("vLLM server exited")


if __name__ == "__main__":
    try:
        main()
    except SystemExit:
        raise
    except Exception as exc:
        fail("vLLM worker error: %s" % type(exc).__name__)
