"""E2B resource sample. Tahoma passes the free bytes below which it removes clean, idle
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

home = Path(os.environ["TAHOMA_HOME"]).resolve()
below, until, done, ended = int(sys.argv[1]), int(sys.argv[2]), sys.argv[3], sys.argv[4]
busy = set(sys.argv[5:])
remove_done = os.environ.get("TAHOMA_REMOVE_DONE", "1") != "0"
mem = {}
for line in Path("/proc/meminfo").read_text().splitlines():
    name, value = line.split(":", 1)
    if name in ("MemAvailable", "MemTotal"):
        mem[name] = int(value.split()[0]) * 1024


def free():
    fs = os.statvfs(home)
    return fs.f_bavail * fs.f_frsize


def working():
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


def leftovers():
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


deadline = time.monotonic() + 25
# A process the ended run's harness left in its conversation, such as an MCP server that
# outlives Claude Code, would keep the conversation's checkouts for good (working). Asked
# to stop, it gives them up; one still there after 5 seconds keeps them. The wrapper writes
# the exit file, which ends the turn, just before it exits, so it may still be there.
stopped = set()
give_up = time.monotonic() + 5
while time.monotonic() < give_up:
    stray = leftovers()
    if stray == []:
        break
    for pid in set(stray or ()) - stopped:
        try:
            os.kill(pid, signal.SIGTERM)
        except OSError:
            pass
        stopped.add(pid)
    time.sleep(0.1)
busy |= working()
reclaiming = free() < below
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
        reclaiming = reclaiming and free() < until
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
            if ((remove_done and conv.name == done) or reclaiming and free() < until) and conv.name not in working():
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
                      memory_total=mem["MemTotal"], memory_free=mem["MemAvailable"],
                      worktrees=total - reclaimed, busy=protected, clean_idle=clean_idle, kept=kept,
                      reclaimed=reclaimed, left_behind=left_behind, partial=partial)))
