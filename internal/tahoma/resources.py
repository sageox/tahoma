"""Sandbox resource sample. Tahoma passes the free bytes below which it removes clean, idle
checkouts and the free bytes at which it stops, a conversation whose clean checkouts go
whatever the free space and the run that just ended in it (0 and 0 for none), then queued
and running conversation IDs."""
import fcntl
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import time

# Cgroup v1 unlimited memory.limit_in_bytes sentinels approach 2^63; ignore limits >= 1 EiB.
_MAX_FINITE_LIMIT = 1 << 60


def _read_int(path):
    try:
        raw = path.read_text().strip()
        if raw.isdigit():
            return int(raw)
    except (OSError, ValueError):
        pass
    return None


def _read_kv_ints(path):
    try:
        lines = path.read_text().splitlines()
    except OSError:
        return None
    out = {}
    for line in lines:
        parts = line.split()
        if len(parts) >= 2 and parts[1].isdigit():
            out[parts[0]] = int(parts[1])
    return out


def read_host_memory(meminfo_path=Path("/proc/meminfo")):
    """Read host total and available memory in bytes from /proc/meminfo, falling back
    to POSIX sysconf (and vm_stat on macOS) when /proc/meminfo is unavailable."""
    total = free_mem = 0
    try:
        mem = {}
        for line in meminfo_path.read_text().splitlines():
            if ":" not in line:
                continue
            name, value = line.split(":", 1)
            if name in ("MemAvailable", "MemTotal", "MemFree"):
                mem[name] = int(value.split()[0]) * 1024
        total = mem.get("MemTotal", 0)
        free_mem = mem.get("MemAvailable", mem.get("MemFree", 0))
    except (OSError, ValueError):
        pass
    if total <= 0 and meminfo_path == Path("/proc/meminfo"):
        try:
            page = os.sysconf("SC_PAGE_SIZE")
            phys = os.sysconf("SC_PHYS_PAGES")
            if page > 0 and phys > 0:
                total = page * phys
            try:
                avail = os.sysconf("SC_AVPHYS_PAGES")
                if page > 0 and avail >= 0:
                    free_mem = page * avail
            except (OSError, ValueError):
                if sys.platform == "darwin" and page > 0:
                    try:
                        out = subprocess.run(
                            ["vm_stat"],
                            stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
                            timeout=2, check=True, text=True,
                        ).stdout
                        pages = 0
                        for line in out.splitlines():
                            if ":" not in line:
                                continue
                            k, v = line.split(":", 1)
                            if k.strip() in ("Pages free", "Pages inactive", "Pages speculative"):
                                val = v.strip().rstrip(".")
                                if val.isdigit():
                                    pages += int(val)
                        free_mem = pages * page
                    except (OSError, subprocess.SubprocessError, ValueError):
                        free_mem = 0
        except (OSError, ValueError):
            pass
    if total > 0:
        free_mem = min(max(free_mem, 0), total)
    else:
        free_mem = 0
    return total, free_mem


