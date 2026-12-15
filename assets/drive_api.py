"""Drive v3 access on the console host. OAuth credentials stay in the account helper."""

import hashlib
import json
import re
import secrets
import time
from collections import defaultdict
from datetime import datetime
from pathlib import PurePosixPath
from urllib.parse import quote, unquote, urlsplit

import requests

API = "https://www.googleapis.com/drive/v3"
UPLOAD = "https://www.googleapis.com/upload/drive/v3/files"
TOKEN = "https://oauth2.googleapis.com/token"
SCOPE = "https://www.googleapis.com/auth/drive"
FOLDER = "application/vnd.google-apps.folder"
CLIENT_KEY = "drive-web-client"
DIRECTORIES = ("models", "workflows", "outputs", ".pins")
FIELDS = "id,name,mimeType,size,modifiedTime,sha256Checksum,md5Checksum,parents,version,ownedByMe"


class DriveError(Exception):
    pass


def google_error(response):
    if response.status_code == 401:
        return "Google 登录已过期，请重新授权。"
    if response.status_code == 403:
        return "Google 拒绝了请求，请检查 Drive API 是否已启用、授权范围和可用空间。"
    if response.status_code in (404, 412):
        return "Drive 文件已变更，请刷新后重试。"
    if response.status_code == 429:
        return "Google Drive 请求频繁，请稍后重试。"
    return f"Google Drive 请求失败（HTTP {response.status_code}），请刷新后重试。"


