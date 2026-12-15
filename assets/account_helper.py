#!/usr/bin/env python3
"""Colab Studio account, secret, Colab REST API & Hosted MCP helper.

Runs with the Colab CLI's own Python interpreter (which provides ``keyring``,
``google-auth``, ``requests``, and ``colab_cli.client``).

Contract: prints exactly one line ``__CST_RESULT__ <json>`` to stdout.
Google OAuth tokens and runtime proxy tokens NEVER leave this process.
"""

import json
import os
import re
import sys
import threading
import uuid

COLAB_SERVICE = "google-colab-cli"
COLAB_USER = "oauth_token"
VAULT_SERVICE = "colab-studio"
PENDING_USER = "pending-add"
NO_TOKEN_SENTINEL = '{"colab_studio_no_token": true}'
TOKENINFO_URL = "https://oauth2.googleapis.com/tokeninfo"
CCU_INFO_URL = "https://colab.research.google.com/tun/m/ccu-info"
COLAB_API_BASE = "https://colaboratory.googleapis.com/v1beta"
COLAB_MCP_URL = "https://colaboratory.googleapis.com/mcp"
XSSI_PREFIX = ")]}'\n"
LEGACY_TOKEN_PATH = os.path.expanduser("~/.config/colab-cli/token.json")
CLI_HISTORY_DIR = "~/.config/colab-cli/history"
READ_TIMEOUT_S = 30.0
MARKER = "__CST_RESULT__ "

ID_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,31}$")
ENDPOINT_RE = re.compile(r"^[A-Za-z0-9._:/-]{1,256}$")
SECRET_RE = re.compile(r"^[a-z][a-z0-9_]{0,31}$")
SESSION_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$")
MAX_SECRET_BYTES = 16384
MIN_REDACT_LEN = 4


class Fail(Exception):
    def __init__(self, kind, detail="", field=None, status=None):
        super().__init__(kind)
        self.kind = kind
        self.detail = detail
        self.field = field
        self.status = status


def emit(obj):
    sys.stdout.write(MARKER + json.dumps(obj) + "\n")
    sys.stdout.flush()


# ---------------------------------------------------------------- keyring


def _keyring():
    if sys.platform == "linux" and os.getenv("COLAB_CONSOLE_KEYRING") == "1":
        os.environ["PYTHON_KEYRING_BACKEND"] = "console_keyring.ConsoleKeyring"
    try:
        import keyring  # noqa: PLC0415
    except Exception as exc:  # noqa: BLE001
        raise Fail("keyring_unavailable", "import keyring failed (%s)" % type(exc).__name__)
    try:
        backend = keyring.get_keyring()
    except Exception as exc:  # noqa: BLE001
        raise Fail("keyring_unavailable", "no keyring backend (%s)" % type(exc).__name__)
    module = type(backend).__module__ or ""
    if module.endswith(".fail") or type(backend).__name__ == "FailKeyring":
        raise Fail("keyring_unavailable", "no usable keyring backend")
    return keyring


def _delete_error_types(keyring):
    try:
        from keyring.errors import PasswordDeleteError  # noqa: PLC0415

        return (PasswordDeleteError,)
    except Exception:  # noqa: BLE001
        return ()


def kr_get(service, user):
    keyring = _keyring()
    result = []
    errors = []

    def run():
        try:
            result.append(keyring.get_password(service, user))
        except BaseException as exc:  # noqa: BLE001
            errors.append(exc)

    thread = threading.Thread(target=run, daemon=True)
    thread.start()
    thread.join(READ_TIMEOUT_S)
    if thread.is_alive():
        raise Fail("keyring_unavailable", "keyring read timed out (locked?)")
    if errors:
        raise Fail("keyring_unavailable", "keyring read failed (%s)" % type(errors[0]).__name__)
    return result[0]


def kr_set(service, user, value):
    keyring = _keyring()
    try:
        keyring.set_password(service, user, value)
    except Exception as exc:  # noqa: BLE001
        raise Fail("keyring_unavailable", "keyring write failed (%s)" % type(exc).__name__)