def read_memory(cgroup_root=Path("/sys/fs/cgroup"), meminfo_path=Path("/proc/meminfo")):
    """Return container-accurate memory_total, memory_free, oom_kills, and oom_events.

    Reads cgroup v2 first (/sys/fs/cgroup/memory.{max,current,events}), then cgroup v1
    (/sys/fs/cgroup/memory/memory.{limit_in_bytes,usage_in_bytes,oom_control}), falling back
    to host memory (/proc/meminfo or sysconf) when no finite cgroup limit (< host MemTotal)
    applies."""
    host_total, host_free = read_host_memory(meminfo_path)

    v2_max = cgroup_root / "memory.max"
    v2_cur = cgroup_root / "memory.current"
    v2_events = cgroup_root / "memory.events"

    v1_dir = cgroup_root / "memory"
    v1_max = v1_dir / "memory.limit_in_bytes"
    v1_cur = v1_dir / "memory.usage_in_bytes"
    v1_oom = v1_dir / "memory.oom_control"

    limit = current = None
    if v2_max.exists() and v2_cur.exists():
        limit = _read_int(v2_max)
        current = _read_int(v2_cur)
    elif v1_max.exists() and v1_cur.exists():
        limit = _read_int(v1_max)
        current = _read_int(v1_cur)

    if (
        limit is not None
        and current is not None
        and 0 < limit < _MAX_FINITE_LIMIT
        and (host_total <= 0 or limit < host_total)
    ):
        memory_total = limit
        memory_free = max(limit - current, 0)
    else:
        memory_total = host_total
        memory_free = host_free

    oom_kills = 0
    oom_events = 0
    events = _read_kv_ints(v2_events)
    if events is not None:
        oom_events = events.get("oom", 0)
        oom_kills = events.get("oom_kill", 0)
    else:
        ctrl = _read_kv_ints(v1_oom)
        if ctrl is not None:
            oom_kills = ctrl.get("oom_kill", 0)
            oom_events = ctrl.get("oom", 0)

    return dict(
        memory_total=memory_total,
        memory_free=memory_free,
        oom_kills=oom_kills,
        oom_events=oom_events,
    )


def free(home):
    fs = os.statvfs(home)
    return fs.f_bavail * fs.f_frsize


def working(home):
    """Conversations a process works in: interactive shells, and processes left behind by earlier turns."""
    convs = set()
    for cwd in Path("/proc").glob("[0-9]*/cwd"):
        try:
            parts = cwd.readlink().relative_to(home / "conv").parts
            if parts:
                convs.add(parts[0])
        except (OSError, ValueError):
            continue
    return convs


def leftovers(home, done, ended):
    """Processes the ended run's harness left in its conversation, or None while the run's
    wrapper is still there. launch starts the wrapper with setsid, so the pid it recorded
    is the session's ID; once that pid is gone, the harness has ended, and what is left of
    the session outlived it."""
    try:
        parts = (home / "runs" / ended / "pid").read_text().split()
        if not parts:
            return []
        sid = int(parts[0])
        os.kill(sid, 0)
        return None
    except ProcessLookupError:
        pids = []
        for proc in Path("/proc").glob("[0-9]*"):
            try:
                if os.getsid(int(proc.name)) == sid and (proc / "cwd").readlink().is_relative_to(home / "conv" / done):
                    pids.append(int(proc.name))
            except OSError:
                continue
        return pids
    except (OSError, ValueError):
        return []


def gone(tree):
    """Whether the checkout's branch was pushed and its remote branch deleted since, as when its
    pull request merged: git calls the branch's upstream gone."""
    branch = git(tree, "branch", "--show-current")
    return bool(branch) and git(tree, "for-each-ref", "--format=%(upstream:track)", b"refs/heads/" + branch) == b"[gone]"


def git(path, *args):
    # A new Nitro pod changes the ctime of every file on the home volume. Trusting ctime,
    # status then reads every file of a checkout, every time, as --no-optional-locks keeps
    # it from saving what it found: 6 s for 35,000 files, past the timeout.
    return subprocess.run(
        ["git", "--no-optional-locks", "-c", "core.fsmonitor=false", "-c", "core.trustctime=false", "-C", path, *args],
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL,
        timeout=5, check=True,
    ).stdout.strip()


