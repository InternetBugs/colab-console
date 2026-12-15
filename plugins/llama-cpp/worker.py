#!/usr/bin/env python3
"""Colab Studio llama.cpp plugin worker (runs on the Colab VM).

Supports local vector validation via:
    python3 worker.py --fit-self-test tests/data/quant_fit_vectors.json
"""

import atexit
from contextlib import contextmanager
from functools import lru_cache
import hashlib
import http.client
import json
from pathlib import Path
import os
import re
import shlex
import signal
import socket
import struct
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

E = os.environ.get
RUN_DIR = E("PLUGIN_RUN_DIR", "/root/.colab-studio/runs/manual")
STATUS_FILE = E("PLUGIN_STATUS_FILE", os.path.join(RUN_DIR, "status.json"))
HEARTBEAT = E("PLUGIN_HEARTBEAT", "")
MODELS = "/content/models"
BIN_ROOT = "/content/llama-bin"
SERVER_LOG = os.path.join(RUN_DIR, "server.log")
FALLBACK_TAG = "b13304"
NVIDIA_LIB = "/usr/lib64-nvidia"

REPO = E("PLUGIN_INPUT_REPO", "").strip()
LAZY_MODE = E("PLUGIN_INPUT_LAZY_MODE", "auto")
QUANT = E("PLUGIN_INPUT_QUANT", "auto").strip() or "auto"
CTX = int(float(E("PLUGIN_INPUT_CTX", "0") or 0))
PORT = int(float(E("PLUGIN_INPUT_PORT", "8000") or 8000))
ALIAS = E("PLUGIN_INPUT_ALIAS", "").strip()
KV = (E("PLUGIN_INPUT_KV", "auto") or "auto").strip()
MMPROJ = (E("PLUGIN_INPUT_MMPROJ", "auto") or "auto").strip()
MTP = (E("PLUGIN_INPUT_MTP", "auto") or "auto").strip()
TAG = (E("PLUGIN_INPUT_LLAMA_TAG", "latest") or "latest").strip()
API_KEY = E("PLUGIN_INPUT_API_KEY", "")
EXTRA = E("PLUGIN_INPUT_EXTRA_ARGS", "")
HF_TOKEN = E("PLUGIN_HF_TOKEN", "")
SECRETS = [s for s in (API_KEY, HF_TOKEN) if s]

# ------------------------------------------------------------- fitting
RESERVE_MIB = 1024.0
COMPUTE_MIB = 512.0
COMPUTE_FRACTION = 0.05
BUDGET_FRACTION = 0.97
FALLBACK_KV_BYTES_PER_TOKEN = 128 * 1024
FALLBACK_CTX = 32768
MIN_AUTO_CTX = 8192
KV_FACTOR = {"f16": 1.0, "q8_0": 34.0 / 64.0, "q4_0": 18.0 / 64.0}
FULL_PRECISION = ("F16", "BF16", "F32")
LOW_BIT_PREFIXES = ("Q3", "Q2", "Q1", "IQ3", "IQ2", "IQ1", "TQ")


def is_quant_token(token):
    u = token.upper()
    if not u or not all(c.isascii() and (c.isalnum() or c == "_") for c in u):
        return False
    if u in ("F16", "F32", "BF16") or u.startswith("MXFP4"):
        return True
    for prefix in ("IQ", "TQ", "Q"):
        if u.startswith(prefix):
            rest = u[len(prefix):]
            return bool(rest) and rest[0].isdigit()
    return False


def strip_shard_suffix(stem):
    tail = stem[-15:]
    if len(stem) >= 15 and tail[0] == "-" and tail[1:6].isdigit() and tail[6:10] == "-of-" and tail[10:15].isdigit():
        return stem[:-15]
    return stem


def is_shard(path):
    base = path.rsplit("/", 1)[-1].lower()
    if not base.endswith(".gguf"):
        return False
    stem = base[:-5]
    tail = stem[-15:]
    return len(stem) >= 15 and tail[0] == "-" and tail[1:6].isdigit() and tail[6:10] == "-of-" and tail[10:15].isdigit()