def kr_delete(service, user):
    keyring = _keyring()
    ignorable = _delete_error_types(keyring)
    try:
        keyring.delete_password(service, user)
    except ignorable:
        pass
    except Exception as exc:  # noqa: BLE001
        raise Fail("keyring_unavailable", "keyring delete failed (%s)" % type(exc).__name__)


def kr_set_verified(service, user, value):
    kr_set(service, user, value)
    if kr_get(service, user) != value:
        raise Fail("keyring_unavailable", "keyring write could not be verified")


def account_user(account_id):
    if not ID_RE.match(account_id or ""):
        raise Fail("invalid_input", "invalid account id", field="account")
    return "account:" + account_id


def read_slot():
    return kr_get(COLAB_SERVICE, COLAB_USER)


def read_account(account_id):
    return kr_get(VAULT_SERVICE, account_user(account_id))


# ---------------------------------------------------------------- tokens


def parse_token(raw):
    try:
        value = json.loads(raw)
    except Exception:  # noqa: BLE001
        raise Fail("login_verification_failed", "credential is not JSON")
    if not isinstance(value, dict):
        raise Fail("login_verification_failed", "credential is not an object")
    for field in ("refresh_token", "client_id", "client_secret", "token_uri"):
        if not isinstance(value.get(field), str) or not value[field]:
            raise Fail("login_verification_failed", "credential has no %s" % field)
    return value


def same_identity(a_raw, b_raw):
    try:
        a = json.loads(a_raw)
        b = json.loads(b_raw)
    except Exception:  # noqa: BLE001
        return False
    if not isinstance(a, dict) or not isinstance(b, dict):
        return False
    rt = a.get("refresh_token")
    return (
        isinstance(rt, str)
        and bool(rt)
        and rt == b.get("refresh_token")
        and a.get("client_id") == b.get("client_id")
    )


def credentials(raw):
    from google.oauth2.credentials import Credentials  # noqa: PLC0415

    return Credentials.from_authorized_user_info(parse_token(raw))


def refreshed(raw):
    creds = credentials(raw)
    if not creds.valid:
        from google.auth.transport.requests import Request  # noqa: PLC0415

        try:
            creds.refresh(Request())
        except Exception as exc:  # noqa: BLE001
            raise Fail("login_verification_failed", "token refresh failed (%s)" % type(exc).__name__)
        return creds, creds.to_json()
    return creds, raw


def tokeninfo_email(access_token):
    import requests  # noqa: PLC0415

    try:
        response = requests.get(TOKENINFO_URL, params={"access_token": access_token}, timeout=10)
    except Exception as exc:  # noqa: BLE001
        raise Fail("http", "tokeninfo request failed (%s)" % type(exc).__name__)
    if response.status_code != 200:
        raise Fail("login_verification_failed", "tokeninfo returned HTTP %d" % response.status_code)
    try:
        email = response.json().get("email")
    except Exception:  # noqa: BLE001
        raise Fail("login_verification_failed", "tokeninfo returned invalid JSON")
    if not isinstance(email, str) or not email:
        raise Fail("login_verification_failed", "token has no verified email")
    return email


def inspect(raw):
    creds, token_json = refreshed(raw)
    if not creds.token:
        raise Fail("login_verification_failed", "no access token after refresh")
    return token_json, tokeninfo_email(creds.token)


def match_known(raw, known):
    if not raw:
        return None
    for account_id in known:
        saved = read_account(account_id)
        if saved and (saved == raw or same_identity(saved, raw)):
            return account_id
    return None


def pending_backup():
    return kr_get(VAULT_SERVICE, PENDING_USER)


def credential_for(account_id, slot_raw):
    user = account_user(account_id)
    use_slot = slot_raw is not None and match_known(slot_raw, [account_id]) == account_id
    source = slot_raw if use_slot else read_account(account_id)
    if not source:
        raise Fail("account_not_found", "no saved credential", field="account")
    creds, token_json = refreshed(source)
    if token_json != source:
        if use_slot:
            kr_set_verified(COLAB_SERVICE, COLAB_USER, token_json)
        kr_set_verified(VAULT_SERVICE, user, token_json)
    return creds


