// Package sandbox runs shell scripts in a coworker's persistent machine. Every
// provider gives a machine found again by a stable name, a buffered Exec, and Remove.
// Long processes (harness turns) are started detached by the caller and tailed with
// short Execs, so no provider needs streaming or stdin to run them. The exception is a
// shell a person types into (Interactive), which E2B's and Nitro's sandboxes have.
package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Imported machines keep their original provider label. External names
// start with the label followed by the eight-digit deployment ID.
func machineLabel(name string) string {
	prefix, rest, _ := strings.Cut(name, "-")
	id, _, ok := strings.Cut(rest, "-")
	if ok && prefix != "" && len(id) == 8 {
		if _, err := strconv.ParseUint(id, 16, 32); err == nil {
			return prefix
		}
	}
	return "tahoma"
}

// Spec describes the machine a coworker wants.
type Spec struct {
	Name string // stable, e.g. "tahoma-3f9a1c2b-finch"; Ensure finds the machine by it
	// Image is a Docker image, an E2B template id, a Daytona snapshot, for Nitro
	// a size alias or an image, or a Rex server's address; "" =
	// provider default.
	Image string
	// Keep, if set, is how long E2B keeps the sandbox up after Ensure and each Keepalive
	// instead of 10 minutes, and Nitro instead of 50 minutes if it is longer, without
	// cutting short a longer time already asked for. Other providers ignore it.
	Keep time.Duration
}

// DefaultMaxOutput is the per-stream (stdout, stderr) byte limit Sandbox.Exec
// retains when ctx does not specify one via WithMaxOutput.
const DefaultMaxOutput int64 = 32 << 20

type maxOutputKey struct{}

// WithMaxOutput returns a copy of ctx asking Sandbox.Exec to retain at most limit
// bytes per stream (stdout and stderr). Values <= 0 fall back to DefaultMaxOutput.
func WithMaxOutput(ctx context.Context, limit int64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, maxOutputKey{}, limit)
}

// MaxOutput returns the per-stream output cap from ctx, or DefaultMaxOutput if unset
// or <= 0.
func MaxOutput(ctx context.Context) int64 {
	if ctx != nil {
		if v, ok := ctx.Value(maxOutputKey{}).(int64); ok && v > 0 {
			return v
		}
	}
	return DefaultMaxOutput
}

// Result is the outcome of one Exec.
type Result struct {
	Stdout          []byte
	Stderr          []byte
	Exit            int
	StdoutTruncated bool
	StderrTruncated bool
}

// Truncated reports whether either Stdout or Stderr was cut at the output cap.
func (r Result) Truncated() bool { return r.StdoutTruncated || r.StderrTruncated }

// CappedBuffer is an io.Writer that retains at most limit bytes and records whether
// more arrived. Excess bytes are discarded without error so child pipes never block
// or fail with SIGPIPE.
type CappedBuffer struct {
	limit     int64
	buf       bytes.Buffer // field, not embedded: io.Copy would otherwise call ReadFrom and bypass Write
	truncated bool
}

// NewCappedBuffer returns a CappedBuffer retaining at most limit bytes (clamped to >= 0).
func NewCappedBuffer(limit int64) *CappedBuffer {
	return &CappedBuffer{limit: max(limit, 0)}
}

func (c *CappedBuffer) Write(p []byte) (int, error) {
	rem := c.limit - int64(c.buf.Len())
	if int64(len(p)) > rem {
		if rem > 0 {
			c.buf.Write(p[:rem])
		}
		c.truncated = true
		return len(p), nil
	}
	_, _ = c.buf.Write(p)
	return len(p), nil
}

func capturedResult(stdout, stderr *CappedBuffer, exit int) Result {
	return Result{
		Stdout:          stdout.Bytes(),
		Stderr:          stderr.Bytes(),
		Exit:            exit,
		StdoutTruncated: stdout.Truncated(),
		StderrTruncated: stderr.Truncated(),
	}
}

// Bytes returns the retained bytes.
func (c *CappedBuffer) Bytes() []byte { return c.buf.Bytes() }

// String returns the retained bytes as a string.
func (c *CappedBuffer) String() string { return c.buf.String() }

