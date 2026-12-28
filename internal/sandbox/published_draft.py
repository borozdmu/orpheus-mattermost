"""Consume the Core handoff once, separate from the prompt and the outbox."""
import base64
import hashlib
import json
import os
import re
import stat
import uuid
from contextlib import ExitStack


def install_published_draft():
    operation = os.environ.get("ORPHEUS_HOOK_OPERATION_ID")
    if not operation:
        return
    if str(uuid.UUID(operation)) != operation:
        raise ValueError("invalid operation")
    workspace = os.environ["ORPHEUS_WORKSPACE_PATH"]
    with ExitStack() as stack:
        def folder(parent, name, create=False):
            if create:
                try:
                    os.mkdir(name, 0o700, dir_fd=parent)
                except FileExistsError:
                    pass
            fd = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=parent)
            stack.callback(os.close, fd)
            return fd

        try:
            parent = folder(None, os.path.dirname(workspace))
            hooks = folder(folder(parent, ".orpheus"), "hooks")
            op = folder(hooks, operation)
            fd = os.open("previous.json", os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=op)
        except FileNotFoundError:
            return
        with os.fdopen(fd, "rb") as stream:
            info = os.fstat(fd)
            os.unlink("previous.json", dir_fd=op)
            if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_size > 14 << 20:
                raise ValueError("invalid transfer")
            packet = json.loads(stream.read((14 << 20) + 1))
        name = packet["name"]
        data = base64.b64decode(packet["data"], validate=True)
        if (packet["session"] != os.environ["ORPHEUS_SESSION_ID"]
                or packet["run"] != os.environ["ORPHEUS_RUN_ID"]
                or not re.fullmatch(r"[^\W_][\w .()+-]{0,119}\.(xlsx|docx|pdf|csv|txt|md)", name)
                or not 0 < len(data) == packet["size"] <= 10 << 20
                or hashlib.sha256(data).hexdigest() != packet["sha256"]):
            raise ValueError("unverified draft")
        out = folder(folder(None, workspace), ".orpheus-output")
        archive = folder(out, "previous-runs", True)
        label = "published-" + operation
        os.mkdir(label, 0o700, dir_fd=archive)
        dest = folder(archive, label)
        try:
            fd = os.open(name, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o400, dir_fd=dest)
            with os.fdopen(fd, "wb") as stream:
                stream.write(data)
                stream.flush()
                os.fsync(stream.fileno())
            os.fchmod(dest, 0o500)
        except BaseException:
            os.unlink(name, dir_fd=dest)
            os.rmdir(label, dir_fd=archive)
            raise


try:
    install_published_draft()
except Exception:
    raise SystemExit("Published draft unavailable") from None