def main():
    home = Path(os.environ["TAHOMA_HOME"]).resolve()
    below, until, done, ended = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3], sys.argv[4]
    busy = set(sys.argv[5:])
    remove_done = os.environ.get("TAHOMA_REMOVE_DONE", "1") != "0"
    mem = read_memory()

    deadline = time.monotonic() + 25
    # A process the ended run's harness left in its conversation, such as an MCP server that
    # outlives Claude Code, would keep the conversation's checkouts for good (working). Asked
    # to stop, it gives them up; one still there after 5 seconds keeps them. The wrapper writes
    # the exit file, which ends the turn, just before it exits, so it may still be there.
    stopped = set()
    give_up = time.monotonic() + 5
    while time.monotonic() < give_up:
        stray = leftovers(home, done, ended)
        if stray == []:
            break
        for pid in set(stray or ()) - stopped:
            try:
                os.kill(pid, signal.SIGTERM)
            except OSError:
                pass
            stopped.add(pid)
        time.sleep(0.1)
    busy |= working(home)
    reclaiming = free(home) < below
    partial = 0
    total = protected = clean_idle = kept = reclaimed = left_behind = 0
    convs = [p for p in (home / "conv").glob("[0-9]*") if p.name.isdecimal() and not p.is_symlink() and p.is_dir()]
    # The named conversation goes first, before the deadline can cut the scan short. Then,
    # as conversation IDs only grow, the oldest conversations lose their checkouts first.
    for conv in sorted(convs, key=lambda p: (p.name != done, int(p.name))):
        trees = [p for p in conv.iterdir() if not p.is_symlink() and (p / ".git").is_file()]
        total += len(trees)
        fd = os.open(conv, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
        try:
            if conv.name in busy:
                protected += len(trees)
                continue
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                protected += len(trees)
                continue
            reclaiming = reclaiming and free(home) < until
            if not reclaiming and (not remove_done or conv.name != done):
                # A report is a point-in-time observation. Release the lock immediately
                # so scanning a large checkout never holds up an incoming turn.
                fcntl.flock(fd, fcntl.LOCK_UN)
            for tree in trees:
                if time.monotonic() > deadline:
                    partial = 1
                    break
                try:
                    gitdir = Path(os.fsdecode(git(tree, "rev-parse", "--absolute-git-dir")))
                    if gitdir.parent != home / "repos" / tree.name / ".git" / "worktrees":
                        kept += 1
                        continue
                    if any((gitdir / name).exists() for name in (
                        "locked", "index.lock", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD",
                        "BISECT_START", "rebase-apply", "rebase-merge", "sequencer",
                    )):
                        kept += 1
                        continue
                    # Removal loses ignored files, such as installed dependencies and build output,
                    # and the conversation's next turn starts on the conversation's branch, whatever
                    # this checkout had checked out. A commit no remote has, or a changed or
                    # untracked file, keeps the checkout. A commit on a branch whose upstream is
                    # gone was pushed, as unpushedScript counts it too, and the branch stays.
                    if git(tree, "rev-list", "-n1", "HEAD", "--not", "--remotes") and not gone(tree):
                        kept += 1
                        continue
                    if git(tree, "status", "--porcelain", "--ignore-submodules=none", "-unormal"):
                        kept += 1
                        continue
                except (OSError, subprocess.SubprocessError):
                    continue
                # Still holding the lock: a launch in this conversation waits for it, then checks
                # the conversation's branch out again. launch only checks that the directory
                # exists, so the checkout moves aside before any of it is deleted: git worktree
                # remove deletes the files first and, if it fails partway, leaves part of them
                # where launch looks.
                if ((remove_done and conv.name == done) or reclaiming and free(home) < until) and conv.name not in working(home):
                    trash = conv / f".{tree.name}.removing.{time.time_ns()}"
                    try:
                        tree.rename(trash)
                    except OSError:
                        clean_idle += 1
                        continue
                    reclaimed += 1
                    shutil.rmtree(gitdir, ignore_errors=True)  # git's record of the checkout; the branch stays
                    shutil.rmtree(trash, ignore_errors=True)
                    if gitdir.exists() or trash.exists():
                        left_behind += 1
                    continue
                clean_idle += 1
        finally:
            os.close(fd)

    fs = os.statvfs(home)
    print(json.dumps(dict(disk_total=fs.f_blocks * fs.f_frsize, disk_free=fs.f_bavail * fs.f_frsize,
                          inodes_total=fs.f_files, inodes_free=fs.f_favail,
                          memory_total=mem["memory_total"], memory_free=mem["memory_free"],
                          oom_kills=mem["oom_kills"], oom_events=mem["oom_events"],
                          worktrees=total - reclaimed, busy=protected, clean_idle=clean_idle, kept=kept,
                          reclaimed=reclaimed, left_behind=left_behind, partial=partial)))


if __name__ == "__main__":
    main()
