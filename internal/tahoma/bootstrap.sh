# tahoma bootstrap: prepares a coworker's persistent home. Idempotent; tahoma runs it
# when the sandbox is first used by this tahoma process, when the coworker's repos,
# image, secrets, skills or setup.sh change, and every 30 minutes (which also fetches the
# repos).
# Inputs: $TAHOMA_HOME, $TAHOMA_REPOS ("name=url" words), optional $GITHUB_TOKEN,
# optional $SAGEOX_TOKEN, $TAHOMA_HARNESS, $TAHOMA_SANDBOX, when the revision has
# skills $TAHOMA_SKILLS (an archive of them in $TAHOMA_HOME) and $TAHOMA_SKILLS_SUM,
# and when it has a setup.sh $TAHOMA_SETUP (a file in $TAHOMA_HOME holding it).
set -u
# Tools in ~/.local/bin are found by name, here and in turns (launch in runner.go), so
# setup.sh, run again on a home that kept them, can skip them. The local and machine
# sandboxes share the HOME and PATH of whoever runs them, and keep that PATH.
if [ "${TAHOMA_SANDBOX:-}" != local ] && [ "${TAHOMA_SANDBOX:-}" != machine ]; then
  export PATH="${HOME:-$TAHOMA_HOME}/.local/bin:$PATH"
fi
cd "$TAHOMA_HOME"
mkdir -p memory repos conv runs

if [ ! -d memory/.git ]; then
  (cd memory && git init -q && git config user.email tahoma@localhost && git config user.name tahoma &&
    { [ -f README.md ] || printf '# Memory\n\nMarkdown notes kept between conversations. One topic per file.\n' > README.md; } &&
    git add -A && git commit -qm init) || echo "tahoma: memory init failed"
fi

if [ -n "${GITHUB_TOKEN:-}" ]; then
  # The token is read from the environment at use time, so it is never written to disk.
  git config --global credential.https://github.com.helper \
    '!f() { echo username=x-access-token; echo "password=$GITHUB_TOKEN"; }; f'
fi