// Truncated reports whether more than limit bytes were written.
func (c *CappedBuffer) Truncated() bool { return c.truncated }

// TruncateCopy returns at most limit bytes from b (copied into a fresh slice when cut
// so an oversized backing array is not retained) and reports whether b exceeded limit.
func TruncateCopy(b []byte, limit int64) ([]byte, bool) {
	if limit < 0 {
		limit = 0
	}
	if int64(len(b)) <= limit {
		return b, false
	}
	if limit == 0 {
		return nil, true
	}
	out := make([]byte, limit)
	copy(out, b[:limit])
	return out, true
}

// Provider creates or reattaches machines.
type Provider interface {
	// Ensure returns the running machine for spec.Name, creating it or starting it
	// if stopped. Files under Home survive a stop.
	Ensure(ctx context.Context, spec Spec) (Sandbox, error)
	// Remove deletes the machine for spec.Name and its files. No machine by that
	// name is not an error.
	Remove(ctx context.Context, spec Spec) error
}

// Finder is a Provider that can find a machine without making one (E2B's and Nitro's
// are). Tahoma reads a coworker's old machine with it when the coworker moves to
// another provider: Ensure there would make a machine again that the move has removed.
type Finder interface {
	// Find is Ensure for a machine that is there: it returns nil, and makes nothing, when
	// there is no machine by spec.Name.
	Find(ctx context.Context, spec Spec) (Sandbox, error)
}

// Resizer is a Provider whose running machine keeps the size and image it was made with
// until it stops, as a Nitro pod does, while the coworker's revision may have changed them.
type Resizer interface {
	// Resized says what the running machine for spec.Name has and what a new one for spec
	// would get, or "" for both when they are the same or no machine is running.
	Resized(ctx context.Context, spec Spec) (has, wants string, err error)
	// Restart stops that machine when Resized finds it differs, keeping its files, so that
	// the next Ensure makes one for spec. It is false when it stopped none.
	Restart(ctx context.Context, spec Spec) (bool, error)
}

// Sandbox is one persistent machine.
type Sandbox interface {
	// ID starts with the provider's name and a colon, such as "e2b:…": Tahoma tells by
	// the ID its turns recorded which provider a coworker's sandbox was in.
	ID() string
	// Home is the persistent directory; scripts see it as $TAHOMA_HOME.
	Home() string
	// Exec runs `sh -c script` in Home with env added, and waits.
	Exec(ctx context.Context, script string, env map[string]string) (Result, error)
	// Keepalive tells the provider the machine is in use, for providers that stop
	// idle machines while processes are still running (Daytona, E2B, Nitro).
	Keepalive(ctx context.Context) error
}

// Versioned is a Sandbox that knows which build of its image it was made from (only
// E2B's is). Outdated is true when that is not the image's latest build. Tahoma then
// replaces it, and other Tahoma processes bootstrap the new one only because its ID
// differs, so a provider whose sandboxes are Versioned must give each one a new ID.
type Versioned interface{ Outdated() bool }

// Interactive is a Sandbox a person can open a shell in (E2B's and Nitro's are).
type Interactive interface {
	// Shell starts a login shell on a terminal cols wide and rows high. Ending ctx ends
	// the shell's stream; only Close kills the shell.
	Shell(ctx context.Context, cols, rows int) (Shell, error)
}

// Shell is a shell on a terminal. Read returns what it prints, and io.EOF once it has
// exited; Write types into it, and Writes must not overlap.
type Shell interface {
	io.ReadWriteCloser
	Resize(cols, rows int) error
}

// FileWriter writes a file directly into a sandbox without passing its contents in any
// OS command's arguments.
type FileWriter interface {
	// WriteFile atomically writes data to path with mode 0o600, creating missing parent
	// directories with mode 0o700. A leading "~/" is expanded to the sandbox's home
	// directory (Home()). data must never appear (raw, encoded, or otherwise) in any
	// process's command-line arguments.
	WriteFile(ctx context.Context, path string, data []byte) error
}