# ---------------------------------------------------------------- classic operations


def op_status(args):
    raw = read_slot()
    result = {
        "has_token": bool(raw),
        "email": None,
        "matches": match_known(raw, args),
        "pending_add": pending_backup() is not None,
        "legacy_token": os.path.exists(LEGACY_TOKEN_PATH),
    }
    if raw:
        try:
            _, result["email"] = inspect(raw)
        except Fail as exc:
            result["email_error"] = exc.kind
    return result


def op_list(args):
    return {"accounts": [{"id": a, "stored": read_account(a) is not None} for a in args]}


def op_adopt(args):
    if len(args) != 1:
        raise Fail("invalid_input", "adopt <id>", field="account")
    user = account_user(args[0])
    raw = read_slot()
    if not raw:
        raise Fail("auth_required", "the CLI has no credential")
    token_json, email = inspect(raw)
    kr_set_verified(VAULT_SERVICE, user, token_json)
    if token_json != raw:
        kr_set_verified(COLAB_SERVICE, COLAB_USER, token_json)
    return {"email": email}


def op_use(args):
    if not args:
        raise Fail("invalid_input", "use <id> [known...]", field="account")
    target_id, known = args[0], args[1:]
    target_user = account_user(target_id)
    if pending_backup() is not None:
        raise Fail("add_in_progress", "an add-account flow is pending")
    target_raw = read_account(target_id)
    if not target_raw:
        raise Fail("account_not_found", "no saved credential", field="account")
    original = read_slot()
    current_id = match_known(original, known) if original else None
    if original and current_id is None:
        raise Fail("active_account_not_adopted", "save the current credential first")
    if current_id == target_id:
        token_json, email = inspect(original)
        kr_set_verified(VAULT_SERVICE, target_user, token_json)
        return {"email": email}
    token_json, email = inspect(target_raw)
    if token_json != target_raw:
        kr_set_verified(VAULT_SERVICE, target_user, token_json)
    if original and current_id:
        kr_set_verified(VAULT_SERVICE, account_user(current_id), original)
    try:
        kr_set_verified(COLAB_SERVICE, COLAB_USER, token_json)
    except BaseException:
        if original:
            kr_set(COLAB_SERVICE, COLAB_USER, original)
        raise
    return {"email": email}


def op_remove(args):
    if not args:
        raise Fail("invalid_input", "remove <id> [known...]", field="account")
    user = account_user(args[0])
    raw = read_slot()
    saved = read_account(args[0])
    if raw and saved and (raw == saved or same_identity(raw, saved)):
        if match_known(raw, [k for k in args[1:] if k != args[0]]) is None:
            raise Fail("invalid_input", "cannot remove the active account", field="account")
    if kr_get(VAULT_SERVICE, "drive:" + args[0]):
        kr_delete(VAULT_SERVICE, "drive:" + args[0])
    kr_delete(VAULT_SERVICE, user)
    return {}


def usage_of(account_id, slot_raw):
    creds = credential_for(account_id, slot_raw)
    from google.auth.transport.requests import AuthorizedSession  # noqa: PLC0415

    try:
        response = AuthorizedSession(creds).get(
            CCU_INFO_URL,
            headers={"Accept": "application/json", "X-Colab-Client-Agent": "colab-cli"},
            params={"authuser": "0"},
            timeout=15,
        )
    except Exception as exc:  # noqa: BLE001
        raise Fail("http", "usage request failed (%s)" % type(exc).__name__)
    if response.status_code != 200:
        raise Fail("http", "usage request returned HTTP %d" % response.status_code, status=response.status_code)
    text = response.text
    if text.startswith(XSSI_PREFIX):
        text = text[len(XSSI_PREFIX):]
    try:
        value = json.loads(text)
        balance = float(value.get("currentBalance", value.get("paidComputeUnitsBalance", 0.0)))
        rate = float(value.get("consumptionRateHourly", 0.0))
        assignments = int(value.get("assignmentsCount", 0))
    except Exception:  # noqa: BLE001
        raise Fail("parse", "unexpected usage response")
    return {"balance": balance, "rate": rate, "assignments": assignments}


