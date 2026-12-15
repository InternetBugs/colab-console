"""Manage only ColabStudio files on the mounted Drive, inside the runtime."""

import hashlib
import json
import os
import re
import shutil
import tempfile
import time
from collections import defaultdict
from pathlib import Path

MOUNT = Path("/content/drive")
ROOT = MOUNT / "MyDrive" / "ColabStudio"
FOLDERS = ("models", "workflows", "outputs")


def receipt(file):
    sidecar = Path(str(file) + ".sha256")
    if sidecar.is_symlink() or not sidecar.is_file() or sidecar.stat().st_size > 256:
        return ""
    match = re.fullmatch(r"([a-f0-9]{64}) [a-f0-9]{64}\s*", sidecar.read_text(errors="replace"))
    return match[1] if match else ""


def pin_marker(name):
    return ROOT / ".pins" / hashlib.sha256(name.encode()).hexdigest()


def inventory():
    files = {}
    for category in FOLDERS:
        for folder, dirs, names in os.walk(ROOT / category):
            dirs[:] = [d for d in dirs if not d.startswith(".")]
            for name in names:
                file = Path(folder) / name
                if name.startswith(".") or name.endswith((".sha256", ".part", ".incomplete")):
                    continue
                if file.is_symlink() or not file.is_file() or file.resolve() != file:
                    continue
                info = file.stat()
                key = file.relative_to(ROOT).as_posix()
                files[key] = dict(path=key, size=info.st_size, modified=int(info.st_mtime),
                                  pinned=pin_marker(key).exists())
    return files


def duplicates(files, verify):
    sizes = defaultdict(list)
    for item in files.values():
        if item["size"]:
            sizes[item["size"]].append(item)
    for candidates in sizes.values():
        if len(candidates) < 2:
            continue
        groups = defaultdict(list)
        for item in candidates:
            file = ROOT / item["path"]
            digest = receipt(file)
            if verify and not digest:
                sha = hashlib.sha256()
                with file.open("rb") as stream:
                    for block in iter(lambda: stream.read(4 << 20), b""):
                        sha.update(block)
                digest = sha.hexdigest()
            if digest:
                groups[digest].append(item)
            else:
                item["candidate"] = True
        for group in groups.values():
            if len(group) > 1:
                for item in group:
                    item["duplicate"] = True


def store_upload(request):
    category = request["category"]
    name = request["name"]
    if category not in ("workflows", "outputs") or Path(name).name != name or name.startswith("."):
        raise ValueError("文件名无效")
    source = Path(request["source"])
    if not re.fullmatch(r"/content/cst-export-[a-f0-9]{32}\.bin", str(source)) or source.is_symlink():
        raise ValueError("上传文件无效")
    target = ROOT / category / name
    if target.exists() or target.is_symlink():
        target = target.with_name(target.stem + "-" + source.stem[-10:] + target.suffix)
    with tempfile.NamedTemporaryFile(dir=target.parent, suffix=".part", delete=False) as temp:
        partial = Path(temp.name)
        try:
            with source.open("rb") as stream:
                shutil.copyfileobj(stream, temp)
            temp.close()
            if partial.stat().st_size != request["size"]:
                raise ValueError("上传不完整，请重试")
            partial.replace(target)
        finally:
            partial.unlink(missing_ok=True)
    return {"mounted": True, "saved": target.relative_to(ROOT).as_posix()}


def manage(request):
    if not os.path.ismount(MOUNT) or not ROOT.parent.is_dir():
        return {"mounted": False}
    for directory in (ROOT, *(ROOT / f for f in FOLDERS), ROOT / ".pins"):
        if directory.resolve() != directory:
            raise ValueError("Drive 目录包含符号链接，已停止操作")
        directory.mkdir(exist_ok=True)
    action = request["action"]
    if action == "probe":
        return {"mounted": True}
    if action == "store":
        return store_upload(request)

    files = inventory()
    if action in ("pin", "delete", "download", "expire"):
        keys = request["paths"]
        if not keys or any(key not in files for key in keys):
            raise ValueError("文件已变更，请刷新列表")
        if action == "download":
            if files[keys[0]]["size"] > 128 << 20:
                raise ValueError("文件超过 128 MiB，请直接从 Google Drive 下载")
            return {"mounted": True, "size": files[keys[0]]["size"]}
        if action == "pin":
            marker = pin_marker(keys[0])
            if request["pinned"]:
                marker.touch(exist_ok=True)
            else:
                marker.unlink(missing_ok=True)
            files[keys[0]]["pinned"] = request["pinned"]
        else:
            for key in keys:
                if files[key]["pinned"]:
                    raise ValueError("请先取消固定，再清理文件")
                if action == "expire" and (
                    not key.startswith("models/") or files[key]["modified"] >= time.time() - request["days"] * 86400
                ):
                    raise ValueError("过期文件已变化，请刷新后再操作")
            for key in set(keys):
                file = ROOT / key
                sidecar = receipt(file)
                file.unlink()
                if sidecar:
                    Path(str(file) + ".sha256").unlink(missing_ok=True)
                del files[key]
    duplicates(files, action == "verify")
    disk = shutil.disk_usage(MOUNT)
    return dict(mounted=True, total=disk.total, free=disk.free,
                files=sorted(files.values(), key=lambda item: -item["size"]))


try:
    result = manage(payload)
except ValueError as error:
    result = {"error": str(error)}
except OSError:
    result = {"error": "Drive 文件操作失败，请检查空间和权限，刷新列表后重试"}
print("__CST_JSON__ " + json.dumps(result))
