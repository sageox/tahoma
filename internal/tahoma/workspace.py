# Runs inside the sandbox with python3 -I -S. Nothing in the workspace is
# imported or executed. Never report a path, exception text or file data.
import base64
import hashlib
import json
import os
import re
import stat
import sys
import tempfile

directory = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
read_only = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK


def read_file(parent, name, limit):
    before = os.stat(name, dir_fd=parent, follow_symlinks=False)
    if not stat.S_ISREG(before.st_mode):
        sys.exit(6)
    with os.fdopen(os.open(name, read_only, dir_fd=parent), "rb") as f:
        st = os.fstat(f.fileno())
        if (not os.path.samestat(before, st) or st.st_nlink != 1
                or st.st_mode & 0o111 or st.st_size > limit):
            sys.exit(6)
        data = f.read(limit + 1)
        after = os.fstat(f.fileno())
        if (len(data) != st.st_size or after.st_nlink != 1
                or st.st_ctime_ns != after.st_ctime_ns):
            sys.exit(5)
        return data


def capture(home):
    try:
        root = os.open("workspace", directory, dir_fd=home)
    except FileNotFoundError:
        sys.exit(3)
    remaining = int(os.environ["TOTAL_LIMIT"])
    limit = int(os.environ["FILE_LIMIT"])
    for name in os.environ["WORKSPACE_NAMES"].split():
        if "/" in name or name.startswith("."):
            sys.exit(6)
        try:
            data = read_file(root, name, min(remaining, limit))
        except FileNotFoundError:
            print("-")
            continue
        remaining -= len(data)
        print(base64.b64encode(data).decode("ascii"))


def exists(home):
    try:
        st = os.stat("workspace", dir_fd=home, follow_symlinks=False)
    except FileNotFoundError:
        return False
    if not stat.S_ISDIR(st.st_mode):
        sys.exit(6)
    return True


def restore(home):
    source = os.environ["WORKSPACE_RESTORE"]
    if not re.fullmatch(r"\.workspace-[0-9a-f-]{36}", source):
        sys.exit(6)
    try:
        data = read_file(home, source, 1500000)
    finally:
        os.unlink(source, dir_fd=home)
    if hashlib.sha256(data).hexdigest() != os.environ["WORKSPACE_DIGEST"]:
        sys.exit(6)
    if exists(home):
        return
    os.fchdir(home)
    with tempfile.TemporaryDirectory(dir=".") as staging:
        target = os.open(staging, directory)
        try:
            for name, encoded in json.loads(data).items():
                if "/" in name or name.startswith("."):
                    sys.exit(6)
                flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW
                with os.fdopen(os.open(name, flags, 0o600, dir_fd=target), "wb") as out:
                    out.write(base64.b64decode(encoded, validate=True))
        finally:
            os.close(target)
        # A concurrent bootstrap can win. Publish all the files together
        # and never merge into a directory containing live work.
        if not exists(home):
            try:
                os.rename(staging, "workspace", dst_dir_fd=home)
            except OSError:
                if not exists(home):
                    raise


try:
    home = os.open(os.environ["TAHOMA_HOME"], directory)
    if sys.argv[1] == "restore":
        restore(home)
    else:
        capture(home)
except Exception:
    sys.exit(5)