def op_usage(args):
    if not args:
        raise Fail("invalid_input", "usage <id>...", field="account")
    slot_raw = read_slot()
    results = []
    for account_id in args:
        try:
            item = usage_of(account_id, slot_raw)
            item["ok"] = True
        except Fail as exc:
            item = {"ok": False, "error": {"kind": exc.kind, "detail": exc.detail}}
        except Exception as exc:  # noqa: BLE001
            item = {"ok": False, "error": {"kind": "other", "detail": type(exc).__name__}}
        item["id"] = account_id
        results.append(item)
    return {"accounts": results}


def colab_client(creds):
    try:
        from colab_cli.client import Client, Prod  # noqa: PLC0415
        from google.auth.transport.requests import AuthorizedSession  # noqa: PLC0415

        return Client(Prod(), AuthorizedSession(creds))
    except Exception as exc:  # noqa: BLE001
        raise Fail("unsupported_cli_version", "colab_cli.client unavailable (%s)" % type(exc).__name__)


def _status_of(exc):
    response = getattr(exc, "response", None)
    return getattr(response, "status_code", None) or getattr(exc, "status_code", None)


def _name(value):
    for attr in ("name", "value"):
        v = getattr(value, attr, None)
        if isinstance(v, str):
            return v
    return str(value)


def assignments_of(account_id, slot_raw):
    client = colab_client(credential_for(account_id, slot_raw))
    try:
        listed = client.list_assignments()
    except Exception as exc:  # noqa: BLE001
        status = _status_of(exc)
        if status is not None:
            raise Fail("http", "listing runtimes returned HTTP %s" % status, status=status)
        if type(exc).__name__ in ("ValidationError", "AttributeError", "TypeError"):
            raise Fail("unsupported_cli_version", "unexpected assignment shape (%s)" % type(exc).__name__)
        raise Fail("http", "listing runtimes failed (%s)" % type(exc).__name__)
    out = []
    try:
        for a in listed:
            out.append({
                "endpoint": str(a.endpoint),
                "accelerator": _name(a.accelerator),
                "variant": _name(a.variant),
                "shape": _name(a.machine_shape),
            })
    except Exception as exc:  # noqa: BLE001
        raise Fail("unsupported_cli_version", "unexpected assignment shape (%s)" % type(exc).__name__)
    return out


def op_assignments(args):
    if not args:
        raise Fail("invalid_input", "assignments <id>...", field="account")
    slot_raw = read_slot()
    results = []
    for account_id in args:
        try:
            item = {"ok": True, "assignments": assignments_of(account_id, slot_raw)}
        except Fail as exc:
            item = {"ok": False, "error": {"kind": exc.kind, "detail": exc.detail}}
        except Exception as exc:  # noqa: BLE001
            item = {"ok": False, "error": {"kind": "other", "detail": type(exc).__name__}}
        item["id"] = account_id
        results.append(item)
    return {"accounts": results}


def op_unassign(args):
    if len(args) != 2:
        raise Fail("invalid_input", "unassign <id> <endpoint>", field="endpoint")
    account_id, endpoint = args
    if not ENDPOINT_RE.match(endpoint):
        raise Fail("invalid_input", "invalid endpoint", field="endpoint")
    client = colab_client(credential_for(account_id, read_slot()))
    unassign = getattr(client, "unassign", None)
    if unassign is None:
        raise Fail("unsupported_cli_version", "Client.unassign missing")
    try:
        unassign(endpoint)
    except Exception as exc:  # noqa: BLE001
        status = _status_of(exc)
        if status == 404:
            raise Fail("session_gone", "runtime not found", status=404)
        if status is not None:
            raise Fail("http", "unassign returned HTTP %s" % status, status=status)
        raise Fail("http", "unassign failed (%s)" % type(exc).__name__)
    return {"endpoint": endpoint}