// New returns the provider by name. Configuration comes from the environment:
// TAHOMA_DATA (local), E2B_API_KEY (e2b), DAYTONA_API_KEY and DAYTONA_API_URL (daytona),
// NITRO_ENDPOINT, NITRO_CA, NITRO_CLUSTER, NITRO_IMAGE, NITRO_DNS, and optional
// TAHOMA_AWS_REGION / AWS_REGION / AWS_DEFAULT_REGION (nitro), TAHOMA_REX_SERVERS and
// optional TAHOMA_REX_PROXY (rex).
func New(name, dataDir string, keys Keys) (Provider, error) {
	switch name {
	case "local", "":
		return &Local{Root: dataDir + "/sandboxes", ShareLocalSageOx: keys.LocalSageOxLogin}, nil
	case "docker":
		return Docker{Network: keys.DockerNetwork}, nil
	case "e2b":
		if keys.E2BAPIKey == "" {
			return nil, fmt.Errorf("e2b: E2B_API_KEY is not set")
		}
		apiURL := cmp.Or(keys.E2BAPIURL, "https://api.e2b.app")
		if err := ValidateEndpointURL(apiURL); err != nil {
			return nil, fmt.Errorf("e2b: E2B_API_URL %w", err)
		}
		return &E2B{APIKey: keys.E2BAPIKey, APIURL: apiURL, Domain: cmp.Or(keys.E2BDomain, "e2b.app")}, nil
	case "daytona":
		if keys.DaytonaAPIKey == "" {
			return nil, fmt.Errorf("daytona: DAYTONA_API_KEY is not set")
		}
		apiURL := cmp.Or(keys.DaytonaAPIURL, "https://app.daytona.io/api")
		if err := ValidateEndpointURL(apiURL); err != nil {
			return nil, fmt.Errorf("daytona: DAYTONA_API_URL %w", err)
		}
		return &Daytona{APIKey: keys.DaytonaAPIKey, APIURL: apiURL}, nil
	case "nitro":
		n, err := newNitro(keys)
		if err != nil {
			return nil, err
		}
		return n, nil
	case "rex":
		if len(keys.RexServers) == 0 {
			return nil, fmt.Errorf("rex: TAHOMA_REX_SERVERS is not set")
		}
		// Tahoma puts the tailnet's devices in place of each tag:… entry; here there are none.
		servers := slices.DeleteFunc(slices.Clone(keys.RexServers), func(s string) bool { return strings.HasPrefix(s, "tag:") })
		return &Rex{Servers: func(context.Context) ([]string, error) { return servers, nil }, Proxy: keys.RexProxy, Relay: rexRelay}, nil
	}
	return nil, fmt.Errorf("unknown sandbox provider %q (want local, docker, e2b, daytona, nitro or rex)", name)
}

// Keys are the remote and Docker sandbox providers' settings, read with Tahoma's at
// startup: E2B_API_KEY, E2B_API_URL, E2B_DOMAIN, DAYTONA_API_KEY, DAYTONA_API_URL,
// NITRO_* settings, TAHOMA_DOCKER_NETWORK,
// TAHOMA_AWS_REGION (or AWS_REGION / AWS_DEFAULT_REGION), TAHOMA_REX_SERVERS (a
// comma-separated list) and TAHOMA_REX_PROXY.
type Keys struct {
	E2BAPIKey, E2BAPIURL, E2BDomain                            string
	DaytonaAPIKey, DaytonaAPIURL                               string
	NitroEndpoint, NitroCA, NitroCluster, NitroImage, NitroDNS string
	NitroDomain, NitroNodePool                                 string
	NitroNamespace, NitroStorageClass                          string
	NitroBaseImageName, NitroLargeImageName                    string
	DockerNetwork                                              string
	AWSRegion                                                  string
	RexServers                                                 []string
	RexProxy                                                   string
	LocalSageOxLogin                                           bool
}

