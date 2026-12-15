"""Root-owned Linux installer and systemd.path worker for Colab Console."""
import hashlib
import json
import os
from pathlib import Path
import platform
import pwd
import re
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import time
import traceback


BASE = Path("/var/lib/colab-console")
HOME_DIR = BASE / "home"
REQUEST = BASE / "requests/request"
PENDING = BASE / "pending"
STATUS = BASE / "state/status.json"
BACKUPS = BASE / "backups"
TRANSACTION = BACKUPS / "transaction.json"
CONFIG = Path("/etc/colab-console")
PROGRAM = Path("/opt/colab-console")
BINARY = PROGRAM / "colab-console"
UNITS = Path("/etc/systemd/system")
REPO = "InternetBugs/colab-console"
IMAGE = "ghcr.io/internetbugs/colab-console"
TAG = r"v(?:0|[1-9][0-9]{0,5})(?:\.(?:0|[1-9][0-9]{0,5})){2}"
COMPOSE = ["docker", "compose", "--project-directory", str(CONFIG),
           "--env-file", str(CONFIG / ".env"), "-f", str(CONFIG / "compose.yaml")]


def run(*args):
    env = os.environ.copy()
    env.pop("CC_IMAGE", None)
    subprocess.run(args, check=True, env=env)


def write(path, data, mode=0o600):
    with tempfile.NamedTemporaryFile(dir=path.parent, delete=False) as out:
        out.write(data)
        os.fchmod(out.fileno(), mode)
        out.flush()
        os.fsync(out.fileno())
    os.replace(out.name, path)


def status(state, phase):
    write(STATUS, json.dumps(dict(state, phase=phase)).encode(), 0o644)


def version(tag):
    if not re.fullmatch(TAG, tag):
        raise ValueError("Invalid stable release tag")
    return tuple(map(int, tag[1:].split(".")))


def fetch(url):
    return subprocess.check_output([
        "curl", "-fsSL", "--proto", "=https", "--proto-redir", "=https",
        "--retry", "2", "--max-time", "180", url,
    ])


class Release:
    def __init__(self, tag):
        version(tag)
        self.url = f"https://github.com/{REPO}/releases/download/{tag}/"
        self.checksums = fetch(self.url + "SHA256SUMS").decode("ascii").splitlines()

    def asset(self, name):
        data = fetch(self.url + name)
        record = f"{hashlib.sha256(data).hexdigest()}  {name}"
        if self.checksums.count(record) != 1:
            raise ValueError(f"Checksum mismatch for {name}")
        return data

    def prepare(self, mode):
        if mode == "docker":
            digest = self.asset("image-digest.txt").decode("ascii").strip()
            if not re.fullmatch(r"sha256:[a-f0-9]{64}", digest):
                raise ValueError("Invalid image digest")
            image = f"{IMAGE}@{digest}"
            run("docker", "pull", image)
            return f"CC_IMAGE={image}\n".encode()
        arch = {"aarch64": "arm64", "x86_64": "amd64"}[platform.machine()]
        return self.asset("colab-console-linux-" + arch)


def activate(mode, artifact):
    if mode == "docker":
        write(CONFIG / ".env", artifact)
    else:
        write(BINARY, artifact, 0o755)


def stop(mode):
    if mode == "docker":
        run(*COMPOSE, "stop", "console")
    else:
        run("systemctl", "stop", "colab-console.service")


def start(mode):
    if mode == "docker":
        run(*COMPOSE, "up", "-d", "--force-recreate", "console")
    else:
        run("systemctl", "start", "colab-console.service")
    # Access protects HTTP routes even on localhost. Require all three listeners.
    for _ in range(30):
        time.sleep(1)
        try:
            for port in (4780, 4781, 4782):
                with socket.create_connection(("127.0.0.1", port), timeout=1):
                    pass
            return
        except OSError:
            continue
    raise RuntimeError("Console failed to open its three loopback listeners")