# ---------------------------------------------------------------- Official Colab v1beta REST & MCP


def _norm_tier(raw_tier):
    u = str(raw_tier or "").upper()
    if "PRO_PLUS" in u or u == "PRO+":
        return "PRO_PLUS"
    if "PRO" in u:
        return "PRO"
    if "FREE" in u:
        return "FREE"
    return "UNKNOWN"


def _norm_accel(raw_acc):
    u = str(raw_acc or "").upper()
    for name in ("A100", "H100", "L4", "G4", "T4", "V5E1", "V6E1"):
        if name in u:
            return name
    return "NONE"


def _norm_shape(raw_shape):
    u = str(raw_shape or "").upper()
    if "HIGH" in u or "HM" in u:
        return "HIGH_RAM"
    return "STANDARD"


def _api_get(session, path):
    url = "%s/%s" % (COLAB_API_BASE, path.lstrip("/"))
    try:
        resp = session.get(url, headers={"Accept": "application/json"}, timeout=15)
    except Exception as exc:  # noqa: BLE001
        raise Fail("http", "Colab API request failed (%s)" % type(exc).__name__)
    if resp.status_code in (401, 403):
        raise Fail("api_not_enabled", "Colab API returned HTTP %d" % resp.status_code, status=resp.status_code)
    if resp.status_code != 200:
        raise Fail("http", "Colab API returned HTTP %d" % resp.status_code, status=resp.status_code)
    try:
        return resp.json()
    except Exception:  # noqa: BLE001
        raise Fail("parse", "Colab API returned invalid JSON")


def capabilities_of(account_id, slot_raw):
    creds = credential_for(account_id, slot_raw)
    from google.auth.transport.requests import AuthorizedSession  # noqa: PLC0415

    session = AuthorizedSession(creds)
    sub = _api_get(session, "subscription")
    tier = _norm_tier(sub.get("tier") or sub.get("subscriptionTier") or sub.get("plan"))
    specs_doc = _api_get(session, "runtimespecs")
    raw_specs = specs_doc.get("runtimeSpecs") or specs_doc.get("specs") or []
    specs = []
    for item in raw_specs:
        if not isinstance(item, dict):
            continue
        spec_obj = item.get("runtimeSpec") if isinstance(item.get("runtimeSpec"), dict) else item
        acc = _norm_accel(spec_obj.get("accelerator"))
        shape = _norm_shape(spec_obj.get("shape"))
        eligible = item.get("eligible")
        if eligible is None:
            eligible = item.get("isEligible", True)
        specs.append({
            "accelerator": acc,
            "shape": shape,
            "eligible": bool(eligible),
            "reason": item.get("ineligibilityReason") or item.get("reason"),
        })
    return {"tier": tier, "specs": specs}


def op_api_capabilities(args):
    if not args:
        raise Fail("invalid_input", "api-capabilities <id>...", field="account")
    slot_raw = read_slot()
    results = []
    for account_id in args:
        try:
            item = capabilities_of(account_id, slot_raw)
            item["ok"] = True
        except Fail as exc:
            item = {"ok": False, "error": {"kind": exc.kind, "detail": exc.detail, "status": exc.status}}
        except Exception as exc:  # noqa: BLE001
            item = {"ok": False, "error": {"kind": "other", "detail": type(exc).__name__}}
        item["id"] = account_id
        results.append(item)
    return {"accounts": results}


