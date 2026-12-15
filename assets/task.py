"""Execute exactly one request inside an existing Colab runtime."""

import base64
import http.client
import json
from pathlib import Path


def run(task):
    file = Path(task["file"])
    body = None
    headers = {}
    if task["method"] == "POST":
        try:
            body = file.read_bytes()
        finally:
            file.unlink(missing_ok=True)
        headers["Content-Type"] = task["contentType"]
    connection = http.client.HTTPConnection("127.0.0.1", task["port"], timeout=600)
    try:
        connection.request(task["method"], task["path"], body=body, headers=headers)
        response = connection.getresponse()
        content_type = response.getheader("Content-Type", "application/octet-stream")
        if content_type.lower().startswith("text/event-stream"):
            return {"error": "CLI 单次任务仅支持非流式推理"}
        data = response.read(task["limit"] + 1)
        if len(data) > task["limit"]:
            return {"error": "模型响应超过 32 MiB"}
        result = {"status": response.status, "contentType": content_type}
        if len(data) > 128 * 1024:
            with file.open("xb") as stream:
                stream.write(data)
            result["file"] = True
        else:
            result["data"] = base64.b64encode(data).decode("ascii")
        return result
    finally:
        connection.close()


try:
    result = run(payload)
except (OSError, http.client.HTTPException):
    result = {"error": "模型服务连接失败或超时，请检查部署状态"}
print("__CST_JSON__ " + json.dumps(result))
