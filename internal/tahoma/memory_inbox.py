"""Read or move a whole inbox in the sandbox. Never unlink or overwrite a note."""
import hashlib
import json
import os
import re
import stat
import sys
import tempfile

folder, expected, cutoff = sys.argv[1:]
cutoff = int(cutoff)
home = os.environ["TAHOMA_HOME"]
directory = os.O_DIRECTORY | os.O_NOFOLLOW | os.O_RDONLY
memory = os.open(os.path.join(home, "memory"), directory)


def snapshot(parent, name):
    fd = os.open(name, directory, dir_fd=parent)
    try:
        files = {}
        remaining = 65536
        with os.scandir(fd) as entries:
            for item in entries:
                if (len(files) >= 32 or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{0,119}\.md", item.name)
                        or item.name.lower() in ("agents.md", "readme.md", "claude.md", "skill.md")
                        or not item.is_file(follow_symlinks=False)):
                    raise ValueError()
                if cutoff and not re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}\.md", item.name):
                    raise ValueError()
                f = os.open(item.name, os.O_RDONLY | os.O_NONBLOCK | os.O_NOFOLLOW, dir_fd=fd)
                with os.fdopen(f, "rb") as stream:
                    info = os.fstat(f)
                    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_mode & 0o111:
                        raise ValueError()
                    if cutoff and info.st_mtime >= cutoff:
                        raise ValueError()
                    raw = stream.read(remaining + 1)
                remaining -= len(raw)
                if remaining < 0 or not raw.strip() or b"\0" in raw or raw.startswith(b"#!"):
                    raise ValueError()
                files[item.name] = raw.decode()
        data = json.dumps(files, sort_keys=True, ensure_ascii=False, separators=(",", ":")).encode()
        if len(files) < 2 or len(data) > 65536:
            raise ValueError()
        return data
    finally:
        os.close(fd)


try:
    data = snapshot(memory, folder)
except (FileNotFoundError, ValueError):
    sys.exit(3)
if not expected:
    sys.stdout.buffer.write(data)
elif hashlib.sha256(data).hexdigest() == expected:
    # One rename preserves open file handles, including a terminal's late writes.
    # A private fresh destination keeps earlier batches and any racing edits safe.
    archive = tempfile.mkdtemp(prefix="memory-archive-", dir=home)
    dest = os.open(archive, directory)
    os.rename(folder, folder, src_dir_fd=memory, dst_dir_fd=dest)
    try:
        if snapshot(dest, folder) != data:
            raise ValueError()
    except (OSError, ValueError):
        # A terminal edited the directory during the rename. Keep those bytes
        # in the next backup, without overwriting a newly recreated inbox.
        recovery = "recovered-" + os.urandom(16).hex()
        os.rename(folder, recovery, src_dir_fd=dest, dst_dir_fd=memory)
        sys.exit(4)
else:
    sys.exit(3)