class Drive:
    def __init__(self, token):
        self.http = requests.Session()
        self.http.headers["Authorization"] = "Bearer " + token
        self.folders = {}
        self.files = {}
        self.pins = {}
        self.receipts = {}

    def request(self, method, url, **kwargs):
        response = self.http.request(method, url, timeout=(5, 15), allow_redirects=False, **kwargs)
        if not 200 <= response.status_code < 300:
            raise DriveError(google_error(response))
        return response

    def quota(self, email):
        about = self.request("GET", API + "/about", params={
            "fields": "user(emailAddress),storageQuota(limit,usage,usageInDriveTrash)"
        }).json()
        if not email or about.get("user", {}).get("emailAddress", "").casefold() != email.casefold():
            raise DriveError("Google Drive 与所选 Colab 账号不一致，请使用同一邮箱授权。")
        quota = about["storageQuota"]
        total = int(quota.get("limit", 0))
        used = int(quota["usage"])
        return dict(total=total, used=used, free=max(0, total - used),
                    trash=int(quota.get("usageInDriveTrash", 0)))

    def children(self, parents, root=False):
        query = " or ".join(f"'{parent}' in parents" for parent in parents)
        query = f"trashed = false and ({query})"
        if root:
            query += " and name = 'ColabStudio'"
        params = dict(q=query, spaces="drive", pageSize=1000,
                      fields=f"nextPageToken,incompleteSearch,files({FIELDS})")
        while True:
            data = self.request("GET", API + "/files", params=params).json()
            if data.get("incompleteSearch"):
                raise DriveError("Google 返回的文件列表不完整，请稍后刷新。")
            yield from data.get("files", [])
            if not data.get("nextPageToken"):
                return
            params["pageToken"] = data["nextPageToken"]

    def scan(self):
        roots = list(self.children(["root"], root=True))
        if not roots:
            return
        if len(roots) != 1 or roots[0]["mimeType"] != FOLDER or not roots[0].get("ownedByMe"):
            raise DriveError("请在「我的云端硬盘」中保留唯一且归你所有的 ColabStudio 文件夹。")
        self.folders[""] = roots[0]["id"]
        pending = {roots[0]["id"]: ""}
        seen = set()
        while pending:
            parents = {key: pending.pop(key) for key in list(pending)[:40]}
            for entry in self.children(parents):
                parent = next((parents[p] for p in entry.get("parents", []) if p in parents), None)
                name = entry["name"]
                if parent is None or not name or re.search(r"[/\\\x00-\x1f]", name):
                    continue
                if (not parent and name not in DIRECTORIES) or (parent and name.startswith(".")):
                    continue
                key = f"{parent}/{name}" if parent else name
                if key in seen:
                    raise DriveError(f"Drive 中存在同名项目「{key}」，请先在云端硬盘中重命名。")
                seen.add(key)
                if not parent and (entry["mimeType"] != FOLDER or not entry.get("ownedByMe")):
                    raise DriveError(f"请检查 ColabStudio/{name} 的目录类型和所有者。")
                if parent == ".pins":
                    self.pins[name] = entry
                elif entry["mimeType"] == FOLDER:
                    if entry.get("ownedByMe"):
                        self.folders[key] = entry["id"]
                        pending[entry["id"]] = key
                elif entry["mimeType"].startswith("application/vnd.google-apps.") or not entry.get("ownedByMe"):
                    continue
                elif name.endswith(".sha256"):
                    self.receipts[key[:-7]] = entry
                elif not name.endswith((".part", ".incomplete")):
                    self.files[key] = entry

    def folder(self, name):
        if name not in self.folders:
            parent = self.folder("") if name else "root"
            body = {"name": name or "ColabStudio", "parents": [parent], "mimeType": FOLDER}
            result = self.request("POST", API + "/files", json=body).json()
            self.folders[name] = result["id"]
        return self.folders[name]

    def inventory(self):
        rows = []
        hashes = defaultdict(list)
        for key, entry in self.files.items():
            item = dict(path=key, id=entry["id"], version=entry["version"], size=int(entry["size"]),
                        modified=modified(entry), pinned=pin_name(key) in self.pins)
            digest = entry.get("sha256Checksum") or entry.get("md5Checksum")
            if digest and item["size"]:
                hashes[(item["size"], digest)].append(item)
            rows.append(item)
        for group in hashes.values():
            if len(group) > 1:
                for item in group:
                    item["duplicate"] = True
        return sorted(rows, key=lambda row: -row["size"])

    def trash(self, entry):
        file_url = API + "/files/" + quote(entry["id"], safe="")
        current = self.request("GET", file_url, params={"fields": "version,parents,trashed"})
        data = current.json()
        if data["version"] != entry["version"] or data.get("trashed") or data["parents"] != entry["parents"]:
            raise DriveError("文件已变更，请刷新清单后重试。")
        headers = {"If-Match": current.headers["ETag"]} if "ETag" in current.headers else {}
        self.request("PATCH", file_url, json={"trashed": True}, headers=headers)

    def update(self, action, req):
        selected = req.get("selection") or []
        if not selected or action == "pin" and len(selected) != 1:
            raise DriveError("请选择 Drive 文件。")
        days = req.get("days", 0)
        if action == "expire" and not 1 <= days <= 3650:
            raise DriveError("请选择有效的过期天数。")
        keys = set()
        for item in selected:
            key = item["path"]
            entry = self.files.get(key)
            if not entry or entry["id"] != item["id"] or entry["version"] != item["version"]:
                raise DriveError("文件已变更，请刷新清单后重试。")
            if action != "pin" and pin_name(key) in self.pins:
                raise DriveError("请先取消固定，再清理文件。")
            if action == "expire" and (not key.startswith("models/") or modified(entry) >= time.time() - days * 86400):
                raise DriveError("过期文件已变化，请刷新后再操作。")
            keys.add(key)
        for key in keys:
            marker = pin_name(key)
            if action == "pin":
                if req["pinned"] and marker not in self.pins:
                    body = {"name": marker, "parents": [self.folder(".pins")], "mimeType": "application/octet-stream"}
                    self.request("POST", API + "/files", json=body)
                    self.pins[marker] = body
                elif not req["pinned"] and marker in self.pins:
                    existing = self.pins[marker]
                    if (not existing.get("ownedByMe") or existing.get("size", "0") != "0"
                            or existing["mimeType"].startswith("application/vnd.google-apps.")):
                        raise DriveError("固定标记异常，请检查 Drive 中的 .pins 目录。")
                    self.trash(existing)
                    del self.pins[marker]
                continue
            self.trash(self.files[key])
            del self.files[key]
            receipt = self.receipts.get(key)
            if receipt and int(receipt.get("size", 0)) in (129, 130, 131):
                url = API + "/files/" + quote(receipt["id"], safe="")
                with self.request("GET", url, params={"alt": "media"}, stream=True) as response:
                    if re.fullmatch(rb"[a-f0-9]{64} [a-f0-9]{64}\s*", response.raw.read(257)):
                        self.trash(receipt)

    def upload_workflow(self, name, workflow):
        if (not name.lower().endswith(".json") or name.startswith(".") or re.search(r"[/\\\x00-\x1f]", name)
                or not isinstance(workflow, dict)):
            raise DriveError("请选择 JSON 格式的工作流文件。")
        raw = json.dumps(workflow, ensure_ascii=False, separators=(",", ":")).encode()
        if len(raw) > 2 << 20:
            raise DriveError("工作流文件请控制在 2 MiB 以内。")
        if "workflows/" + name in self.files:
            name = PurePosixPath(name).stem + "-" + secrets.token_hex(5) + ".json"
        info = json.dumps({"name": name, "parents": [self.folder("workflows")]}).encode()
        boundary = secrets.token_hex(20)
        part = f"--{boundary}\r\nContent-Type: application/json; charset=UTF-8\r\n\r\n".encode()
        body = part + info + b"\r\n" + part + raw + f"\r\n--{boundary}--\r\n".encode()
        self.request("POST", UPLOAD, params={"uploadType": "multipart"}, data=body,
                     headers={"Content-Type": f"multipart/related; boundary={boundary}"})
        return "workflows/" + name