// KeysFrom reads the providers' settings with getenv.
func KeysFrom(getenv func(string) string) Keys {
	return Keys{
		E2BAPIKey: getenv("E2B_API_KEY"), E2BAPIURL: getenv("E2B_API_URL"), E2BDomain: getenv("E2B_DOMAIN"),
		DaytonaAPIKey: getenv("DAYTONA_API_KEY"), DaytonaAPIURL: getenv("DAYTONA_API_URL"),
		NitroEndpoint: getenv("NITRO_ENDPOINT"), NitroCA: getenv("NITRO_CA"), NitroCluster: getenv("NITRO_CLUSTER"),
		NitroImage: getenv("NITRO_IMAGE"), NitroDNS: getenv("NITRO_DNS"), NitroDomain: getenv("NITRO_DOMAIN"), NitroNodePool: getenv("NITRO_NODE_POOL"),
		NitroNamespace: getenv("NITRO_NAMESPACE"), NitroStorageClass: getenv("NITRO_STORAGE_CLASS"),
		NitroBaseImageName: getenv("NITRO_BASE_IMAGE_NAME"), NitroLargeImageName: getenv("NITRO_LARGE_IMAGE_NAME"),
		DockerNetwork: getenv("TAHOMA_DOCKER_NETWORK"),
		AWSRegion:     cmp.Or(getenv("TAHOMA_AWS_REGION"), getenv("AWS_REGION"), getenv("AWS_DEFAULT_REGION")),
		RexServers:    strings.FieldsFunc(getenv("TAHOMA_REX_SERVERS"), func(r rune) bool { return r == ',' || r == ' ' }),
		RexProxy:      getenv("TAHOMA_REX_PROXY"),
	}
}

// asciiLowerHost normalizes an ASCII hostname to lowercase and rejects non-ASCII
// hostnames so Unicode lookalikes (such as Turkish İ) are never conflated with ASCII.
func asciiLowerHost(host string) (string, bool) {
	b := make([]byte, len(host))
	for i := 0; i < len(host); i++ {
		c := host[i]
		if c >= 0x80 {
			return "", false
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		b[i] = c
	}
	return string(b), true
}

// isLoopbackHost reports whether host is localhost or a loopback IP literal,
// matching Go's httpproxy NO_PROXY bypass rules.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ValidateEndpointURL requires an https URL (or http only for loopback hosts)
// with a non-empty ASCII host and no userinfo, query string, or fragment. Error messages
// never echo raw inputs so credentials in malformed URLs cannot leak into logs.
func ValidateEndpointURL(raw string) error {
	return validateBaseURL(raw, false)
}

// ValidateInternalURL validates an internal service URL (such as TAHOMA_DOCKER_MCP_URL)
// requiring http or https, a non-empty ASCII host, and no userinfo, query string, or fragment.
func ValidateInternalURL(raw string) error {
	return validateBaseURL(raw, true)
}

func validateBaseURL(raw string, allowPlaintextRemote bool) error {
	if raw == "" {
		return errors.New("is empty")
	}
	if strings.ContainsAny(raw, " \t\r\n") {
		return errors.New("is not a valid URL")
	}
	if strings.ContainsAny(raw, "?#") {
		return errors.New("must not include a query string or fragment")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("is not a valid URL")
	}
	if u.User != nil {
		return errors.New("must not include userinfo")
	}
	hostname := u.Hostname()
	if u.Host == "" || hostname == "" {
		return errors.New("must include a host")
	}
	if strings.Contains(hostname, "%") {
		return errors.New("must not include an IPv6 zone")
	}
	if _, ok := asciiLowerHost(hostname); !ok {
		return errors.New("host must be ASCII")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if !allowPlaintextRemote && !isLoopbackHost(u.Hostname()) {
			return errors.New("must use https (http is allowed only for loopback hosts)")
		}
		return nil
	default:
		if allowPlaintextRemote {
			return errors.New("must use http or https")
		}
		return errors.New("must use https (or http for a loopback host)")
	}
}

// Names lists the providers New accepts.
func Names() []string { return []string{"local", "docker", "e2b", "daytona", "nitro", "rex"} }

// Withheld reports whether a host variable is one no sandbox may ever get, however
// the host's environment is passed on: TAHOMA_ASKER_KEY signs Tahoma-Asker stamps,
// TAHOMA_DREAM_API_KEY pays for service-wide inference,
// TAHOMA_SECRET_KEY seals stored secrets and session cookies,
// TAHOMA_OIDC_CLIENT_SECRET authenticates the dashboard's OIDC client, and
// TAHOMA_MIGRATION_DATABASE_URL carries privileged migration database credentials, so no
// sandbox environment may inherit any of them.
func Withheld(name string) bool {
	return name == "TAHOMA_DREAM_API_KEY" || name == "TAHOMA_ASKER_KEY" || name == "TAHOMA_OIDC_CLIENT_SECRET" ||
		name == "TAHOMA_SECRET_KEY" || name == "TAHOMA_MIGRATION_DATABASE_URL"
}

// hostEnv is the host's environment without the withheld variables.
func hostEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !Withheld(k) {
			env = append(env, kv)
		}
	}
	return env
}