def is_draft(path):
    base = path.rsplit("/", 1)[-1].lower()
    return base.startswith(("draft-", "mtp-", "dflash-")) or "-draft-" in base or "_draft_" in base or ".draft." in base


def quant_label(path):
    base = path.rsplit("/", 1)[-1]
    if not base.lower().endswith(".gguf"):
        return None
    stem = strip_shard_suffix(base[:-5])
    tokens = re.split(r"[-.]", stem)
    has_nomtp = any(t.lower() == "nomtp" for t in tokens)
    for i in range(len(tokens) - 1, -1, -1):
        if is_quant_token(tokens[i]):
            label = tokens[i].upper()
            if i > 0 and tokens[i - 1].lower() == "ud":
                label = "UD-" + label
            return ("NOMTP-" + label) if has_nomtp else label
    return None


def is_mmproj(path):
    return "mmproj" in path.rsplit("/", 1)[-1].lower()


def shard_names(path):
    if not is_shard(path):
        return [path]
    count = int(path[-10:-5])
    return [path[:-20] + "-%05d-of-%05d" % (index, count) + path[-5:] for index in range(1, count + 1)]


def group(files):
    sizes = dict(files)
    variants, mmproj = [], []
    for path, size in files:
        if not path.lower().endswith(".gguf"):
            continue
        if is_mmproj(path):
            mmproj.append((path, size))
            continue
        if is_draft(path) or (is_shard(path) and path[-19:-14] != "00001"):
            continue
        shards = shard_names(path)
        if not shards or not all(name in sizes for name in shards):
            continue
        variants.append({"quant": quant_label(path) or "GGUF", "files": shards,
                         "size": sum(sizes[name] for name in shards)})
    variants.sort(key=lambda v: (-v["size"], v["quant"]))
    return variants, mmproj


def is_low_bit(v):
    q = v["quant"]
    if q.startswith("NOMTP-"):
        q = q[6:]
    if q.startswith("UD-"):
        q = q[3:]
    return q.startswith(LOW_BIT_PREFIXES)


def estimate_mib(weights, mmproj, kv_bytes_per_token, ctx, kv):
    mib = 1024.0 * 1024.0
    w = weights / mib
    return w + mmproj / mib + kv_bytes_per_token * KV_FACTOR[kv] * ctx / mib + RESERVE_MIB + COMPUTE_MIB + COMPUTE_FRACTION * w


def ctx_ladder(inp):
    if inp["ctx"] > 0:
        return [inp["ctx"]], inp["ctx"]
    mx = inp.get("model_ctx") or FALLBACK_CTX
    ladder, c = [mx], mx
    while c // 2 >= MIN_AUTO_CTX:
        c //= 2
        ladder.append(c)
    return ladder, mx


def try_fit(v, inp, ctx, max_ctx):
    kvb = inp.get("kv_bytes_per_token") or FALLBACK_KV_BYTES_PER_TOKEN
    budget = inp["vram_mib"] * BUDGET_FRACTION
    for kv in ([inp["kv"]] if inp.get("kv") else ["f16", "q8_0"]):
        est = estimate_mib(v["size"], inp.get("mmproj_bytes", 0), kvb, ctx, kv)
        if est <= budget:
            return {
                "quant": v["quant"],
                "kv": kv,
                "ctx": ctx,
                "estimate_mib": int(est + 0.999),
                "budget_mib": int(budget),
                "ctx_reduced": ctx < max_ctx,
                "kv_reduced": not inp.get("kv") and kv != "f16",
                "files": v["files"],
            }
    return None


def fit_auto(variants, inp):
    quantised = [v for v in variants if v["quant"] not in FULL_PRECISION]
    pool = quantised or list(variants)
    normal = [v for v in pool if not is_low_bit(v)]
    ladder, max_ctx = ctx_ladder(inp)
    for tier in (normal, pool):
        for ctx in ladder:
            for v in tier:
                choice = try_fit(v, inp, ctx, max_ctx)
                if choice:
                    return choice, None
    return None, []