def modified(entry):
    return int(datetime.fromisoformat(entry["modifiedTime"].replace("Z", "+00:00")).timestamp())


def pin_name(key):
    return hashlib.sha256(key.encode()).hexdigest()


def gguf_names(filename):
    match = re.search(r"-\d{5}-of-(\d{5})\.gguf$", filename, re.I)
    if not match:
        return [filename]
    count = int(match[1])
    if not 1 <= count <= 1000:
        raise DriveError("请检查 GGUF 分片数量。")
    return [filename[:-20] + f"-{index:05d}-of-{count:05d}" + filename[-5:] for index in range(1, count + 1)]


def model_parts(model):
    primary = {k: model.get(k, "") for k in ("filename", "drive_source", "model_url")}
    if model["pluginId"] == "llama-cpp":
        direct = primary["drive_source"]
        url = primary["model_url"]
        if direct:
            return [{"drive_source": name} for name in gguf_names(direct)]
        if url:
            parts = urlsplit(url)
            names = gguf_names(unquote(parts.path.split("/")[-1]))
            if len(names) == 1:
                return [primary]
            return [{"model_url": parts._replace(path=parts.path.rsplit("/", 1)[0] + "/" + quote(name)).geturl()}
                    for name in names]
        if not primary["filename"]:
            raise DriveError("请先选择具体的 GGUF 量化文件，再检查缓存。")
        return [{"filename": name} for name in gguf_names(primary["filename"])]
    if model["pluginId"] != "comfyui":
        raise DriveError("请使用 llama.cpp 或 ComfyUI 模板。")
    try:
        models = json.loads(model.get("models_json") or "[]")
        loras = json.loads(model.get("loras_json") or "[]")
        if not isinstance(models, list) or not isinstance(loras, list) or not all(isinstance(i, dict) for i in models + loras):
            raise ValueError
    except ValueError:
        raise DriveError("请检查模型和 LoRA 文件列表的 JSON 格式。") from None
    primary["model_url"] = primary["model_url"] or model.get("checkpoint_url")
    if primary["model_url"] or primary["drive_source"]:
        primary["path"] = models[0].get("path", "") if models else ""
        models[:1] = [primary]
    elif not models and primary["filename"]:
        models = [primary]
    if not models and not loras:
        raise DriveError("请指定模型文件或填写模型清单。")
    return models + loras


def check_cache(model, files, vault):
    repositories = {}
    checks = {}
    for item in model_parts(model):
        size = int(item.get("size") or 0)
        digest = item.get("sha256", "")
        if item.get("drive_source"):
            key = item["drive_source"]
        elif item.get("model_url"):
            url = item["model_url"]
            name = PurePosixPath(item.get("path") or unquote(urlsplit(url).path)).name
            if model["pluginId"] == "llama-cpp" and not name.lower().endswith(".gguf"):
                name = "model.gguf"
            elif not name.lower().endswith((".safetensors", ".sft", ".ckpt", ".gguf", ".bin", ".pt", ".pth")):
                name = "model.safetensors"
            key = f"url/{hashlib.sha256(url.encode()).hexdigest()}/{name}"
        else:
            repo = item.get("repo") or model.get("repo")
            rev = item.get("revision") or (model.get("revision") if repo == model.get("repo") else "") or "main"
            name = item.get("filename") or item.get("path")
            if not name or not re.fullmatch(r"[\w.-]+/[\w.-]+", repo or "", re.ASCII):
                raise DriveError("请指定 Hugging Face 仓库和文件名。")
            if (repo, rev) not in repositories:
                headers = {}
                token = vault.kr_get(vault.VAULT_SERVICE, vault.secret_user("hf_token"))
                if token:
                    headers["Authorization"] = "Bearer " + token
                response = requests.get(f"https://huggingface.co/api/models/{repo}/revision/{quote(rev, safe='')}",
                                        params={"blobs": "true"}, headers=headers, timeout=10, allow_redirects=False)
                if response.status_code != 200:
                    raise DriveError(f"无法核对 {repo} 的版本，请检查仓库名称、版本和 HF 权限。")
                data = response.json()
                repositories[repo, rev] = data["sha"], {f["rfilename"]: f for f in data["siblings"]}
            revision, entries = repositories[repo, rev]
            metadata = entries.get(name)
            if not metadata:
                raise DriveError(f"仓库中找不到 {name}，请检查文件名。")
            size = size or metadata.get("size") or 0
            digest = digest or (metadata.get("lfs") or {}).get("sha256", "")
            key = f"hf/{repo}/{revision}/{name}"
        found = files.get("models/" + key)
        status = "missing"
        if found:
            actual = int(found["size"])
            if not actual or (size and actual != size) or (digest and found.get("sha256Checksum", digest) != digest):
                status = "mismatch"
            elif digest and found.get("sha256Checksum"):
                status = "verified"
            else:
                status = "present"
        checks[key] = dict(path=key, status=status, size=size, required=bool(item.get("drive_source")))
    return list(checks.values())