def op_api_runtimes(args):
    if not args:
        raise Fail("invalid_input", "api-runtimes <id>", field="account")
    account_id = args[0]
    creds = credential_for(account_id, read_slot())
    from google.auth.transport.requests import AuthorizedSession  # noqa: PLC0415

    doc = _api_get(AuthorizedSession(creds), "runtimes")
    raw_runtimes = doc.get("runtimes") or []
    out = []
    for rt in raw_runtimes:
        if not isinstance(rt, dict):
            continue
        spec = rt.get("runtimeSpec") or {}
        # Never return connectionInfo tokens!
        out.append({
            "name": str(rt.get("name") or ""),
            "state": str(rt.get("state") or ""),
            "accelerator": _norm_accel(spec.get("accelerator")),
            "shape": _norm_shape(spec.get("shape")),
            "variant": str(spec.get("variant") or "DEFAULT"),
        })
    return {"runtimes": out}


def _mcp_call(session, method, params):
    payload = {"jsonrpc": "2.0", "id": str(uuid.uuid4()), "method": method, "params": params}
    try:
        resp = session.post(
            COLAB_MCP_URL,
            json=payload,
            headers={
                "Content-Type": "application/json",
                "Accept": "application/json, text/event-stream",
            },
            timeout=630,
        )
    except Exception as exc:  # noqa: BLE001
        raise Fail("http", "Colab MCP request failed (%s)" % type(exc).__name__)
    if resp.status_code in (401, 403):
        raise Fail("api_not_enabled", "Colab MCP returned HTTP %d" % resp.status_code, status=resp.status_code)
    if resp.status_code != 200:
        raise Fail("http", "Colab MCP returned HTTP %d" % resp.status_code, status=resp.status_code)
    ctype = (resp.headers.get("content-type") or "").lower()
    if "text/event-stream" in ctype:
        last_json = None
        for line in resp.text.splitlines():
            if line.startswith("data:"):
                data = line[5:].strip()
                if data and data != "[DONE]":
                    try:
                        last_json = json.loads(data)
                    except ValueError:
                        pass
        if last_json is None:
            raise Fail("parse", "empty SSE response from Colab MCP")
        return last_json
    try:
        return resp.json()
    except Exception:  # noqa: BLE001
        raise Fail("parse", "invalid JSON from Colab MCP")


def op_mcp_exec(args):
    if len(args) != 2:
        raise Fail("invalid_input", "mcp-exec <id> <target>", field="target")
    account_id, target = args
    raw = sys.stdin.buffer.read(1 << 20)
    try:
        req = json.loads(raw.decode("utf-8") or "{}")
    except Exception:  # noqa: BLE001
        raise Fail("invalid_input", "stdin must be JSON", field="body")
    code = req.get("code")
    if not isinstance(code, str) or not code:
        raise Fail("invalid_input", "missing code", field="code")
    creds = credential_for(account_id, read_slot())
    from google.auth.transport.requests import AuthorizedSession  # noqa: PLC0415

    session = AuthorizedSession(creds)
    exec_target = target
    session_id = req.get("sessionId")
    if session_id and target.startswith("runtimes/") and "/sessions/" not in target:
        sess_res = _mcp_call(
            session,
            "tools/call",
            {"name": "create_session", "arguments": {"parent": target, "sessionId": session_id}},
        )
        if isinstance(sess_res, dict) and "error" in sess_res:
            raise Fail("http", "create_session failed")
        exec_target = "%s/sessions/%s" % (target, session_id)

    exec_args = {
        "target": exec_target,
        "code": code,
        "executionId": req.get("executionId") or str(uuid.uuid4()),
    }
    res = _mcp_call(session, "tools/call", {"name": "execute_code", "arguments": exec_args})
    if isinstance(res, dict) and "error" in res:
        raise Fail("http", str(res["error"].get("message") or "execute_code error"))
    result_obj = res.get("result") if isinstance(res, dict) else {}
    return {"target": exec_target, "mcpResult": result_obj}


# ---------------------------------------------------------------- secrets & redaction


def secret_user(name):
    if not SECRET_RE.match(name or ""):
        raise Fail("invalid_input", "invalid secret name", field="secret")
    return "secret:" + name


def one_secret_name(args, usage):
    if len(args) != 1:
        raise Fail("invalid_input", usage, field="secret")
    return secret_user(args[0])