def fit_fixed(variants, quant, inp):
    v = next((x for x in variants if x["quant"].lower() == quant.lower()), None)
    if v is None:
        return None, None
    ladder, max_ctx = ctx_ladder(inp)
    for ctx in ladder:
        choice = try_fit(v, inp, ctx, max_ctx)
        if choice:
            return choice, None
    fitting = [w["quant"] for w in variants if any(try_fit(w, inp, c, max_ctx) for c in ladder)]
    return None, fitting


def fit_self_test(path):
    with open(path, encoding="utf-8") as fh:
        vectors = json.load(fh)
    failures = 0
    for vec in vectors:
        variants, _ = group([(p, s) for p, s in vec["files"]])
        inp = dict(vec["input"])
        if vec["quant"] == "auto":
            choice, fitting = fit_auto(variants, inp)
        else:
            choice, fitting = fit_fixed(variants, vec["quant"], inp)
        exp = vec.get("expect")
        if exp:
            got = choice and (choice["quant"], choice["kv"], choice["ctx"])
            ok = got == (exp["quant"], exp["kv"], exp["ctx"])
        else:
            got = fitting
            ok = choice is None and fitting == vec.get("expect_error_fitting")
        print("%s %s -> %s" % ("ok  " if ok else "FAIL", vec["name"], got))
        failures += 0 if ok else 1
    return 1 if failures else 0


# ------------------------------------------------------------- status

_current_stage = ["detect"]


def redact(text):
    for s in SECRETS:
        if len(s) >= 4:
            text = text.replace(s, "***")
    return text


def status(state, stage=None, message="", progress=None, outputs=None, *, log=True):
    if stage:
        _current_stage[0] = stage
    doc = {"state": state, "stage": _current_stage[0], "message": redact(message)}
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


def fail(message):
    status("failed", message=message)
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


def heartbeat_while(event, every=30):
    def loop():
        while not event.wait(every):
            touch_heartbeat()
    touch_heartbeat()
    threading.Thread(target=loop, daemon=True).start()


# ------------------------------------------------------------- helpers


def run(cmd, **kw):
    return subprocess.run(cmd, check=True, **kw)


def http_json(url, data=None, timeout=30, headers=None):
    h = {"Content-Type": "application/json", **(headers or {})}
    body = json.dumps(data).encode() if data is not None else None
    req = urllib.request.Request(url, data=body, headers=h)
    with urllib.request.urlopen(req, timeout=timeout) as r:
        return json.load(r)


def api_headers():
    return {"Authorization": "Bearer " + API_KEY} if API_KEY else {}


def gpu_info():
    try:
        out = subprocess.run(
            ["nvidia-smi", "--query-gpu=name,memory.total", "--format=csv,noheader,nounits"],
            capture_output=True,
            text=True,
            check=True,
        ).stdout.strip().splitlines()[0]
        name, mem = [x.strip() for x in out.split(",")[:2]]
        return name, int(float(mem))
    except Exception:  # noqa: BLE001
        return None, 0


def gpu_used_mib():
    try:
        out = subprocess.run(
            ["nvidia-smi", "--query-gpu=memory.used", "--format=csv,noheader,nounits"],
            capture_output=True,
            text=True,
            check=True,
        ).stdout.strip().splitlines()[0]
        return int(float(out.strip()))
    except Exception:  # noqa: BLE001
        return 0


# ------------------------------------------------------------- GGUF header

GGUF_SCALARS = {0: "<B", 1: "<b", 2: "<H", 3: "<h", 4: "<I", 5: "<i", 6: "<f", 7: "<?", 10: "<Q", 11: "<q", 12: "<d"}


class _Truncated(Exception):
    pass