def environment():
    path = CONFIG / "console.env"
    values = {}
    if path.exists():
        for line in path.read_text().splitlines():
            if line.strip() and not line.lstrip().startswith("#"):
                key, value = line.split("=", 1)
                values[key] = value
    rules = {
        "CC_ACCESS_TEAM": r"[A-Za-z0-9-]+\.cloudflareaccess\.com",
        "CC_ACCESS_AUD": r"[a-zA-Z0-9_-]+",
        "CC_COMFY_AUD": r"[a-zA-Z0-9_-]+",
        "CC_ACCESS_EMAIL": r"[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+\.[a-zA-Z]+",
        "CC_COMFY_URL": r"https://[a-zA-Z0-9.-]+(?::[0-9]+)?/?",
        "CC_API_URL": r"https://[a-zA-Z0-9.-]+(?::[0-9]+)?/?",
    }
    for key, pattern in rules.items():
        value = values.get(key, "") if path.exists() else os.getenv(key, "")
        if not re.fullmatch(pattern, value) or value.startswith("replace-with-"):
            raise ValueError(f"Set {key} in {path} or the installer environment")
        values[key] = value
    if values["CC_ACCESS_AUD"] == values["CC_COMFY_AUD"]:
        raise ValueError("Use distinct Access applications for Console and ComfyUI")
    if path.exists():
        os.chmod(path, 0o600)
    else:
        write(path, "".join(f"{k}={v}\n" for k, v in values.items()).encode())


def install_native():
    for name in ("python3", "python3.12", "python3.13", "python3.14"):
        python = shutil.which(name)
        if python and subprocess.call([python, "-I", "-c", "import sys; sys.exit(sys.version_info < (3, 12))"]) == 0:
            break
    else:
        raise RuntimeError("Install Python >= 3.12 with venv support")
    # The venv is root-owned but must be readable by the service account.
    old_mask = os.umask(0o022)
    try:
        run(python, "-I", "-m", "venv", PROGRAM / "venv")
        run(PROGRAM / "venv/bin/pip", "install", "google-colab-cli==0.8.1", "cryptography", "keyring")
    finally:
        os.umask(old_mask)
    if not shutil.which("ssh") or not shutil.which("ssh-keygen"):
        raise RuntimeError("Install openssh-client")
    try:
        user = pwd.getpwnam("colab-console")
    except KeyError:
        run("useradd", "--system", "--user-group", "--home-dir", HOME_DIR,
            "--shell", "/usr/sbin/nologin", "colab-console")
        user = pwd.getpwnam("colab-console")
    if not user.pw_uid or user.pw_dir != str(HOME_DIR):
        raise RuntimeError("Existing colab-console user has an unexpected home or UID")
    return user.pw_uid, user.pw_gid


def install(mode, tag):
    if STATUS.exists() or mode not in ("docker", "systemd"):
        raise RuntimeError("For an installed Console use Settings → Updates")
    CONFIG.mkdir(mode=0o700, exist_ok=True)
    CONFIG.chmod(0o700)
    environment()
    release = Release(tag)
    artifact = release.prepare(mode)
    for directory in (PROGRAM, BASE, STATUS.parent):
        directory.mkdir(exist_ok=True)
        directory.chmod(0o755)
    BACKUPS.mkdir(mode=0o700, exist_ok=True)
    if mode == "docker":
        run("docker", "compose", "version")
        uid, gid = 10001, 10001
        try:
            pwd.getpwuid(uid)
        except KeyError:
            pass
        else:
            raise RuntimeError("Host UID 10001 already allocated; use systemd mode")
        write(CONFIG / "compose.yaml", release.asset("compose.yaml"))
    else:
        uid, gid = install_native()
        write(UNITS / "colab-console.service", release.asset("colab-console.service"), 0o644)
    for directory in (HOME_DIR, REQUEST.parent):
        directory.mkdir(mode=0o700, exist_ok=True)
        os.chown(directory, uid, gid)
        directory.chmod(0o700)
    for unit in ("colab-console-update.service", "colab-console-update.path"):
        write(UNITS / unit, release.asset(unit), 0o644)
    write(CONFIG / "Caddyfile", release.asset("Caddyfile"))
    write(PROGRAM / "manager.py", Path(__file__).read_bytes())
    activate(mode, artifact)
    run("systemctl", "daemon-reload")
    if mode == "systemd":
        run("systemctl", "enable", "colab-console.service")
    start(mode)
    status({"version": tag, "mode": mode}, "idle")
    run("systemctl", "enable", "--now", "colab-console-update.path")
    print(f"Colab Console {tag} ({mode}) installed")