def op_secret_set(args):
    user = one_secret_name(args, "secret-set <name> (value on stdin)")
    value = sys.stdin.buffer.read(MAX_SECRET_BYTES + 1)
    if len(value) > MAX_SECRET_BYTES:
        raise Fail("invalid_input", "secret too long", field="secret")
    try:
        text = value.decode("utf-8").strip()
    except UnicodeDecodeError:
        raise Fail("invalid_input", "secret is not UTF-8", field="secret")
    if not text:
        raise Fail("invalid_input", "empty secret", field="secret")
    kr_set_verified(VAULT_SERVICE, user, text)
    return {}


def op_secret_get(args):
    return {"value": kr_get(VAULT_SERVICE, one_secret_name(args, "secret-get <name>"))}


def op_secret_has(args):
    return {"present": kr_get(VAULT_SERVICE, one_secret_name(args, "secret-has <name>")) is not None}


def op_secret_delete(args):
    kr_delete(VAULT_SERVICE, one_secret_name(args, "secret-delete <name>"))
    return {}


def _replace_all(text, needles):
    for needle in needles:
        text = text.replace(needle, "***")
    return text


def _redact_json(value, needles):
    if isinstance(value, str):
        return _replace_all(value, needles)
    if isinstance(value, list):
        return [_redact_json(v, needles) for v in value]
    if isinstance(value, dict):
        return {k: _redact_json(v, needles) for k, v in value.items()}
    return value


def op_history_redact(args):
    if len(args) != 1 or not SESSION_RE.match(args[0]):
        raise Fail("invalid_input", "history-redact <session>", field="session")
    raw = sys.stdin.buffer.read(1 << 20)
    try:
        secrets = json.loads(raw.decode("utf-8") or "[]")
    except (UnicodeDecodeError, ValueError):
        raise Fail("invalid_input", "secrets must be a JSON list of strings", field="secrets")
    if not isinstance(secrets, list) or not all(isinstance(s, str) for s in secrets):
        raise Fail("invalid_input", "secrets must be a JSON list of strings", field="secrets")
    values = [s for s in secrets if len(s) >= MIN_REDACT_LEN]
    decoded = set()
    for s in values:
        r = repr(s)[1:-1]
        decoded.update((s, r, json.dumps(s)[1:-1], json.dumps(r)[1:-1]))
    escaped = set(decoded)
    for s in list(decoded):
        escaped.add(json.dumps(s)[1:-1])
    decoded = sorted(decoded, key=len, reverse=True)
    escaped = sorted(escaped, key=len, reverse=True)
    path = os.path.join(os.path.expanduser(CLI_HISTORY_DIR), args[0] + ".jsonl")
    try:
        with open(path, "rb") as fh:
            data = fh.read()
    except FileNotFoundError:
        return {"present": False, "redacted_lines": 0}
    except OSError as exc:
        raise Fail("io", "cannot read the CLI history (%s)" % type(exc).__name__)
    lines = data.split(b"\n")
    changed = 0
    for i, line in enumerate(lines):
        if not line.strip():
            continue
        text = line.decode("utf-8", "surrogateescape")
        try:
            event = json.loads(text)
            redacted = _redact_json(event, decoded)
            new = json.dumps(redacted) if redacted != event else text
        except ValueError:
            new = _replace_all(text, escaped)
        if new != text:
            lines[i] = new.encode("utf-8", "surrogateescape")
            changed += 1
    if changed:
        directory = os.path.dirname(path)
        tmp = os.path.join(directory, ".%s.cst.%d" % (os.path.basename(path), os.getpid()))
        try:
            fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
            with os.fdopen(fd, "wb") as fh:
                fh.write(b"\n".join(lines))
                fh.flush()
                os.fsync(fh.fileno())
            os.chmod(tmp, 0o600)
            os.replace(tmp, path)
        except OSError as exc:
            try:
                os.remove(tmp)
            except OSError:
                pass
            raise Fail("io", "cannot rewrite the CLI history (%s)" % type(exc).__name__)
    return {"present": True, "redacted_lines": changed}


