"""Private Linux credential store shared by Colab Studio and the official CLI."""

import fcntl
import json
import os
import stat
import tempfile
from contextlib import contextmanager
from pathlib import Path

from cryptography.fernet import Fernet
from keyring.backend import KeyringBackend
from keyring.errors import PasswordDeleteError


def _private_read(path):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as stream:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise PermissionError("credential files must be private")
        return stream.read()


def _replace(path, data):
    fd, temp = tempfile.mkstemp(dir=path.parent)
    try:
        with os.fdopen(fd, "wb") as stream:
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temp, path)
    finally:
        Path(temp).unlink(missing_ok=True)


@contextmanager
def _vault(write=False):
    data = os.getenv("COLAB_STUDIO_DATA_DIR") or Path(
        os.getenv("XDG_DATA_HOME") or Path.home() / ".local/share"
    ) / "colab-studio"
    directory = Path(data) / "keyring"
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd = os.open(directory, os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        info = os.fstat(fd)
        if info.st_uid != os.getuid() or info.st_mode & 0o077:
            raise PermissionError("keyring directory must be private")
        # Serialize the entire read-modify-write across CLI and helper processes.
        fcntl.flock(fd, fcntl.LOCK_EX)
        key, store = directory / "master.key", directory / "credentials.enc"
        if not key.exists() and not store.exists():
            _replace(key, Fernet.generate_key())
            os.fsync(fd)
        cipher = Fernet(_private_read(key))
        entries = json.loads(cipher.decrypt(_private_read(store))) if store.exists() else {}
        yield entries
        if write:
            _replace(store, cipher.encrypt(json.dumps(entries).encode()))
            os.fsync(fd)
    finally:
        os.close(fd)


class ConsoleKeyring(KeyringBackend):
    priority = 1

    def get_password(self, service, username):
        with _vault() as entries:
            return entries.get(service, {}).get(username)

    def set_password(self, service, username, password):
        with _vault(write=True) as entries:
            entries.setdefault(service, {})[username] = password

    def delete_password(self, service, username):
        with _vault(write=True) as entries:
            if username not in entries.get(service, {}):
                raise PasswordDeleteError("credential not found")
            del entries[service][username]
