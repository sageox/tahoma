set -e
boot_id() {
  if [ -r /proc/sys/kernel/random/boot_id ]; then
    tr -d ' \t\r\n' < /proc/sys/kernel/random/boot_id 2>/dev/null
  elif command -v sysctl >/dev/null 2>&1; then
    sysctl -n kern.boottime 2>/dev/null | tr -d ' \t\r\n'
  fi
}
proc_start() {
  if [ -r "/proc/$1/stat" ]; then
    stat=$(cat "/proc/$1/stat" 2>/dev/null) || return 1
    rest=${stat##*)}
    set -- $rest
    shift 19 2>/dev/null || return 1
    printf '%s' "$1"
  else
    TZ=UTC ps -o lstart= -p "$1" 2>/dev/null | tr -d ' \t\r\n'
  fi
}
write_pid() {
  p=$1; f=$2
  b=$(boot_id); st=$(proc_start "$p")
  if [ -n "$b" ] && [ -n "$st" ]; then
    printf '%s %s %s\n' "$p" "$b" "$st" > "$f.tmp"
  else
    printf '%s\n' "$p" > "$f.tmp"
  fi
  mv "$f.tmp" "$f"
}
# launched_attempt prints the attempt that launched the harness in run directory $1, as
# the launch wrote it beside the pid: 0 if the marker is another harness's (an older
# Tahoma replaced it), nothing if there is none. It reads at most a line of either file.
launched_attempt() {
  [ -f "$1/attempt" ] && [ ! -L "$1/attempt" ] || return 0
  m=$(head -c 128 "$1/attempt" 2>/dev/null | head -n 1)
  pl=$(head -c 128 "$1/pid" 2>/dev/null | head -n 1)
  [ -n "$m" ] || return 0
  case "$m" in
  *" $pl") [ -n "$pl" ] && echo "${m%% *}" || echo 0 ;;
  *) echo 0 ;;
  esac
}
alive() {
  [ -f "$1" ] || return 1
  read -r p b st < "$1" 2>/dev/null || return 1
  [ -n "$p" ] || return 1
  kill -0 "$p" 2>/dev/null || return 1
  if [ -z "$b" ] || [ -z "$st" ]; then
    return 0
  fi
  [ "$(boot_id)" = "$b" ] && [ "$(proc_start "$p")" = "$st" ]
}
acquire_lock() {
  if command -v flock >/dev/null 2>&1; then
    exec 9>"$1/lock" && flock 9
    return $?
  fi
  ld="$1/lock.d"
  i=0
  while ! mkdir "$ld" 2>/dev/null; do
    if [ -n "$(find "$ld" -maxdepth 0 -mmin +1 2>/dev/null)" ]; then
      rmdir "$ld" 2>/dev/null || rm -rf "$ld" 2>/dev/null || true
      continue
    fi
    i=$((i + 1))
    [ "$i" -ge 700 ] && return 1
    sleep 0.1
  done
  trap 'rmdir "'"$ld"'" 2>/dev/null || true' EXIT
}
# The harness's wrapper leads its process group; a process the harness started can stay in
# the group after the wrapper died. A group's id is its leader's pid: a group with that id
# but no process of that pid is what is left of the harness's, while a live process with
# that pid that isn't the wrapper (alive) has reused it, and its group isn't the harness's.
harness_left() {
  [ -f "$1" ] && read -r p _ < "$1" 2>/dev/null && [ -n "$p" ] && ! kill -0 "$p" 2>/dev/null && kill -0 -"$p" 2>/dev/null
}
signal_harness() {
  if alive "$2"; then kill -$1 -"$p" 2>/dev/null || kill -$1 "$p"
  elif harness_left "$2"; then kill -$1 -"$p" 2>/dev/null; fi
  true
}
# harness_state prints one state token describing the harness process in directory $1.
# Liveness is checked before exit so a wrapper that finishes and exits mid-probe
# cannot appear vanished before its exit file is observed.
harness_state() {
  _hs_d=$1
  if alive "$_hs_d/pid"; then _hs_p=alive
  elif harness_left "$_hs_d/pid"; then _hs_p=group
  elif [ -f "$_hs_d/pid" ]; then _hs_p=dead
  else _hs_p=none; fi

  if [ -f "$_hs_d/exit" ]; then
    if [ -r "$_hs_d/exit" ] && _hs_e=$(tr -d ' \t\r\n' < "$_hs_d/exit" 2>/dev/null); then
      case "$_hs_e" in
        ''|*[!0-9]*) _hs_e=bad ;;
      esac
    else
      _hs_e=bad
    fi
  else
    _hs_e=
  fi

  if [ "$_hs_e" = bad ]; then
    case "$_hs_p" in
      alive) echo "unknown:alive" ;;
      group) echo "unknown:group" ;;
      *)     echo "unknown" ;;
    esac
  elif [ -n "$_hs_e" ]; then
    case "$_hs_p" in
      alive) echo "exited:$_hs_e:alive" ;;
      group) echo "exited:$_hs_e:group" ;;
      *)     echo "exited:$_hs_e" ;;
    esac
  else
    case "$_hs_p" in
      alive) echo "running" ;;
      group) echo "vanished:group" ;;
      dead)  echo "vanished" ;;
      *)     echo "not_started" ;;
    esac
  fi
}
d="$TAHOMA_HOME/runs/7"; c="$TAHOMA_HOME/conv/42"
mkdir -p "$d" "$c"
# A launch can outlive its Exec: E2B may pause the sandbox partway through one, and the
# retry's Ensure resumes the sandbox, launch and all (envd also keeps a script running after
# its stream ends). Without the lock both launches could pass the checks below and start a
# harness each, and the first to end would write the exit file Tahoma takes as the end of
# the turn. acquire_lock uses flock when available and falls back to mkdir on hosts without it.
acquire_lock "$d"
if alive "$d/pid"; then echo "tahoma: already running"; launched_attempt "$d"; exit 0; fi
# A harness still running or already finished (including when exit isn't valid yet while
# the process is alive) is reattached to rather than run again.
_hs=$(harness_state "$d") || exit 2
case "$_hs" in
  running|exited:*|unknown:alive) echo "tahoma: already running"; launched_attempt "$d"; exit 0 ;;