// ShellQuote quotes s for POSIX sh.
func ShellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// validateWritePath checks that p names a writable file path rather than a directory or
// empty/NUL-containing string.
func validateWritePath(p string) error {
	if p == "" || p == "~" || strings.HasSuffix(p, "/") {
		return fmt.Errorf("invalid write path %q", p)
	}
	if strings.ContainsRune(p, 0) {
		return errors.New("write path contains NUL byte")
	}
	if base := path.Base(p); base == "." || base == ".." || base == "/" {
		return fmt.Errorf("invalid write path %q", p)
	}
	return nil
}

// resolveSandboxPath resolves p against home: a leading "~/" or relative path is joined
// onto home, and the result is cleaned.
func resolveSandboxPath(home, p string) (string, error) {
	if err := validateWritePath(p); err != nil {
		return "", err
	}
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home == "" {
			return "", fmt.Errorf("write path %q requires sandbox home directory", p)
		}
		p = strings.TrimRight(filepath.ToSlash(home), "/") + "/" + rest
	} else if !strings.HasPrefix(p, "/") {
		if home == "" {
			return "", fmt.Errorf("write path %q requires sandbox home directory", p)
		}
		p = strings.TrimRight(filepath.ToSlash(home), "/") + "/" + p
	}
	clean := path.Clean(p)
	if base := path.Base(clean); clean == "/" || clean == "." || base == "." || base == ".." || base == "/" {
		return "", fmt.Errorf("invalid write path %q", p)
	}
	return clean, nil
}

// relativeTarget extracts the coworker-home-relative path from p when home itself is
// relative (as from an older `Tahoma machine` daemon started with a relative root),
// stripping a leading "~/" or "<home>/" so callers do not double the prefix.
func relativeTarget(home, p string) (string, error) {
	if err := validateWritePath(p); err != nil {
		return "", err
	}
	cleanHome := path.Clean(filepath.ToSlash(home))
	slashP := filepath.ToSlash(p)
	cleanP := path.Clean(slashP)
	var rel string
	switch {
	case strings.HasPrefix(slashP, "~/"):
		rel = strings.TrimPrefix(slashP, "~/")
	case cleanP == cleanHome:
		return "", fmt.Errorf("invalid write path %q", p)
	case strings.HasPrefix(cleanP, cleanHome+"/"):
		rel = strings.TrimPrefix(cleanP, cleanHome+"/")
	default:
		rel = slashP
	}
	clean := path.Clean(rel)
	if base := path.Base(clean); clean == "." || clean == ".." || base == "." || base == ".." || base == "/" {
		return "", fmt.Errorf("invalid write path %q", p)
	}
	return clean, nil
}

