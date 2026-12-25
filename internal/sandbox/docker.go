package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// defaultImage is built via images/e2b/build.mjs --dockerfile.
const defaultImage = "tahoma-base:latest"

var dockerHome = regexp.MustCompile(`^/home/[a-zA-Z0-9_-]+$`)
var dockerNetworkName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// ValidateDockerNetwork checks that name is a safe Docker network name (not a CLI flag).
func ValidateDockerNetwork(name string) error {
	if !dockerNetworkName.MatchString(name) {
		return errors.New("must be an alphanumeric Docker network name (letters, digits, '.', '_', '-')")
	}
	return nil
}

// Docker runs one long-lived container per coworker, shelling out to the docker
// CLI. The named volume <name>-home on /home/user is the persistent workspace, so
// removing the container loses nothing. The acp harness uses the image's bundled
// Tahoma binary; mounting the host binary's directory would expose adjacent files.
type Docker struct {
	// Network, when non-empty, passes --network <Network> when creating coworker containers
	// so sibling containers in a Compose deployment can reach Tahoma over its network.
	Network string
}

func (d Docker) Ensure(ctx context.Context, spec Spec) (Sandbox, error) {
	image := spec.Image
	if image == "" {
		image = defaultImage
	}
	home := "/home/user"
	info, err := docker(ctx, "inspect", "-f", "{{.State.Running}}|{{range .Mounts}}{{.Name}}={{.Destination}}\n{{end}}", spec.Name)
	running, mounts, _ := strings.Cut(info, "|")
	switch {
	case err != nil: // no such container
		// host.docker.internal is how the harness reaches Tahoma's MCP server; Docker
		// Desktop defines it, Linux Docker only with this flag.
		args := []string{"run", "-d", "--name", spec.Name, "--label", "tahoma=1",
			"--add-host", "host.docker.internal:host-gateway",
			"--init", "-v", spec.Name + "-home:/home/user", "-w", "/home/user"}
		if d.Network != "" {
			if err := ValidateDockerNetwork(d.Network); err != nil {
				return nil, fmt.Errorf("docker network %q: %w", d.Network, err)
			}
			args = append(args, "--network", d.Network)
		}
		_, err = docker(ctx, append(args, "--entrypoint", "sleep", image, "infinity")...)
		if err != nil && (image == defaultImage || image == "tahoma-base") && strings.Contains(err.Error(), "Unable to find image") {
			return nil, fmt.Errorf("docker image %s is not built locally (run 'just sandbox-image'): %w", image, err)
		}
	default:
		// Imported containers can use a different account. Follow only the
		// coworker's own named volume mounted directly under /home.
		for _, m := range strings.Split(mounts, "\n") {
			volume, dest, ok := strings.Cut(strings.TrimSpace(m), "=")
			if ok && volume == spec.Name+"-home" && dockerHome.MatchString(dest) {
				home = dest
				break
			}
		}
		if strings.TrimSpace(running) != "true" {
			_, err = docker(ctx, "start", spec.Name)
		}
	}
	if err != nil {
		return nil, err
	}
	return dockerBox{name: spec.Name, home: home}, nil
}

// Remove deletes the container and its home volume. With -f, one that is already
// gone is not an error.
func (Docker) Remove(ctx context.Context, spec Spec) error {
	if _, err := docker(ctx, "rm", "-f", spec.Name); err != nil {
		return err
	}
	_, err := docker(ctx, "volume", "rm", "-f", spec.Name+"-home")
	return err
}

type dockerBox struct {
	name string
	home string
}

func (b dockerBox) ID() string   { return "docker:" + b.name }
func (b dockerBox) Home() string { return b.home }