# A failed fetch or clone is reported with what git said, on one line, since tahoma logs
# this output: which line says why differs (no access, no such repository).
for spec in ${TAHOMA_REPOS:-}; do
  name=${spec%%=*}; url=${spec#*=}
  if [ -d "repos/$name/.git" ]; then
    out=$(git -C "repos/$name" fetch -q --prune origin 2>&1) ||
      echo "tahoma: fetch $name failed: $(printf '%s' "$out" | tr -s '\n' ' ')"
  else
    # Clone beside the target and rename, so a half-finished clone is never mistaken
    # for a good one.
    rm -rf "repos/.$name.tmp"
    if out=$(git clone -q --filter=blob:none -- "$url" "repos/.$name.tmp" 2>&1); then
      mv "repos/.$name.tmp" "repos/$name"
    else
      echo "tahoma: clone $name failed: $(printf '%s' "$out" | tr -s '\n' ' ')"
    fi
  fi
done

read_ox_pid() {
  if command -v jq >/dev/null 2>&1; then
    (cd "$1" && ox daemon status --json 2>/dev/null | jq -r '.pid // empty' 2>/dev/null)
  else
    (cd "$1" && { ox daemon status --json 2>/dev/null | tr -d '\r\n'; printf '\n'; } |
      sed -n 's/.*"pid"[[:space:]]*:[[:space:]]*\([0-9][0-9]*\).*/\1/p')
  fi
}

if [ -n "${SAGEOX_TOKEN:-}" ] && command -v ox >/dev/null 2>&1; then
  # The local and machine sandboxes share the HOME of whoever runs them, so leave
  # their ox config alone.
  # Claude and Codex need no user-level hooks: turns start inside the repo, whose own
  # .claude/settings.json or .codex/hooks.json carries them, and user-level ones would
  # fire as well.
  # A running ox daemon keeps the SAGEOX_TOKEN it started with, and `ox daemon start`
  # does nothing while one runs. A turn's ox hooks start one in a SageOx repo even
  # before the coworker has a token, so a daemon whose environment holds another token,
  # or none, is restarted instead. Where /proc/$pid/environ cannot be read (e.g.,
  # macOS rex sandboxes), bootstrap tracks "$pid $ox_tok_sum" per repo in
  # .ox-daemon/$name (using a SHA-256 digest of SAGEOX_TOKEN, never writing the raw
  # token to disk) under a per-repo .ox-daemon/$name.lock directory and restarts the
  # daemon whenever the stamp is missing or differs in PID or token digest. On local
  # and machine sandboxes with an explicitly shared host SageOx login, the daemon is
  # the host user's and is never restarted; when sandbox.Local isolates ox per coworker
  # (TAHOMA_OX_ISOLATED=1), the daemon is coworker-owned and is restarted on token change.
  restartable=
  ox_tok_sum=
  if [ "${TAHOMA_SANDBOX:-}" != local ] && [ "${TAHOMA_SANDBOX:-}" != machine ]; then
    ox config set disposable_machine on >/dev/null 2>&1 || true
    if [ "${TAHOMA_HARNESS:-claude}" = opencode ]; then
      ox integrate install --opencode --user >/dev/null 2>&1 || echo "tahoma: ox integrate --opencode failed"
    fi
    restartable=1
  elif [ "${TAHOMA_OX_ISOLATED:-}" = 1 ]; then
    restartable=1
  fi
  if [ -n "$restartable" ]; then
    for cmd in "sha256sum" "shasum -a 256" "openssl dgst -sha256"; do
      bin=${cmd%% *}
      command -v "$bin" >/dev/null 2>&1 || continue
      ox_tok_sum=$(printf %s "$SAGEOX_TOKEN" | $cmd 2>/dev/null | sed -n 's/^.*= *//;s/^\([0-9a-fA-F]\{64\}\).*/\1/p' | tr 'A-F' 'a-f')
      [ -n "$ox_tok_sum" ] && break
    done
  fi
  boot_pid=$$
  for spec in ${TAHOMA_REPOS:-}; do
    name=${spec%%=*}
    [ -f "repos/$name/.sageox/config.json" ] || continue
    if [ -z "$restartable" ]; then
      (cd "repos/$name" && ox daemon start >/dev/null 2>&1) || echo "tahoma: ox daemon start failed in $name"
      continue
    fi
    (
      stamp=".ox-daemon/$name"
      lock=".ox-daemon/$name.lock"
      locked=
      trap 'if [ -n "${locked:-}" ]; then rm -rf "$lock"; locked=; fi' EXIT
      trap 'if [ -n "${locked:-}" ]; then rm -rf "$lock"; locked=; fi; exit 1' INT TERM
      if (umask 077 && mkdir -p .ox-daemon) 2>/dev/null; then
        i=0
        while [ "$i" -lt 100 ]; do
          if (umask 077 && mkdir "$lock") 2>/dev/null; then
            locked=1
            printf '%s\n' "$boot_pid" > "$lock/pid" 2>/dev/null || true
            break
          fi
          if [ ! -d "$lock" ]; then
            if (umask 077 && mkdir "$lock") 2>/dev/null; then
              locked=1
              printf '%s\n' "$boot_pid" > "$lock/pid" 2>/dev/null || true
            fi
            break
          fi
          holder=$(cat "$lock/pid" 2>/dev/null)
          if [ -n "$holder" ] && ! kill -0 "$holder" 2>/dev/null && rm -rf "$lock" 2>/dev/null; then
            i=$((i + 1))
            continue
          fi
          i=$((i + 1))
          sleep 0.1 2>/dev/null || sleep 1
        done
      else
        echo "tahoma: failed to prepare .ox-daemon for $name"
      fi
      op=start
      used_stamp=
      pid=$(read_ox_pid "repos/$name")
      if [ -n "$pid" ]; then
        if [ -r "/proc/$pid/environ" ]; then
          if [ "$(tr '\0' '\n' < "/proc/$pid/environ" | sed -n 's/^SAGEOX_TOKEN=//p')" != "$SAGEOX_TOKEN" ]; then
            op=restart
          fi
        else
          used_stamp=1
          if [ -z "$ox_tok_sum" ] || [ ! -f "$stamp" ] || [ "$(cat "$stamp" 2>/dev/null)" != "$pid $ox_tok_sum" ]; then
            op=restart
          fi
        fi
      fi
      if [ "$op" = restart ] && [ -n "$used_stamp" ]; then
        rm -f "$stamp"
      fi
      if (cd "repos/$name" && ox daemon $op >/dev/null 2>&1); then
        if [ -n "$ox_tok_sum" ]; then
          new_pid=$(read_ox_pid "repos/$name")
          if [ -n "$new_pid" ] && [ ! -r "/proc/$new_pid/environ" ]; then
            tmp="$stamp.tmp.$boot_pid"
            if ! (umask 077 && mkdir -p .ox-daemon && printf '%s %s\n' "$new_pid" "$ox_tok_sum" > "$tmp" && mv -f "$tmp" "$stamp") 2>/dev/null; then
              rm -f "$tmp" 2>/dev/null || true
              echo "tahoma: failed to save ox daemon stamp for $name"
            fi
          fi
        fi
      else
        echo "tahoma: ox daemon $op failed in $name"
      fi
    )
  done
fi

# Two turns can bootstrap at once. The skills and setup.sh steps below run under one lock,
# held until the script ends: without it, one could take a skill folder the other is still
# copying, which has no .tahoma file yet, for a hand-made one and remove it, and both
# could run setup.sh. It is taken after the ox daemons start, so they don't hold it. flock
# is in util-linux, in every Linux image tahoma builds; without it (a macOS test host)
# there is no lock. The local and machine sandboxes run neither step.
if [ "${TAHOMA_SANDBOX:-}" != local ] && [ "${TAHOMA_SANDBOX:-}" != machine ] &&
  command -v flock >/dev/null 2>&1; then
  exec 9>.bootstrap.lock && flock 9
fi

# The coworker's skills go where the harnesses look for a user's own skills: Claude Code
# reads ~/.claude/skills, Codex ~/.agents/skills, OpenCode both. Each folder tahoma
# installs holds a .tahoma file. A folder without one that has the name of one of the
# revision's skills is replaced, because the harness would read it instead: a coworker's
# copy of a skill, made there by hand, kept the revision's copy out. Other folders
# without the file are someone else's, such as skills a setup.sh installs, and are left
# alone. .skills-sum is the checksum of the set installed ($TAHOMA_SKILLS_SUM). When
# the set changed, tahoma's folders are all replaced; while it is the same, they are
# kept, so a skill a turn may be using is not reinstalled under it, and only a skill whose
# folder is missing or not tahoma's is installed again. A failed install fails the
# bootstrap. .skills-sum goes before a changed set is installed and comes back only when
# all of it is, so the folders of a set that failed partway are never taken for the set
# before it, as by a rollback; a missing .skills-sum counts as a change even when there
# are no skills.
# The local and machine sandboxes share the HOME of whoever runs them and get no skills.
if [ "${TAHOMA_SANDBOX:-}" != local ] && [ "${TAHOMA_SANDBOX:-}" != machine ]; then
  changed=
  if [ ! -f .skills-sum ] || [ "$(cat .skills-sum)" != "${TAHOMA_SKILLS_SUM:-}" ]; then
    changed=1
    rm -f .skills-sum
  fi
  t=
  fail() { echo "tahoma: $1"; [ -z "$t" ] || rm -rf "$t"; rm -f "${TAHOMA_SKILLS:-}" "${TAHOMA_SETUP:-}"; exit 1; }
  if [ -n "${TAHOMA_SKILLS:-}" ]; then
    t=$(mktemp -d .skills-new.XXXXXX) && tar -xf "$TAHOMA_SKILLS" -C "$t" || fail "unpacking skills failed"
  fi
  for d in "${HOME:-$TAHOMA_HOME}/.claude/skills" "${HOME:-$TAHOMA_HOME}/.agents/skills"; do
    if [ -n "$changed" ]; then
      for m in "$d"/*/.tahoma; do
        [ -f "$m" ] && rm -rf "${m%/.tahoma}"
      done
    fi
    [ -n "$t" ] || continue
    mkdir -p "$d" || fail "creating $d failed"
    for s in "$t"/*; do
      n=${s##*/}
      [ -f "$d/$n/.tahoma" ] && continue
      if [ -e "$d/$n" ] || [ -L "$d/$n" ]; then
        echo "tahoma: skill $n replaced a folder of that name in $d that tahoma had not installed"
        rm -rf "$d/$n" || fail "removing $d/$n failed"
      fi
      cp -R "$s" "$d/$n" && : > "$d/$n/.tahoma" || fail "installing skill $n in $d failed"
    done
  done
  [ -z "$t" ] || rm -rf "$t"
  [ -z "$changed" ] || printf %s "${TAHOMA_SKILLS_SUM:-}" > .skills-sum