// stageUploadWriteFile implements WriteFile for sandboxes with an HTTP file-upload API
// by creating a 0o700 staging directory in target's directory, uploading to a file inside
// it, verifying the byte count, setting 0o600, and atomically renaming onto target.
func stageUploadWriteFile(ctx context.Context, sb Sandbox, target string, data []byte, upload func(context.Context, string, []byte) error) error {
	resolved, err := resolveSandboxPath(sb.Home(), target)
	if err != nil {
		return err
	}
	dir := path.Dir(resolved)
	res, err := sb.Exec(ctx, `set -eu
umask 077
mkdir -p "$TAHOMA_WRITE_DIR"
mktemp -d "${TAHOMA_WRITE_DIR%/}/.tahoma-stage.XXXXXX"`, map[string]string{"TAHOMA_WRITE_DIR": dir})
	if err != nil {
		return err
	}
	if res.Exit != 0 {
		return fmt.Errorf("writing %s: %s", target, cmp.Or(strings.TrimSpace(string(res.Stderr)), fmt.Sprintf("exit %d", res.Exit)))
	}
	stage := strings.TrimRight(string(res.Stdout), "\r\n")
	if !strings.HasPrefix(stage, "/") {
		return fmt.Errorf("writing %s: unexpected staging directory %q", target, stage)
	}
	cleanupStage := func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, _ = sb.Exec(cctx, `rm -rf "$TAHOMA_WRITE_STAGE"`, map[string]string{"TAHOMA_WRITE_STAGE": stage})
	}
	if err := upload(ctx, stage+"/file", data); err != nil {
		cleanupStage()
		return err
	}
	res, err = sb.Exec(ctx, `set -eu
umask 077
f="$TAHOMA_WRITE_STAGE/file"
trap 'rm -rf "$TAHOMA_WRITE_STAGE"' EXIT
[ $(wc -c < "$f") -eq "$TAHOMA_WRITE_LEN" ]
[ ! -d "$TAHOMA_WRITE_TARGET" ] || { echo "target is a directory" >&2; exit 1; }
chmod 600 "$f"
mv -f "$f" "$TAHOMA_WRITE_TARGET"`, map[string]string{
		"TAHOMA_WRITE_STAGE":  stage,
		"TAHOMA_WRITE_TARGET": resolved,
		"TAHOMA_WRITE_LEN":    strconv.Itoa(len(data)),
	})
	if err != nil {
		cleanupStage()
		return err
	}
	if res.Exit != 0 {
		return fmt.Errorf("writing %s: %s", target, cmp.Or(strings.TrimSpace(string(res.Stderr)), fmt.Sprintf("exit %d", res.Exit)))
	}
	return nil
}

func multipartFileBody(field, filename string, data []byte) (*bytes.Buffer, string, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile(field, filename)
	if err != nil {
		return nil, "", err
	}
	if _, err := fw.Write(data); err != nil {
		return nil, "", err
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return &body, mw.FormDataContentType(), nil
}

// ExecWriteFile writes data to dst via chunked base64 Exec calls, for sandboxes that do
// not implement FileWriter (or machine daemons without the writefile capability). dst
// is a plain unquoted path; leading "~/" is expanded to sb.Home().
func ExecWriteFile(ctx context.Context, sb Sandbox, dst string, data []byte) error {
	var resolved string
	var err error
	if home := filepath.ToSlash(sb.Home()); home != "" && !strings.HasPrefix(home, "/") && !strings.HasPrefix(dst, "/") {
		var rel string
		if rel, err = relativeTarget(home, dst); err == nil {
			resolved = "./" + rel
		}
	} else {
		resolved, err = resolveSandboxPath(sb.Home(), dst)
	}
	if err != nil {
		return err
	}
	quoted := ShellQuote(resolved)
	part := ShellQuote(resolved + ".part-" + rand.Text()[:12])
	b64 := base64.StdEncoding.EncodeToString(data)
	script := `mkdir -p "$(dirname ` + quoted + `)" && : > ` + part + `.b64`
	cleanup := func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, _ = sb.Exec(cctx, `rm -f `+part+` `+part+`.b64`, nil)
	}
	for {
		if b64 == "" {
			script += ` && { [ ! -d ` + quoted + ` ] && base64 -d < ` + part + `.b64 > ` + part + ` && mv -f ` + part + ` ` + quoted + `; rc=$?; rm -f ` + part + ` ` + part + `.b64; exit $rc; }`
		}
		cctx, cancel := context.WithTimeout(ctx, time.Minute)
		res, err := sb.Exec(cctx, "umask 077; "+script, nil)
		cancel()
		if err != nil {
			cleanup()
			return err
		}
		if res.Exit != 0 {
			cleanup()
			return fmt.Errorf("writing %s: %s", dst, cmp.Or(strings.TrimSpace(string(res.Stderr)), fmt.Sprintf("exit %d", res.Exit)))
		}
		if b64 == "" {
			return nil
		}
		n := min(len(b64), 96<<10)
		script = `printf %s ` + b64[:n] + ` >> ` + part + `.b64`
		b64 = b64[n:]
	}
}