def exchange(client, req):
    if not client or client["client_id"] != req["clientId"]:
        raise DriveError("登录配置已更改，请重新授权。")
    response = requests.post(TOKEN, data={
        **client, "code": req["code"], "code_verifier": req["verifier"],
        "redirect_uri": req["redirect"], "grant_type": "authorization_code",
    }, timeout=15, allow_redirects=False)
    if response.status_code != 200:
        raise DriveError("Google 授权码已失效或客户端配置有误，请重新连接。")
    grant = response.json()
    if SCOPE not in grant.get("scope", "").split() or not grant.get("refresh_token"):
        raise DriveError("请允许 Drive 文件读写和离线访问，再重新连接。")
    Drive(grant["access_token"]).quota(req["email"])
    return json.dumps({**client, "refresh_token": grant["refresh_token"], "token_uri": TOKEN,
                       "scopes": [SCOPE]})


def run(action, req, vault):
    try:
        return dispatch(action, req, vault)
    except requests.RequestException:
        raise DriveError("连接 Google Drive 失败，请刷新清单并重试。") from None


def dispatch(action, req, vault):
    service = vault.VAULT_SERVICE
    if action == "configure":
        web = req["client"].get("web") if isinstance(req["client"], dict) else None
        if not isinstance(web, dict):
            raise DriveError("请导入 Google Cloud 下载的 Web 应用 OAuth 客户端 JSON。")
        client_id = web.get("client_id", "")
        secret = web.get("client_secret", "")
        if not re.fullmatch(r"[\w.-]+\.apps\.googleusercontent\.com", client_id) or not secret:
            raise DriveError("请导入 Google Cloud 下载的 Web 应用 OAuth 客户端 JSON。")
        if req["redirect"] not in web.get("redirect_uris", []):
            raise DriveError("客户端缺少本页的回调地址，请在 Google Cloud 添加后重新下载 JSON。")
        vault.kr_set_verified(service, CLIENT_KEY, json.dumps({"client_id": client_id, "client_secret": secret}))
        return {"configured": True}
    client = json.loads(vault.kr_get(service, CLIENT_KEY) or "null")
    if action == "client":
        return {"clientId": client["client_id"] if client else ""}
    account = req["accountId"]
    vault.account_user(account)
    key = "drive:" + account
    if action == "authorize":
        vault.kr_set_verified(service, key, exchange(client, req))
        return {"connected": True}
    raw = vault.kr_get(service, key)
    if action == "disconnect":
        if raw:
            vault.kr_delete(service, key)
        return {"connected": False, "configured": bool(client)}
    state = {"configured": bool(client), "connected": False}
    if not raw and action != "list":
        raise DriveError("请先在「Drive 缓存」为这个账号连接 Google Drive。")
    try:
        # The default Colab drive.file grant can read quota but cannot enumerate
        # files created via a VM mount. Never infer cache misses from it.
        credential, refreshed = vault.refreshed(raw or vault.read_account(account))
        drive = Drive(credential.token)
        state.update(drive.quota(req["email"]))
        if not raw:
            return state
        if refreshed != raw:
            vault.kr_set_verified(service, key, refreshed)
    except (vault.Fail, DriveError, requests.RequestException) as exc:
        if action != "list":
            raise DriveError("无法访问所选账号，请在「Drive 缓存」重新连接。") from None
        state["problem"] = str(exc) if isinstance(exc, DriveError) else "无法读取容量，请检查网络或重新连接 Google Drive。"
        state["reconnect"] = bool(raw)
        return state
    state["connected"] = True
    try:
        drive.scan()
    except DriveError as exc:
        if action != "list":
            raise
        state.update(connected=False, reconnect=True, problem=str(exc))
        return state
    if action == "check":
        state["checks"] = check_cache(req["model"], drive.files, vault)
        return state
    if action == "workflow":
        state["saved"] = drive.upload_workflow(req["name"], req["workflow"])
    elif action in ("pin", "delete", "expire"):
        drive.update(action, req)
    elif action != "list":
        raise DriveError("未知的 Drive 操作。")
    state["files"] = drive.inventory()
    return state
