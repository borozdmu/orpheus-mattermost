"""Read-only references for the active turn. Never part of a user message or output."""
import base64
import hashlib
import json
import os
import re
import stat
import subprocess
import sys
import tempfile
import uuid
from contextlib import ExitStack
from pathlib import Path


def checked_json(command, cwd, payload=b""):
    proc = subprocess.run(command, cwd=cwd, input=payload, stdout=subprocess.PIPE,
                          stderr=subprocess.DEVNULL, timeout=30, check=True)
    if len(proc.stdout) > 4 << 20:
        raise ValueError("unavailable")
    return json.loads(proc.stdout)


def read_shared(sid, rid):
    # The service installer can run after this hook. Use only its verified
    # bytes, never a previously writable memory.py from the workspace.
    source = base64.b64decode(os.environ["AGENT_MEMORY_CLIENT_B64"], validate=True)
    if len(source) > 20000 or hashlib.sha256(source).hexdigest() != os.environ["AGENT_MEMORY_CLIENT_SHA256"]:
        return []
    with tempfile.TemporaryDirectory() as tmp:
        folder = Path(tmp) / ".agent-memory"
        folder.mkdir(mode=0o700)
        with (folder / "current-run.json").open("x") as handle:
            os.fchmod(handle.fileno(), 0o600)
            json.dump({"session_id": sid, "run_id": rid}, handle)
        client = folder / "memory.py"
        client.write_bytes(source)
        data = checked_json([sys.executable, "-I", str(client), "read"], tmp, b'{"scope":"shared"}')
    if data["mode"] != "bootstrap" or len(data["core"]) > 16:
        return []
    return [{"key": item["key"], "text": item["text"]} for item in data["core"]
            if isinstance(item["key"], str) and isinstance(item["text"], str)]


def read_context(packet, sid, rid):
    if packet["session"] != sid or packet["run"] != rid:
        return
    selected = packet["selection"]
    for field in ("root", "current", "channel", "question", "answer", "bot", "author"):
        if not re.fullmatch("[a-z0-9]{26}", selected[field]):
            return
    # Use the deployed read-only command for the new trigger, never a search
    # term, script, post ID, URL or file path derived from message text.
    cli = Path.home() / ".kord/kord"
    if (cli.is_symlink() or not cli.is_file() or cli.stat().st_size > 4 << 20 or
            hashlib.sha256(cli.read_bytes()).hexdigest() != "c050480038279687c577b088f50d8e8efdaf11e1eca7e978fc782e7dd849b632"):
        return
    data = checked_json([sys.executable, "-I", str(cli), "mattermost", "thread", selected["current"]],
                        os.environ["ORPHEUS_WORKSPACE_PATH"])
    if (data["channel_id"] != selected["channel"] or data["root_id"] != selected["root"] or
            data["complete"] is not True or data["truncated"] is not False):
        return
    posts = {item["post_id"]: item for item in data["items"]}
    if len(posts) != len(data["items"]):
        return
    history = []
    for field, who in (("current", "author"), ("question", "author"), ("answer", "bot")):
        item = posts[selected[field]]
        if (item["channel_id"] != selected["channel"] or item["user_id"] != selected[who] or
                (item["root_id"] or item["post_id"]) != selected["root"]):
            return
        if field == "current":
            continue
        if hashlib.sha256(item["message"].encode()).hexdigest() != selected[field + "_hash"]:
            return
        history.append({"source": field, "text": item["message"]})
    ids = posts[selected["question"]]["file_ids"]
    if ids != (selected["ids"] or []) or len(set(ids)) != len(ids):
        return
    inputs = []
    for item in selected.get("inputs", []):
        if item["id"] not in ids or hashlib.sha256(item["text"].encode()).hexdigest() != item["sha256"]:
            return
        inputs.append({"id": item["id"], "text": item["text"], "sha256": item["sha256"]})
    notes = []
    if selected["memory"] is True:
        try:
            notes = read_shared(sid, rid)
        except (OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError):
            pass
    return dict(kind="reference_data", run=rid, history=history, inputs=inputs, notes=notes)


def prepare_context():
    # The prior turn's result must not survive until a different assignment.
    op = os.environ.get("ORPHEUS_HOOK_OPERATION_ID")
    if not op:
        return
    if str(uuid.UUID(op)) != op:
        raise ValueError("invalid operation")
    workspace = os.environ["ORPHEUS_WORKSPACE_PATH"]
    with ExitStack() as stack:
        def folder(parent, name):
            fd = os.open(name, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=parent)
            stack.callback(os.close, fd)
            return fd
        root = folder(None, workspace)
        try:
            os.mkdir(".orpheus-mattermost", 0o700, dir_fd=root)
        except FileExistsError:
            pass
        out = folder(root, ".orpheus-mattermost")
        try:
            os.unlink("context.json", dir_fd=out)
        except FileNotFoundError:
            pass
        try:
            parent = folder(None, os.path.dirname(workspace))
            stage = folder(folder(folder(parent, ".orpheus"), "hooks"), op)
            fd = os.open("continuation.json", os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW, dir_fd=stage)
        except FileNotFoundError:
            return
        with os.fdopen(fd, "rb") as stream:
            info = os.fstat(fd)
            os.unlink("continuation.json", dir_fd=stage)
            if info.st_nlink != 1 or info.st_size > 5 << 20 or not stat.S_ISREG(info.st_mode):
                raise ValueError("invalid transfer")
            packet = json.loads(stream.read((5 << 20) + 1))
        try:
            data = read_context(packet, os.environ["ORPHEUS_SESSION_ID"], os.environ["ORPHEUS_RUN_ID"])
        except (OSError, KeyError, TypeError, ValueError, subprocess.SubprocessError):
            return
        if data:
            fd = os.open("context.json", os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o400, dir_fd=out)
            with os.fdopen(fd, "wb") as stream:
                stream.write(json.dumps(data, ensure_ascii=False).encode())


try:
    prepare_context()
except Exception:
    raise SystemExit("Protected context unavailable") from None