func (b dockerBox) Exec(ctx context.Context, script string, env map[string]string) (Result, error) {
	home := b.Home()
	args := []string{"exec", "-w", home, "-e", "TAHOMA_HOME=" + home, "-e", "HOME=" + home}
	// "-e NAME" takes the value from the docker client's environment, so secrets
	// never appear on a command line other users can read with ps.
	cmd := exec.CommandContext(ctx, "docker")
	cmd.Env = hostEnv()
	for k, v := range env {
		args = append(args, "-e", k)
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.Args = append(append([]string{"docker"}, args...), b.name, "sh", "-c", script)
	limit := MaxOutput(ctx)
	out, errb := NewCappedBuffer(limit), NewCappedBuffer(limit)
	cmd.Stdout, cmd.Stderr = out, errb
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ctx.Err() == nil {
		// The container being gone is an infrastructure error, not the script's exit.
		if bytes.Contains(errb.Bytes(), []byte("No such container")) || bytes.Contains(errb.Bytes(), []byte("is not running")) {
			return Result{}, b.stoppedError(ctx, "docker exec", strings.TrimSpace(errb.String()))
		}
		return capturedResult(out, errb, ee.ExitCode()), nil
	}
	return capturedResult(out, errb, 0), err
}

func (b dockerBox) stoppedError(ctx context.Context, op, msg string) error {
	if strings.Contains(msg, "is not running") && dockerContainerOOMKilled(ctx, b.name) {
		return fmt.Errorf("%s: container %s OOMKilled: %s", op, b.name, msg)
	}
	return fmt.Errorf("%s: %s", op, msg)
}

func dockerContainerOOMKilled(ctx context.Context, name string) bool {
	ictx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := docker(ictx, "inspect", "-f", "{{.State.OOMKilled}}", name)
	return err == nil && strings.TrimSpace(out) == "true"
}

func (b dockerBox) Keepalive(context.Context) error { return nil }

const dockerWriteScript = `set -eu
umask 077
p=$TAHOMA_WRITE_PATH
case "$p" in
  ""|"~"|*/) echo "invalid write path" >&2; exit 1 ;;
  '~/'*) p="$HOME/${p#??}" ;;
  /*) ;;
  *) p="$TAHOMA_HOME/$p" ;;
esac
d=$(dirname "$p")
mkdir -p "$d"
tmp=$(mktemp "${d%/}/.tahoma-write.XXXXXX")
trap 'rm -f "$tmp"' EXIT
if [ "$TAHOMA_WRITE_LEN" -gt 0 ]; then
  head -c "$TAHOMA_WRITE_LEN" > "$tmp"
fi
[ $(wc -c < "$tmp") -eq "$TAHOMA_WRITE_LEN" ]
[ ! -d "$p" ] || { echo "target is a directory" >&2; exit 1; }
chmod 600 "$tmp"
mv -f "$tmp" "$p"
trap - EXIT`

// WriteFile streams non-empty data over docker exec -i stdin and writes it atomically to
// target with mode 0o600, creating missing parent directories with mode 0o700 and expanding
// leading "~/" via the container's $HOME.
func (b dockerBox) WriteFile(ctx context.Context, target string, data []byte) error {
	if err := validateWritePath(target); err != nil {
		return err
	}
	home := b.Home()
	args := []string{"exec"}
	if len(data) > 0 {
		args = append(args, "-i")
	}
	args = append(args,
		"-w", home,
		"-e", "TAHOMA_HOME="+home,
		"-e", "HOME="+home,
		"-e", "TAHOMA_WRITE_PATH",
		"-e", "TAHOMA_WRITE_LEN",
		b.name, "sh", "-c", dockerWriteScript,
	)
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(hostEnv(),
		"TAHOMA_WRITE_PATH="+target,
		"TAHOMA_WRITE_LEN="+strconv.Itoa(len(data)),
	)
	if len(data) > 0 {
		cmd.Stdin = bytes.NewReader(data)
	}
	limit := MaxOutput(ctx)
	out, errb := NewCappedBuffer(limit), NewCappedBuffer(limit)
	cmd.Stdout, cmd.Stderr = out, errb
	err := cmd.Run()
	if err == nil {
		return nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ctx.Err() == nil {
		if bytes.Contains(errb.Bytes(), []byte("No such container")) || bytes.Contains(errb.Bytes(), []byte("is not running")) {
			return b.stoppedError(ctx, "docker write", strings.TrimSpace(errb.String()))
		}
		return fmt.Errorf("docker write %s: %s", target, cmp.Or(strings.TrimSpace(errb.String()), err.Error()))
	}
	return fmt.Errorf("docker write %s: %w", target, err)
}

func docker(ctx context.Context, args ...string) (string, error) {
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("docker %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}