fi
[ -z "${TAHOMA_SKILLS:-}" ] || rm -f "$TAHOMA_SKILLS"

# The coworker's setup.sh installs what it needs beyond the image. It runs last, so it can
# use the repos, with bash -e in $TAHOMA_HOME, once per machine for each version of it:
# $TAHOMA_HOME/setup.sh is a copy of the version that last ran to the end, which the
# coworker reads when it changes the script, and .setup-host is the hostname it ran on.
# Docker can give a coworker a new container on its old home volume (docker.go), which
# keeps the copy but not what setup.sh installed outside the home; a container's hostname
# is its ID, so setup.sh runs again there. Every E2B sandbox is e2b.local, and a new one
# has a new disk. Of two turns that bootstrap at once, the second waits for the lock taken
# above, then finds the copy. The script is run without the lock's descriptor, so a daemon
# it starts does not hold the lock. A failed run fails the bootstrap with the end of its
# output, all of which is kept in .setup.log. The local and machine sandboxes share the
# HOME of whoever runs them and run no setup.sh.
if [ "${TAHOMA_SANDBOX:-}" != local ] && [ "${TAHOMA_SANDBOX:-}" != machine ]; then
  if [ -z "${TAHOMA_SETUP:-}" ]; then
    rm -f setup.sh .setup-host
  else
    host=$(uname -n)
    if ! cmp -s "$TAHOMA_SETUP" setup.sh || [ "$(cat .setup-host 2>/dev/null)" != "$host" ]; then
      rm -f setup.sh .setup-host
      if ! bash -e "$TAHOMA_SETUP" >.setup.log 2>&1 9>&-; then
        echo "tahoma: setup.sh failed; the end of its output ($TAHOMA_HOME/.setup.log has all of it):"
        tail -n 20 .setup.log
        rm -f "$TAHOMA_SETUP"
        exit 1
      fi
      # Without the copy the coworker has nothing to read and the next bootstrap runs
      # setup.sh again, so failing to save it fails the bootstrap.
      cp "$TAHOMA_SETUP" setup.sh && printf %s "$host" >.setup-host ||
        { echo "tahoma: saving the copy of setup.sh failed"; rm -f setup.sh .setup-host "$TAHOMA_SETUP"; exit 1; }
    fi
  fi
fi
[ -z "${TAHOMA_SETUP:-}" ] || rm -f "$TAHOMA_SETUP"
echo "tahoma: bootstrap ok"