def snapshot(state):
    # The service is stopped. Preserve SQLite WAL/journals, secrets and SSH keys
    # together. cp -a copies symlinks themselves and never opens a live database.
    folder = Path(tempfile.mkdtemp(prefix=state["version"] + "-", dir=BACKUPS))
    run("cp", "-ax", HOME_DIR, folder / "home")
    shutil.copy2(CONFIG / "console.env", folder)
    artifact = CONFIG / ".env" if state["mode"] == "docker" else BINARY
    shutil.copy2(artifact, folder / "artifact")
    return folder


def restore(mode, folder):
    with tempfile.TemporaryDirectory(dir=BACKUPS) as scratch:
        stage = Path(scratch)
        run("cp", "-ax", folder / "home", stage / "home")
        if HOME_DIR.exists():
            HOME_DIR.rename(stage / "old")
        (stage / "home").rename(HOME_DIR)
    write(CONFIG / "console.env", (folder / "console.env").read_bytes())
    activate(mode, (folder / "artifact").read_bytes())


def recover():
    record = json.loads(TRANSACTION.read_text())
    state = record["state"]
    mode = state["mode"]
    if "snapshot" in record:
        stop(mode)
        restore(mode, BACKUPS / record["snapshot"])
    start(mode)
    status(state, "recovered")
    TRANSACTION.unlink()


def read_request():
    info = PENDING.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_uid != REQUEST.parent.stat().st_uid or info.st_size > 64:
        raise ValueError("Invalid request file")
    with PENDING.open("rb") as request:
        raw = request.read(65).decode("ascii")
    match = re.fullmatch(rf"(upgrade|rollback) ({TAG})\n", raw)
    if not match:
        raise ValueError("Invalid request")
    return match.groups()


def change(state):
    action, tag = read_request()
    mode = state["mode"]
    if action == "upgrade":
        if version(tag) <= version(state["version"]):
            raise ValueError("Upgrade requires a newer version")
        status(state, "upgrading")
        latest = json.loads(fetch(f"https://api.github.com/repos/{REPO}/releases/latest"))
        if latest.get("tag_name") != tag or latest.get("draft") or latest.get("prerelease"):
            raise ValueError("Target is no longer the latest stable release")
        artifact = Release(tag).prepare(mode)
    else:
        if tag != state.get("previous") or not state.get("backup"):
            raise ValueError("Rollback target does not match the protected snapshot")
        status(state, "rolling_back")
    record = {"state": state}
    write(TRANSACTION, json.dumps(record).encode())
    stop(mode)
    backup = snapshot(state)
    record["snapshot"] = backup.name
    write(TRANSACTION, json.dumps(record).encode())
    new = {"mode": mode, "version": tag}
    if action == "upgrade":
        activate(mode, artifact)
        new.update(previous=state["version"], backup=backup.name)
    else:
        restore(mode, BACKUPS / state["backup"])
    start(mode)
    status(new, "succeeded")
    TRANSACTION.unlink()


def update():
    # Claim the single request by moving it outside the service-writable inbox.
    # systemd serializes this oneshot. A pending file survives a host reboot.
    if not os.path.lexists(PENDING):
        REQUEST.rename(PENDING)
    state = json.loads(STATUS.read_text())
    try:
        if TRANSACTION.exists():
            recover()
        else:
            change(state)
    except Exception:
        traceback.print_exc()
        if TRANSACTION.exists():
            recover()
        else:
            status(state, "failed")
    if stat.S_ISDIR(PENDING.lstat().st_mode):
        PENDING.rename(BACKUPS / f"invalid-{time.time_ns()}")
    else:
        PENDING.unlink()


if __name__ == "__main__":
    os.umask(0o077)
    if os.geteuid() != 0:
        sys.exit("Run the installer or systemd worker as root")
    if sys.argv[1:] == ["update"]:
        update()
    elif len(sys.argv) == 4 and sys.argv[1] == "install":
        install(*sys.argv[2:])
    else:
        sys.exit("Usage: manager.py install {docker|systemd} vX.Y.Z | update")