// withEnv prefixes script with exports, for providers whose exec API has no env field.
func withEnv(script string, env map[string]string) string {
	if len(env) == 0 {
		return script
	}
	var b strings.Builder
	for k, v := range env {
		b.WriteString("export ")
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(ShellQuote(v))
		b.WriteByte('\n')
	}
	b.WriteString(script)
	return b.String()
}

var errCrossOriginRedirect = errors.New("refusing cross-origin redirect")

func urlOrigin(u *url.URL) (scheme, host, port string, ok bool) {
	scheme = strings.ToLower(u.Scheme)
	hostPart, zone, hasZone := strings.Cut(u.Hostname(), "%")
	host, ok = asciiLowerHost(hostPart)
	if !ok || host == "" {
		return "", "", "", false
	}
	if hasZone {
		// IPv6 zone IDs name OS interfaces and are case-sensitive.
		host += "%" + zone
	}
	port = u.Port()
	if port == "" {
		switch scheme {
		case "https":
			port = "443"
		case "http":
			port = "80"
		}
	}
	return scheme, host, port, true
}

func sameOrigin(a, b *url.URL) bool {
	sa, ha, pa, okA := urlOrigin(a)
	sb, hb, pb, okB := urlOrigin(b)
	return okA && okB && sa == sb && ha == hb && pa == pb
}

// httpClient makes the E2B and Daytona calls, refusing cross-origin redirects so
// API credentials are never forwarded to another host or downgraded to HTTP.
var httpClient = &http.Client{
	Timeout: 10 * time.Minute,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 {
			if !sameOrigin(req.URL, via[0].URL) || (strings.EqualFold(req.URL.Scheme, "http") && !isLoopbackHost(req.URL.Hostname())) {
				return errCrossOriginRedirect
			}
			// Go strips Authorization on case-only host differences before CheckRedirect runs;
			// restore auth headers only after confirming the target has the same origin.
			for _, h := range []string{"Authorization", "X-API-Key"} {
				if req.Header.Get(h) == "" {
					if v := via[0].Header.Get(h); v != "" {
						req.Header.Set(h, v)
					}
				}
			}
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	},
}

// UpstreamError is an HTTP error from a sandbox provider's API: Provider, Method, Host,
// and Status name the failed call without exposing raw URLs or response bodies.
type UpstreamError struct {
	Provider string
	Method   string
	Host     string
	Status   int
}

func upstreamError(provider, method, host string, status int) *UpstreamError {
	return &UpstreamError{Provider: provider, Method: method, Host: host, Status: status}
}

func (e *UpstreamError) Error() string {
	if e.Host != "" {
		return fmt.Sprintf("%s %s %s: %d %s", e.Provider, e.Method, e.Host, e.Status, http.StatusText(e.Status))
	}
	return fmt.Sprintf("%s %s: %d %s", e.Provider, e.Method, e.Status, http.StatusText(e.Status))
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Host
}

// callJSON sends body, unless nil, as JSON to u with the header authKey set to
// authValue, and decodes the answer into out, unless nil. provider names the provider
// in errors.
func callJSON(ctx context.Context, provider, method, u, authKey, authValue string, body, out any) error {
	return callJSONLimit(ctx, provider, method, u, authKey, authValue, body, out, 1<<20)
}

func callJSONLimit(ctx context.Context, provider, method, u, authKey, authValue string, body, out any, maxRespBytes int64) error {
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return err
	}
	req.Header.Set(authKey, authValue)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		if errors.Is(err, errCrossOriginRedirect) {
			return fmt.Errorf("%s %s: %w", provider, method, errCrossOriginRedirect)
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return upstreamError(provider, method, hostOf(u), resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxRespBytes {
		return fmt.Errorf("%s %s %s: response exceeded %d bytes", provider, method, hostOf(u), maxRespBytes)
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}