# ---------------------------------------------------------------- atomic add-account flow


def op_begin_add(args):
    if pending_backup() is not None:
        raise Fail("add_in_progress", "an add-account flow is already pending")
    if os.path.exists(LEGACY_TOKEN_PATH):
        raise Fail("legacy_token_present", "~/.config/colab-cli/token.json exists")
    original = read_slot()
    if original:
        current_id = match_known(original, args)
        if current_id is None:
            raise Fail("active_account_not_adopted", "save the current credential first")
        kr_set_verified(VAULT_SERVICE, account_user(current_id), original)
        kr_set_verified(VAULT_SERVICE, PENDING_USER, original)
    else:
        kr_set_verified(VAULT_SERVICE, PENDING_USER, NO_TOKEN_SENTINEL)
    kr_delete(COLAB_SERVICE, COLAB_USER)
    if read_slot() is not None:
        kr_delete(VAULT_SERVICE, PENDING_USER)
        raise Fail("keyring_unavailable", "could not clear the CLI credential")
    return {"had_token": bool(original)}


def op_finish_add(args):
    if len(args) != 1:
        raise Fail("invalid_input", "finish-add <id>", field="account")
    user = account_user(args[0])
    if pending_backup() is None:
        raise Fail("invalid_input", "no add-account flow is pending", field="state")
    raw = read_slot()
    if not raw:
        raise Fail("login_cancelled", "login did not create a credential")
    token_json, email = inspect(raw)
    kr_set_verified(VAULT_SERVICE, user, token_json)
    if token_json != raw:
        kr_set_verified(COLAB_SERVICE, COLAB_USER, token_json)
    kr_delete(VAULT_SERVICE, PENDING_USER)
    return {"email": email}


def op_rollback_add(args):
    del args
    backup = pending_backup()
    if backup is None:
        return {"restored": False}
    if backup == NO_TOKEN_SENTINEL:
        kr_delete(COLAB_SERVICE, COLAB_USER)
        if read_slot() is not None:
            raise Fail("keyring_unavailable", "could not clear the CLI credential")
    else:
        kr_set_verified(COLAB_SERVICE, COLAB_USER, backup)
    kr_delete(VAULT_SERVICE, PENDING_USER)
    return {"restored": True}


def op_drive(args):
    from drive_api import DriveError, run

    try:
        return run(args[0], json.load(sys.stdin.buffer), sys.modules[__name__])
    except DriveError as exc:
        raise Fail("drive", str(exc)) from None


OPS = {
    "drive": op_drive,
    "status": op_status,
    "list": op_list,
    "adopt": op_adopt,
    "use": op_use,
    "remove": op_remove,
    "usage": op_usage,
    "assignments": op_assignments,
    "unassign": op_unassign,
    "api-capabilities": op_api_capabilities,
    "api-runtimes": op_api_runtimes,
    "mcp-exec": op_mcp_exec,
    "secret-set": op_secret_set,
    "secret-get": op_secret_get,
    "secret-has": op_secret_has,
    "secret-delete": op_secret_delete,
    "history-redact": op_history_redact,
    "begin-add": op_begin_add,
    "finish-add": op_finish_add,
    "rollback-add": op_rollback_add,
}


def main(argv):
    op = argv[0] if argv else ""
    handler = OPS.get(op)
    try:
        if handler is None:
            raise Fail("invalid_input", "unknown operation", field="op")
        result = handler(list(argv[1:]))
        result["ok"] = True
        emit(result)
    except Fail as exc:
        error = {"kind": exc.kind, "detail": exc.detail}
        if exc.field:
            error["field"] = exc.field
        if exc.status is not None:
            error["status"] = exc.status
        emit({"ok": False, "error": error})
    except Exception as exc:  # noqa: BLE001
        emit({"ok": False, "error": {"kind": "other", "detail": type(exc).__name__}})
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