esac
# The detached wrapper inherits the conversation lock even if Tahoma restarts.
# Its harness closes fd 8 so daemons it starts cannot inherit the lock forever.
if command -v flock >/dev/null 2>&1; then exec 8<"$c"; flock -s 8; fi
if [ -d "$TAHOMA_HOME/repos/tahoma/.git" ] && [ ! -e "$c/tahoma" ]; then
  repo="$TAHOMA_HOME/repos/tahoma"; branch="tahoma/conv-42"
  if git -C "$repo" show-ref --verify --quiet "refs/heads/$branch"; then
    git -C "$repo" worktree add -q "$c/tahoma" "$branch"
  else
    git -C "$repo" worktree add -q -b "$branch" "$c/tahoma" origin/HEAD 2>/dev/null ||
      git -C "$repo" worktree add -q --detach "$c/tahoma"
  fi
fi
if [ -d "$TAHOMA_HOME/repos/web/.git" ] && [ ! -e "$c/web" ]; then
  repo="$TAHOMA_HOME/repos/web"; branch="tahoma/conv-42"
  if git -C "$repo" show-ref --verify --quiet "refs/heads/$branch"; then
    git -C "$repo" worktree add -q "$c/web" "$branch"
  else
    git -C "$repo" worktree add -q -b "$branch" "$c/web" origin/HEAD 2>/dev/null ||
      git -C "$repo" worktree add -q --detach "$c/web"
  fi
fi
rm -f "$d/exit" "$d/exit.tmp" "$d/out.jsonl" "$d/attempt" "$d/oom_before" "$d/oom_after" "$d/oom_after.tmp"
printf %s 'Y2QgIiRUQUhPTUFfSE9NRS9jb252LzQyIiB8fCBleGl0IDk3Cmg9JChjb21tYW5kIC12ICdjb2RleCcpIHx8IGg9J2NvZGV4JwppZiBbICIke1RBSE9NQV9TQU5EQk9YOi19IiAhPSBsb2NhbCBdICYmIFsgIiR7VEFIT01BX1NBTkRCT1g6LX0iICE9IG1hY2hpbmUgXTsgdGhlbgogIGV4cG9ydCBQQVRIPSIkSE9NRS8ubG9jYWwvYmluOiRQQVRIIgpmaQpleGVjICIkaCIgJ2V4ZWMnICctLWpzb24nICctJwo=' | base64 -d > "$d/cmd.sh"
_of=
if [ -r /sys/fs/cgroup/memory.events ]; then _of=/sys/fs/cgroup/memory.events
elif [ -r /sys/fs/cgroup/memory/memory.oom_control ]; then _of=/sys/fs/cgroup/memory/memory.oom_control; fi
if [ -n "$_of" ]; then
  while IFS= read -r _l || [ -n "$_l" ]; do printf '%s\n' "$_l"; done < "$_of" > "$d/oom_before" 2>/dev/null || true
fi
if command -v setsid >/dev/null 2>&1; then S=setsid; else S=; set -m; fi
# Without the lock's descriptor: a harness holding the lock would keep a retry's launch
# waiting for the end of the turn rather than finding the harness running.
nohup $S sh -c 'sh "$1/cmd.sh" 8>&- > "$1/out.jsonl" 2> "$1/err.log"; _rc=$?; _of=; if [ -r /sys/fs/cgroup/memory.events ]; then _of=/sys/fs/cgroup/memory.events; elif [ -r /sys/fs/cgroup/memory/memory.oom_control ]; then _of=/sys/fs/cgroup/memory/memory.oom_control; fi; if [ -n "$_of" ]; then while IFS= read -r _l || [ -n "$_l" ]; do printf "%s\n" "$_l"; done < "$_of" > "$1/oom_after.tmp" 2>/dev/null && mv "$1/oom_after.tmp" "$1/oom_after" 2>/dev/null || true; fi; echo $_rc > "$1/exit.tmp" && mv "$1/exit.tmp" "$1/exit"' tahoma "$d" < /dev/null > /dev/null 2>&1 9>&- &
write_pid $! "$d/pid"
printf '%s %s\n' "${TAHOMA_ATTEMPT:-}" "$(head -c 128 "$d/pid" | head -n 1)" > "$d/attempt"