def parse_gguf_metadata(data):
    pos = [0]

    def take(n):
        if pos[0] + n > len(data):
            raise _Truncated()
        b = data[pos[0]:pos[0] + n]
        pos[0] += n
        return b

    def unpack(fmt):
        return struct.unpack(fmt, take(struct.calcsize(fmt)))[0]

    def string():
        return take(unpack("<Q")).decode("utf-8", "replace")

    def value(t):
        if t in GGUF_SCALARS:
            return unpack(GGUF_SCALARS[t])
        if t == 8:
            return string()
        if t == 9:
            et, n = unpack("<I"), unpack("<Q")
            if et == 8:
                for _ in range(n):
                    string()
                return None
            if et in GGUF_SCALARS and n <= 4096:
                return [value(et) for _ in range(n)]
            take(n * struct.calcsize(GGUF_SCALARS.get(et, "<B")))
            return None
        raise _Truncated()

    meta = {}
    try:
        if take(4) != b"GGUF":
            return meta
        if unpack("<I") < 2:
            return meta
        unpack("<Q")
        count = unpack("<Q")
        for _ in range(count):
            key = string()
            meta[key] = value(unpack("<I"))
    except _Truncated:
        pass
    return meta


def kv_params(meta):
    arch = meta.get("general.architecture")
    has_mtp = any("nextn_predict_layers" in k or "mtp_num_hidden_layers" in k for k in meta)
    if not isinstance(arch, str):
        return None, None, has_mtp

    def g(name):
        return meta.get("%s.%s" % (arch, name))

    ctx = g("context_length")
    blocks, heads, kv_heads, embd = g("block_count"), g("attention.head_count"), g("attention.head_count_kv"), g("embedding_length")
    if isinstance(heads, list):
        heads = max(heads) if heads else None
    key_len = g("attention.key_length") or (embd // heads if embd and heads else None)
    val_len = g("attention.value_length") or key_len
    if not blocks or not key_len:
        return None, ctx, has_mtp
    if isinstance(kv_heads, list):
        per_layer = sum(int(h) for h in kv_heads) * (key_len + val_len)
        return per_layer * 2, ctx, has_mtp
    kv_heads = kv_heads or heads
    if not kv_heads:
        return None, ctx, has_mtp
    interval = g("full_attention_interval")
    layers = blocks // interval if isinstance(interval, int) and interval > 0 else blocks
    return layers * kv_heads * (key_len + val_len) * 2, ctx, has_mtp


def read_gguf_header(source, nbytes=16 * 1024 * 1024):
    try:
        if "drive_source" in source:
            with drive_path(source["drive_source"]).open("rb") as handle:
                return parse_gguf_metadata(handle.read(nbytes))
        if DRIVE_CACHE and source.get("cache_name"):
            cache = drive_path(source["cache_name"])
            if cache.is_file():
                with cache.open("rb") as handle:
                    return parse_gguf_metadata(handle.read(nbytes))
        with open_model(source["url"], {"Range": "bytes=0-%d" % (nbytes - 1)}) as response:
            return parse_gguf_metadata(response.read(nbytes))
    except OSError:
        return {}


# ------------------------------------------------------------- llama.cpp


def candidate_tags():
    if TAG != "latest":
        return [TAG]
    tags = []
    try:
        out = subprocess.run(
            ["git", "ls-remote", "--tags", "--refs", "https://github.com/ggml-org/llama.cpp", "b*"],
            capture_output=True,
            text=True,
            timeout=60,
        ).stdout
        nums = sorted({int(m.group(1)) for m in re.finditer(r"refs/tags/b(\d+)$", out, re.M)}, reverse=True)
        tags = ["b%d" % n for n in nums[:5]]
    except Exception:  # noqa: BLE001
        pass
    return tags + ([FALLBACK_TAG] if FALLBACK_TAG not in tags else [])


def fetch_llama(tag):
    base = "https://github.com/ggml-org/llama.cpp/releases/download/" + tag
    names = ("llama-%s-bin-ubuntu-cuda-12.8-x64.tar.gz" % tag, "cudart-llama-%s-bin-ubuntu-cuda-12.8-x64.tar.gz" % tag)
    for name in names:
        if subprocess.run(["curl", "-fsSL", "--retry", "3", "-o", os.path.join(BIN_ROOT, name), base + "/" + name]).returncode:
            return False
    for name in names:
        run(["tar", "xzf", os.path.join(BIN_ROOT, name), "-C", BIN_ROOT])
        os.remove(os.path.join(BIN_ROOT, name))
    return True


def install_llama(result):
    try:
        os.makedirs(BIN_ROOT, exist_ok=True)
        tag = None
        for cand in candidate_tags():
            if os.path.exists("%s/llama-%s/llama-server" % (BIN_ROOT, cand)) or fetch_llama(cand):
                tag = cand
                break
            print("llama.cpp %s prebuilt download failed, trying the next build" % cand, flush=True)
        if not tag:
            raise RuntimeError("no prebuilt llama.cpp build could be downloaded")
        bindir = "%s/llama-%s" % (BIN_ROOT, tag)
        if not os.path.exists(bindir + "/llama-server"):
            found = [r for r, _, fs in os.walk(BIN_ROOT) if "llama-server" in fs and tag in r]
            if not found:
                raise RuntimeError("llama-server not found after extracting %s" % tag)
            bindir = found[0]
        for r, _, fs in os.walk(BIN_ROOT):
            if "cudart" in os.path.basename(r) and tag in r:
                for f in fs:
                    if ".so" in f and not os.path.exists(os.path.join(bindir, f)):
                        run(["cp", "-a", os.path.join(r, f), os.path.join(bindir, f)])
        result["tag"], result["bindir"] = tag, bindir
    except Exception as exc:  # noqa: BLE001
        result["error"] = "installing llama.cpp failed: %s" % exc


def server_env(bindir):
    paths = [bindir, NVIDIA_LIB, os.environ.get("LD_LIBRARY_PATH", "")]
    env = {k: v for k, v in os.environ.items() if not k.startswith("PLUGIN_") or k == "PLUGIN_RUN_ID"}
    env["LD_LIBRARY_PATH"] = ":".join(p for p in paths if p)
    return env


# ------------------------------------------------------------- model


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


def direct_files():
    if DRIVE_SOURCE and MODEL_URL:
        raise ValueError("choose a single model source")
    parts = urllib.parse.urlsplit(MODEL_URL)
    original = DRIVE_SOURCE or urllib.parse.unquote(parts.path)
    name = Path(original).name
    if not name.lower().endswith(".gguf"):
        name = "model.gguf"
    if DRIVE_SOURCE:
        relative(DRIVE_SOURCE)
    files = {}
    for shard in shard_names(name):
        if DRIVE_SOURCE:
            source = Path(DRIVE_SOURCE).with_name(shard).as_posix() if is_shard(name) else DRIVE_SOURCE
            path = drive_path(source)
            if not path.is_file():
                raise ValueError("missing GGUF on Drive: " + source)
            files[shard] = {"drive_source": source, "size": path.stat().st_size}
        else:
            url = MODEL_URL
            if is_shard(name):
                url = parts._replace(path=parts.path.rsplit("/", 1)[0] + "/" + urllib.parse.quote(shard)).geturl()
            files[shard] = {"url": url}
    return files


def model_sources():
    if MODEL_URL or DRIVE_SOURCE:
        return direct_files()
    _, entries = repository(REPO, REVISION)
    if FILENAME and FILENAME not in entries:
        raise ValueError("missing GGUF: " + FILENAME)
    wanted = set(shard_names(FILENAME)) if FILENAME else None
    return {name: hf_file(REPO, REVISION, name) for name in entries
            if name.lower().endswith(".gguf") and (not wanted or name in wanted or is_mmproj(name))}


def pick_mmproj(mmproj):
    if MMPROJ == "none" or not mmproj:
        return None
    cands = [p for p, _ in mmproj]
    if MMPROJ != "auto":
        cands = [p for p in cands if MMPROJ.lower() in p.lower()]
        if not cands:
            fail("no vision projector matches %r" % MMPROJ)
    cands.sort(key=lambda p: (0 if re.search(r"[-_]f16", p.lower()) else 1 if "bf16" in p.lower() else 2, p))
    return cands[0]


def prepare_model(gpu, vram):
    sources = model_sources()
    # A custom HTTPS endpoint may not send Content-Length or support HEAD.
    if MODEL_URL:
        stage_files("download", [(inside(MODELS, name), source) for name, source in sources.items()])
    sizes = {name: spec["size"] for name, spec in sources.items()}
    variants, mmproj = group(list(sizes.items()))
    if not variants:
        fail("no complete GGUF model found, check the shard filenames")
    mm_file = pick_mmproj(mmproj)
    selected = next((v for v in variants if v["quant"].lower() == QUANT.lower()), variants[-1])
    first = selected["files"][0]
    if MODEL_URL:
        with inside(MODELS, first).open("rb") as handle:
            gguf = parse_gguf_metadata(handle.read(16 * 1024 * 1024))
    else:
        gguf = read_gguf_header(sources[first])
    # Only Unsloth's Qwen4 layout puts the entire Engram table in a separate shard.
    if LAZY_MODE != "off":
        for variant in variants:
            shards = variant["files"]
            if (len(shards) == 2 and Path(shards[0]).name.lower().startswith("qwen4-35b-a3b-")
                    and sizes[shards[1]] == 11_520_258_240):
                variant["size"] = sizes[shards[0]]
    choice = plan(variants, sizes.get(mm_file, 0), vram, gguf) if gpu else cpu_plan(variants)
    status("running", "plan", "%s, KV %s, context %d (%s)" % (choice["quant"], choice["kv"], choice["ctx"], choice["reason"]))
    if not MODEL_URL:
        files = choice["files"] + ([mm_file] if mm_file else [])
        stage_files("download", [(inside(MODELS, name), sources[name]) for name in files])
    return choice, mm_file, gguf


# ------------------------------------------------------------- server

_server = [None]


def port_busy(port):
    with socket.socket() as s:
        s.settimeout(1)
        return s.connect_ex(("127.0.0.1", port)) == 0


def start_server(bindir, model, mm, alias, ctx, kv, mtp):
    cmd = [
        bindir + "/llama-server",
        "-m", model,
        "-c", str(ctx),
        "-np", "1",
        "-ngl", "999",
        "-fa", "on",
        "--jinja",
        "--alias", alias,
        "--cache-type-k", kv,
        "--cache-type-v", kv,
        "--host", "127.0.0.1",
        "--port", str(PORT),
    ]
    if LAZY_MODE != "auto":
        cmd += ["--lazy-mode", LAZY_MODE]
    if LAZY_MODE == "on":
        cmd += ["--load-mode", "mmap"]
    if mm:
        cmd += ["--mmproj", mm]
    if mtp:
        cmd += ["--spec-type", "draft-mtp"]
    if API_KEY:
        cmd += ["--api-key", API_KEY]
    cmd += shlex.split(EXTRA)
    with open(os.path.join(RUN_DIR, "server.cmd"), "w") as fh:
        fh.write(redact(shlex.join(cmd)) + "\n")
    p = subprocess.Popen(
        cmd,
        env=server_env(bindir),
        stdout=open(SERVER_LOG, "w"),
        stderr=subprocess.STDOUT,
        stdin=subprocess.DEVNULL,
        start_new_session=True,
    )
    publish_server(p)
    return p


def wait_healthy(p, timeout=1200):
    t0 = time.time()
    while time.time() - t0 < timeout:
        if p.poll() is not None:
            return False
        try:
            if http_json("http://127.0.0.1:%d/health" % PORT, timeout=5).get("status") == "ok":
                return True
        except Exception:  # noqa: BLE001
            pass
        touch_heartbeat()
        time.sleep(3)
    p.kill()
    return False


def log_tail(n=6):
    try:
        with open(SERVER_LOG, errors="replace") as fh:
            return redact(" | ".join(line.strip() for line in fh.readlines()[-n:]))
    except OSError:
        return ""


def chat(max_tokens, content):
    return http_json(
        "http://127.0.0.1:%d/v1/chat/completions" % PORT,
        {"messages": [{"role": "user", "content": content}], "max_tokens": max_tokens},
        timeout=900,
        headers=api_headers(),
    )


def default_alias():
    name = REPO.rsplit("/", 1)[-1]
    name = re.sub(r"[-_]gguf$", "", name, flags=re.I)
    if "_" in name:
        name = name.split("_", 1)[1]
    return name.lower()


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


def monitor():
    while True:
        time.sleep(30)
        p = _server[0]
        if p is not None and p.poll() is not None:
            fail("llama-server exited: %s" % log_tail())
        try:
            slots = http_json("http://127.0.0.1:%d/slots" % PORT, timeout=10, headers=api_headers())
            if isinstance(slots, list) and any(s.get("is_processing") for s in slots if isinstance(s, dict)):
                touch_heartbeat()
        except Exception:  # noqa: BLE001
            pass


# ------------------------------------------------------------- main


def plan(variants, mmproj_bytes, vram, gguf):
    kvb, model_ctx, _ = kv_params(gguf)
    inp = {
        "vram_mib": vram,
        "ctx": CTX,
        "model_ctx": model_ctx,
        "kv_bytes_per_token": kvb,
        "mmproj_bytes": mmproj_bytes,
        "kv": None if KV == "auto" else KV,
    }
    if QUANT.lower() == "auto":
        choice, _ = fit_auto(variants, inp)
        if not choice:
            fail("no quantisation of %s fits in %d MiB of GPU memory" % (REPO, vram))
    else:
        choice, fitting = fit_fixed(variants, QUANT, inp)
        if choice is None and fitting is None:
            fail("%s has no %s files; available: %s" % (REPO, QUANT, ", ".join(v["quant"] for v in variants) or "none"))
        if choice is None:
            fail("%s does not fit in %d MiB; quantisations that would fit: %s" % (QUANT, vram, ", ".join(fitting) or "none"))
    reasons = ["estimated %d of %d MiB" % (choice["estimate_mib"], choice["budget_mib"])]
    if choice["kv_reduced"]:
        reasons.append("KV cache quantised to fit")
    if choice["ctx_reduced"]:
        reasons.append("context reduced to %d to fit" % choice["ctx"])
    if kvb is None:
        reasons.append("model header unavailable, conservative KV estimate")
    choice["reason"] = "; ".join(reasons)
    return choice


def cpu_plan(variants):
    normal = [v for v in variants if v["quant"] not in FULL_PRECISION and not is_low_bit(v)] or variants
    if QUANT.lower() == "auto":
        v = next((x for x in normal if x["quant"] == "Q4_K_M"), normal[-1])
    else:
        v = next((x for x in variants if x["quant"].lower() == QUANT.lower()), None)
        if v is None:
            fail("%s has no %s files" % (REPO, QUANT))
    return {
        "quant": v["quant"],
        "kv": "f16" if KV == "auto" else KV,
        "ctx": CTX or 8192,
        "files": v["files"],
        "reason": "no GPU: CPU run",
        "estimate_mib": 0,
        "budget_mib": 0,
    }


def main():
    os.makedirs(RUN_DIR, exist_ok=True)
    signal.signal(signal.SIGTERM, on_sigterm)
    busy = threading.Event()
    heartbeat_while(busy)
    if not (REPO or DRIVE_SOURCE or MODEL_URL):
        fail("missing model repository")
    if PORT == 8080:
        fail("VM port 8080 belongs to Colab; choose another port")

    status("running", "detect", "checking the GPU")
    gpu, vram = gpu_info()
    status("running", "detect", "%s, %d MiB" % (gpu, vram) if gpu else "no GPU (CPU run)")

    llama = {}
    installer = threading.Thread(target=install_llama, args=(llama,), daemon=True)
    installer.start()

    status("running", "plan", "listing GGUF files")
    choice, mm_file, gguf = prepare_model(gpu, vram)
    if installer.is_alive():
        status("running", "server", "正在安装 llama.cpp")
    installer.join()
    if "error" in llama:
        fail(llama["error"])
    bindir = llama["bindir"]

    if gpu:
        out = subprocess.run(
            [bindir + "/llama-server", "--list-devices"],
            env=server_env(bindir),
            capture_output=True,
            text=True,
        ).stdout
        if "CUDA0" not in out:
            fail("llama.cpp does not see the GPU (check %s/libcuda.so.1): %s" % (NVIDIA_LIB, out.strip()[-200:]))

    model = os.path.join(MODELS, choice["files"][0])
    mm = os.path.join(MODELS, mm_file) if mm_file else None
    alias = ALIAS or (Path(model).stem if MODEL_URL or DRIVE_SOURCE else default_alias())
    kv_opts = [choice["kv"]] + (["q8_0"] if KV == "auto" and choice["kv"] == "f16" else [])
    local_meta = {}
    try:
        with open(model, "rb") as fh:
            local_meta = parse_gguf_metadata(fh.read(4 * 1024 * 1024))
    except OSError:
        local_meta = {}
    has_mtp = kv_params(local_meta or gguf)[2]
    mtp_opts = ([True, False] if has_mtp else [False]) if MTP == "auto" else [MTP == "on"]

    if port_busy(PORT):
        fail("port %d is already in use on the VM; choose another port" % PORT)

    ok, kv, mtp = False, kv_opts[0], False
    for mtp in mtp_opts:
        for kv in kv_opts:
            status("running", "server", "starting llama-server (KV %s, MTP %s)" % (kv, "on" if mtp else "off"))
            p = start_server(bindir, model, mm, alias, choice["ctx"], kv, mtp)
            if wait_healthy(p):
                ok = True
                break
            print("start failed: %s" % log_tail(), flush=True)
            stop_server()
        if ok:
            break
    if not ok:
        fail("llama-server did not start: %s" % log_tail())

    used = gpu_used_mib()
    if gpu and used < 1024:
        fail("the server is up but uses only %d MiB of GPU memory: it is running on the CPU" % used)

    status("running", "warmup", "warming up (first request triggers CUDA JIT, ~1 min)")
    try:
        chat(16, "hi")
        r = chat(256, "Introduce yourself in three sentences.")
        tps = r.get("timings", {}).get("predicted_per_second", 0)
    except Exception as exc:  # noqa: BLE001
        fail("warm-up request failed: %s" % type(exc).__name__)
    try:
        n_ctx = http_json(
            "http://127.0.0.1:%d/props" % PORT,
            timeout=10,
            headers=api_headers(),
        )["default_generation_settings"].get("n_ctx", choice["ctx"])
    except Exception:  # noqa: BLE001
        n_ctx = choice["ctx"]
    outputs = {
        "model_id": alias,
        "quant": choice["quant"],
        "file": choice["files"][0],
        "mmproj": mm_file,
        "n_ctx": n_ctx,
        "kv": kv,
        "mtp": mtp,
        "gpu": gpu,
        "vram_used_mib": gpu_used_mib(),
        "vram_total_mib": vram,
        "tok_per_s": round(tps, 1),
        "llama_cpp": llama["tag"],
        "fit_reason": choice["reason"],
        "api_path": "/v1",
    }
    busy.set()
    status(
        "ready",
        "warmup",
        "%s ready: context %s, KV %s, about %s tok/s" % (alias, n_ctx, kv, outputs["tok_per_s"]),
        progress=1.0,
        outputs=outputs,
    )
    monitor()


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "--fit-self-test":
        sys.exit(fit_self_test(sys.argv[2]))
    try:
        main()
    except SystemExit:
        raise
    except ValueError as exc:
        fail(str(exc))
    except Exception as exc:  # noqa: BLE001
        fail("worker error: %s" % type(exc).__name__)
