package sandbox

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/coder/websocket"
	"github.com/sageox/tahoma/internal/albauth"
	"github.com/sageox/tahoma/internal/sandbox/kube"
)

// Nitro runs each coworker's sandbox as a pod in an EKS cluster, every pod in a VM of its
// own (Nitro Sandboxes: runtimeClassName isolated-sandbox), with the coworker's home on an
// EBS volume that outlives the pod. Tahoma calls the cluster's API server itself: REST
// for the pod and its volume, and exec over WebSocket for commands and shells, with a
// token made from Tahoma's own AWS identity.
//
// The pod is named for the sandbox, so when two Tahoma tasks Ensure at once the API
// server makes one pod and refuses the other create (409), and that task uses the pod.
// A Nitro Sandbox can't be paused, so a pod runs until 50 minutes after its last Keepalive,
// or longer while git gc runs (nitroWatchdog), and the next Ensure makes a new one on the
// same volume. A new pod has a
// new ID and hostname, so Tahoma bootstraps it and setup.sh runs again (bootstrap.sh).
// Every new pod runs the image's current build. Nitro's sandboxes aren't Versioned:
// Tahoma replaces an outdated sandbox with Remove, which here deletes the volume too.
// A running pod keeps the size it was made with; Restart stops one whose size the
// coworker's revision has changed, keeping the volume.
type Nitro struct {
	domain, nodePool              string
	apiPrefix, storageClass       string
	baseImageName, largeImageName string
	Endpoint                      string // the API server's URL
	Image                         string // the container image both size aliases run
	DNS                           string // the nameserver pods use; the cluster has no DNS add-on

	client  *http.Client // trusts the cluster's CA; REST calls and exec handshakes
	presign func(context.Context) (string, error)
	kcOnce  sync.Once
	kc      *kube.Client
}

// The tests change these: a pod's spec carries the paths, so a fake API server can run its
// scripts on the machine running the tests, and the fake's streams ping in milliseconds.
var (
	nitroHome = "/home/user"       // the home volume, where the image keeps its own home
	nitroKeep = "/run/tahoma/keep" // an emptyDir holding Keepalive's files
	nitroProc = "/proc"            // where the watchdog looks for a running git gc
	nitroPoll = 500 * time.Millisecond
	nitroPing = 30 * time.Second
	// nitroRemoveWait is how long Remove waits for a deleted pod and volume to go: the pod
	// stops within its 10 s grace period, and the volume goes once no pod mounts it.
	nitroRemoveWait = time.Minute
)

const (
	nitroBase  = "tahoma-base"
	nitroLarge = "tahoma-base-large"

	// nitroIdle is how long a pod runs after its last Keepalive, unless Spec.Keep asks
	// for longer. Every new pod runs setup.sh again, and on E2B the busiest coworker's
	// sandbox went from paused to running 71 times in 19.6 hours.
	nitroIdle = 50 * time.Minute
	// A pod nitroAge old stops once nothing has asked for time for nitroQuiet, so the
	// pod of a coworker that is never idle for nitroIdle still moves to new images.
	nitroAge   = 24 * time.Hour
	nitroQuiet = 10 * time.Minute
	nitroWatch = 30 * time.Second // how often the watchdog looks
	// nitroMargin is how long before its caller's deadline Ensure stops polling, so that
	// the error saying what held the pod up has time to reach the caller.
	nitroMargin = 15 * time.Second
	// nitroFailures is how many failed requests end an Ensure.
	nitroFailures = 3
	// EKS takes a token for 15 minutes after it is signed.
	nitroTokenFor = 10 * time.Minute
)

// Each pod's network limits, above AWS's defaults for a Nitro Sandbox (after each value).
// A pod gets the values it was made with.
const (
	nitroBandwidth = "1G"    // bits/s each way; 100M
	nitroPackets   = "15000" // packets/s each way; 1500
	nitroConntrack = "16384" // tracked connections; 4096, and at most 65536
	nitroDNSRate   = "512"   // DNS queries/s; 100, and at most 512
)

// nitroSeed runs as root in the init container, before the box: $1 is the image's home
// and $2 the home volume. It copies into the volume what the image's home has and the
// volume lacks (-n where cp has no --update=none, before coreutils 9.3). Pids recorded
// by an earlier pod are deleted: a new pod's processes reuse them, and Tahoma takes a
// harness, or tailscaled, as running when kill -0 finds its pid. So is gc.log.lock in the
// clones in repos/ and ox's: an automatic git gc holds it while it runs in the background,
// a pod that stops under it leaves it behind, and every later automatic gc in that clone
// then exits without repacking, so the clone's packs pile up. find, unlike a glob, follows
// no symlink the volume holds, so one can't loop the search or point it off the volume,
// and stops at the depth of each clone's lock; a volume without repos/ or ox's folder is
// not an error. A failed copy, as on a full volume, or a failed rm, as of a folder where a pid
// was, is in the init container's log and still lets the pod start: Tahoma's
// resource monitor (resources.go) removes idle checkouts from inside the pod when space
// runs low, and a pod that didn't start would wait for a person. If chown failed, fsGroup
// would still let uid 1000 write. cp sets the volume's top folder to the image home's mode,
// which lacks group write, and chmod gives it back the group rwx and setgid the kubelet's
// OnRootMismatch check wants; without them the kubelet walks every file on the volume at
// the next pod's start (two minutes for a million files), which also changes every file's
// ctime.
const nitroSeed = `cp -a --update=none "$1/." "$2/" 2>/dev/null || cp -an "$1/." "$2/" || true
chown 1000:1000 "$2"
chmod g+rwxs "$2"
rm -f "$2"/runs/*/pid "$2/.tailscale/pid"
find "$2/repos" -maxdepth 3 -path '*/.git/gc.log.lock' -type f -delete 2>/dev/null
find "$2/.local/share/sageox" -maxdepth 5 -path '*/.git/gc.log.lock' -type f -delete 2>/dev/null || true`

// nitroWatchdog is the box's main process. tini, PID 1, reaps the processes Tahoma's
// execs leave behind. $1 is the idle time, $2 the age and $3 the quiet time, in seconds,
// $4 how often to look, and $5 the proc filesystem. Keepalive atomically updates
// "$TAHOMA_KEEP/deadline" with "<deadline> <time it ran>". The watchdog exits, which ends
// the pod, once the deadline is not in the future, or once the pod is $2 old and no
// Keepalive has come for $3. A pod younger than $2 outlives its deadline while a process
// has the argument gc, as git gc does (grep -z reads each NUL-separated argument in
// $5/<pid>/cmdline as a line): stopping the pod would kill the gc, and a repack that
// outlasts a pod would start over in each new one and never finish.
const nitroWatchdog = `k=$TAHOMA_KEEP; start=$(date +%s)
printf '%s %s\n' "$((start + $1))" "$start" >"$k/deadline"
while sleep "$4"; do
  now=$(date +%s) up= seen=$start
  if [ -f "$k/deadline" ]; then
    read -r d t <"$k/deadline" || { d=0; t=$start; }
    if [ "${d:-0}" -gt "$now" ]; then
      up=1; [ "${t:-0}" -le "$seen" ] || seen=$t
    fi
  fi
  [ $((now - start)) -lt "$2" ] && grep -qsxz gc "$5"/[0-9]*/cmdline && continue
  [ -n "$up" ] || exit 0
  [ $((now - start)) -lt "$2" ] || [ $((now - seen)) -lt "$3" ] || exit 0
done`

// nitroExec runs a script that arrives on stdin, so that neither it nor the secrets it
// exports are ever in a URL: the API server's audit log records exec URLs. $1 is the
// script's length and $2 the UID of the pod Tahoma means. The script is refused, not run
// in part, when it arrives short, as when the connection drops; and it is not read at all
// in a pod that has replaced that one, which Tahoma hasn't bootstrapped. mktemp makes the
// file readable by its owner only. Exec takes exit 125 with "tahoma-exec: " in stderr for
// the wrapper failing, not the script.
const nitroExec = `[ "$TAHOMA_POD" = "$2" ] || { echo "tahoma-exec: this pod is not $2" >&2; exit 125; }
f=$(mktemp) || { echo "tahoma-exec: mktemp failed" >&2; exit 125; }
head -c "$1" >"$f"
[ $(wc -c <"$f") -eq "$1" ] || { rm -f "$f"; echo "tahoma-exec: the script arrived truncated" >&2; exit 125; }
exec sh "$f" </dev/null`

// nitroWrite writes a file of exact byte length $1 arriving on stdin to path $2 inside
// pod UID $3, atomically with mode 0600 and missing parent directories mode 0700.
const nitroWrite = `[ "$TAHOMA_POD" = "$3" ] || { echo "tahoma-write: this pod is not $3" >&2; exit 125; }
umask 077
d=$(dirname "$2")
mkdir -p "$d" || { echo "tahoma-write: mkdir failed" >&2; exit 125; }
tmp=$(mktemp "${d%/}/.tahoma-write.XXXXXX") || { echo "tahoma-write: mktemp failed" >&2; exit 125; }
trap 'rm -f "$tmp"' EXIT
[ "$1" -eq 0 ] || head -c "$1" >"$tmp"
[ $(wc -c <"$tmp") -eq "$1" ] || { echo "tahoma-write: the file arrived truncated" >&2; exit 125; }
[ ! -d "$2" ] || { echo "tahoma-write: target is a directory" >&2; exit 125; }
chmod 600 "$tmp" && mv -f "$tmp" "$2" || { echo "tahoma-write: rename failed" >&2; exit 125; }
trap - EXIT`

// nitroLogin starts a terminal's shell, first writing its pid, which leads its process
// group, to a file named for $1, a tag: Close's kill reads it.
const nitroLogin = `echo $$ >"/tmp/tahoma-shell-$1"; cd; TERM=xterm-256color exec bash -il`

const nitroLabel = `[a-z0-9]([-a-z0-9]*[a-z0-9])?`

var (
	nitroName  = regexp.MustCompile("^" + nitroLabel + "$")
	nitroClass = regexp.MustCompile("^" + nitroLabel + `(\.` + nitroLabel + `)*$`)
)

// ValidateNitroNames checks the namespace used in API paths, the StorageClass
// and the size aliases. Existing revisions and pod annotations keep their meaning.
func (k Keys) ValidateNitroNames() error {
	var errs []error
	for _, v := range [][2]string{
		{"NITRO_NAMESPACE", k.NitroNamespace},
		{"NITRO_BASE_IMAGE_NAME", k.NitroBaseImageName},
		{"NITRO_LARGE_IMAGE_NAME", k.NitroLargeImageName},
	} {
		if v[1] != "" && (len(v[1]) > 63 || !nitroName.MatchString(v[1])) {
			errs = append(errs, fmt.Errorf("%s must be a lowercase DNS label of at most 63 characters", v[0]))
		}
	}
	if c := k.NitroStorageClass; c != "" && (len(c) > 253 || !nitroClass.MatchString(c)) {
		errs = append(errs, errors.New("NITRO_STORAGE_CLASS must be a lowercase DNS subdomain of at most 253 characters"))
	}
	base, large := cmp.Or(k.NitroBaseImageName, nitroBase), cmp.Or(k.NitroLargeImageName, nitroLarge)
	if base == large || base == nitroLarge || large == nitroBase {
		errs = append(errs, errors.New("NITRO_BASE_IMAGE_NAME and NITRO_LARGE_IMAGE_NAME must differ and cannot use the other size's built-in name"))
	}
	return errors.Join(errs...)
}

func newNitro(k Keys) (*Nitro, error) {
	if err := k.ValidateNitroNames(); err != nil {
		return nil, err
	}
	for _, v := range [][2]string{
		{"NITRO_ENDPOINT", k.NitroEndpoint}, {"NITRO_CA", k.NitroCA}, {"NITRO_CLUSTER", k.NitroCluster},
		{"NITRO_IMAGE", k.NitroImage}, {"NITRO_DNS", k.NitroDNS},
	} {
		if v[1] == "" {
			return nil, fmt.Errorf("nitro: %s is not set", v[0])
		}
	}
	if k.AWSRegion != "" && !albauth.ValidRegion(k.AWSRegion) {
		return nil, errors.New("nitro: invalid AWS region")
	}
	if err := ValidateEndpointURL(k.NitroEndpoint); err != nil {
		return nil, fmt.Errorf("nitro: NITRO_ENDPOINT %w", err)
	}
	pem, err := base64.StdEncoding.DecodeString(k.NitroCA)
	pool := x509.NewCertPool()
	if err != nil || !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("nitro: NITRO_CA is not a base64-encoded PEM certificate")
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{RootCAs: pool}
	// The token's STS region: Tahoma's AWS region setting when set, else the AWS SDK's
	// default chain (AWS_REGION, ECS metadata, IMDS, shared config).
	var opts []func(*config.LoadOptions) error
	if k.AWSRegion != "" {
		opts = append(opts, config.WithRegion(k.AWSRegion))
	}
	cfg, err := config.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("nitro: %w", err)
	}
	hc := &http.Client{Transport: t, Timeout: 10 * time.Second}
	cluster := k.NitroCluster
	return &Nitro{
		Endpoint:       strings.TrimSuffix(k.NitroEndpoint, "/"),
		Image:          k.NitroImage,
		DNS:            k.NitroDNS,
		nodePool:       cmp.Or(k.NitroNodePool, cluster),
		domain:         cmp.Or(k.NitroDomain, "tahoma.local"),
		apiPrefix:      "/api/v1/namespaces/" + cmp.Or(k.NitroNamespace, "tahoma") + "/",
		storageClass:   cmp.Or(k.NitroStorageClass, "tahoma-home"),
		baseImageName:  k.NitroBaseImageName,
		largeImageName: k.NitroLargeImageName,
		client:         hc,
		presign:        func(ctx context.Context) (string, error) { return kube.EKSToken(ctx, cfg, cluster) },
	}, nil
}

func (n *Nitro) kubeClient() *kube.Client {
	n.kcOnce.Do(func() {
		n.kc = &kube.Client{
			Endpoint:   n.Endpoint,
			HTTPClient: n.client,
			Presign:    func(ctx context.Context) (string, error) { return n.presign(ctx) },
			TokenFor:   nitroTokenFor,
		}
	})
	return n.kc
}

func (n *Nitro) api(ctx context.Context, method, path string, body, out any) error {
	return n.kubeClient().API(ctx, method, n.apiPrefix+path, body, out)
}

func (n *Nitro) dial(ctx context.Context, path string) (*websocket.Conn, error) {
	return n.kubeClient().Dial(ctx, n.apiPrefix+path)
}

// deletePod deletes the pod named name only if its UID still matches uid.
// A 404 or 409 means the pod was already gone or replaced and returns (false, nil).
func (n *Nitro) deletePod(ctx context.Context, name, uid string) (bool, error) {
	err := n.api(ctx, "DELETE", "pods/"+name, map[string]any{"preconditions": map[string]string{"uid": uid}}, nil)
	if c := kube.Code(err); c == http.StatusNotFound || c == http.StatusConflict {
		return false, nil
	}
	return err == nil, err
}

// resolve maps a revision or pod annotation to the container image and size.
// Keep both built-in names valid when a deployment adds its own aliases.
func (n *Nitro) resolve(name string) (image string, cpus, gib int) {
	switch name {
	case "", nitroBase, n.baseImageName:
		return n.Image, 2, 4
	case nitroLarge, n.largeImageName:
		return n.Image, 4, 8
	default:
		return name, 2, 4
	}
}

// describe includes the container image when it differs from NITRO_IMAGE.
func (n *Nitro) describe(box string, cpus, gib int) string {
	s := fmt.Sprintf("%d vCPU and %d GiB", cpus, gib)
	if box != n.Image {
		s += " running " + box
	}
	return s
}

// seLinuxLevel is the SELinux level of the pods of the sandbox named name. Given a level, the
// kubelet mounts the home volume with it as every file's label (context= in the mount's
// options), so a new pod relabels nothing. Given none, the runtime picks each pod a random
// level and relabels every file on the volume to it at the pod's start (a minute for a
// million files), which changes every file's ctime. A hash of the name gives sandboxes
// different levels except in a collision: among n sandboxes, two share a level with a chance
// of about n²/1,000,000 (0.04% for 20), and SELinux then doesn't keep their pods apart on a
// node they share.
func seLinuxLevel(name string) string {
	h := fnv.New32a()
	h.Write([]byte(name))
	n := h.Sum32()
	a, b := n%1024, n/1024%1023
	if b >= a {
		b++ // two different categories
	}
	return fmt.Sprintf("s0:c%d,c%d", min(a, b), max(a, b))
}

// pod is the pod Ensure makes for spec, of spec.Image's size. A Nitro VM's vCPUs
// are its CPU request, whatever the limit, so the limit is
// the request.
func (n *Nitro) pod(spec Spec) map[string]any {
	image, cpus, gib := n.resolve(spec.Image)
	cpu, mem := strconv.Itoa(cpus), fmt.Sprintf("%dGi", gib)
	resources := map[string]any{
		"requests": map[string]string{"cpu": cpu, "memory": mem},
		"limits":   map[string]string{"cpu": cpu, "memory": mem},
	}
	secs := func(d time.Duration) string { return strconv.Itoa(int(d / time.Second)) }
	podSpec := map[string]any{
		"runtimeClassName": "isolated-sandbox",
		// bootstrap.sh runs setup.sh again on a new hostname, and a new pod has lost what
		// setup.sh installed outside the home.
		"hostname":                      fmt.Sprintf("n-%016x", rand.Uint64()),
		"restartPolicy":                 "Never",
		"terminationGracePeriodSeconds": 10,
		"automountServiceAccountToken":  false,
		"dnsPolicy":                     "None",
		"dnsConfig":                     map[string]any{"nameservers": []string{n.DNS}},
		"nodeSelector":                  map[string]string{"karpenter.sh/nodepool": n.nodePool},
		"tolerations":                   []map[string]string{{"key": n.domain + "/sandbox", "operator": "Exists", "effect": "NoSchedule"}},
		// OnRootMismatch: the kubelet gives the volume group 1000 by walking it only when its
		// top folder lacks that group, group rwx or setgid; nitroSeed leaves it with all three.
		"securityContext": map[string]any{"runAsUser": 1000, "runAsGroup": 1000, "fsGroup": 1000, "fsGroupChangePolicy": "OnRootMismatch",
			"seLinuxOptions": map[string]any{"level": seLinuxLevel(spec.Name)}},
		"initContainers": []map[string]any{{
			"name": "seed", "image": image, "imagePullPolicy": "Always",
			"command":         []string{"/bin/sh", "-c", nitroSeed, "seed", nitroHome, "/mnt"},
			"securityContext": map[string]any{"runAsUser": 0, "runAsGroup": 0},
			"resources":       resources,
			"volumeMounts":    []map[string]string{{"name": "home", "mountPath": "/mnt"}},
		}},
		"containers": []map[string]any{{
			// Always: the image's tag stays the same from build to build.
			"name": "box", "image": image, "imagePullPolicy": "Always",
			"command":    []string{"/usr/bin/tini", "-g", "--", "/bin/sh", "-c", nitroWatchdog, "watchdog", secs(nitroIdle), secs(nitroAge), secs(nitroQuiet), secs(nitroWatch), nitroProc},
			"workingDir": nitroHome,
			"env": []map[string]any{
				{"name": "HOME", "value": nitroHome},
				{"name": "TAHOMA_HOME", "value": nitroHome},
				{"name": "USER", "value": "user"},
				{"name": "TAHOMA_KEEP", "value": nitroKeep},
				{"name": "TAHOMA_POD", "valueFrom": map[string]any{"fieldRef": map[string]string{"fieldPath": "metadata.uid"}}},
			},
			"resources":    resources,
			"volumeMounts": []map[string]string{{"name": "home", "mountPath": nitroHome}, {"name": "keep", "mountPath": nitroKeep}},
		}},
		"volumes": []map[string]any{
			{"name": "home", "persistentVolumeClaim": map[string]string{"claimName": spec.Name + "-home"}},
			{"name": "keep", "emptyDir": map[string]any{}},
		},
	}
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": spec.Name, "annotations": map[string]string{
			// Karpenter would otherwise stop the pod to remove or replace its node.
			"karpenter.sh/do-not-disrupt":                      "true",
			n.domain + "/image":                                spec.Image,
			"sandbox.amazonaws.com/ingress-bandwidth":          nitroBandwidth,
			"sandbox.amazonaws.com/egress-bandwidth":           nitroBandwidth,
			"sandbox.amazonaws.com/ingress-packets-per-second": nitroPackets,
			"sandbox.amazonaws.com/egress-packets-per-second":  nitroPackets,
			"sandbox.amazonaws.com/conntrack-limit":            nitroConntrack,
			"sandbox.amazonaws.com/dns-packets-per-second":     nitroDNSRate,
		}},
		"spec": podSpec,
	}
}

// makePod makes the pod for spec, making its home volume first, if volume is true and
// there is none. The volume is bound when the pod is scheduled, in a zone the pod fits. A
// volume Remove is still deleting, or a pod another task has made first, is no error: a
// later round finds the volume gone, or the other task's pod.
func (n *Nitro) makePod(ctx context.Context, spec Spec, volume bool) error {
	if volume {
		err := n.api(ctx, "POST", "persistentvolumeclaims", map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolumeClaim",
			"metadata": map[string]any{"name": spec.Name + "-home"},
			"spec": map[string]any{
				"accessModes": []string{"ReadWriteOncePod"}, "storageClassName": n.storageClass,
				"resources": map[string]any{"requests": map[string]string{"storage": "50Gi"}},
			},
		}, nil)
		if kube.Code(err) == http.StatusConflict {
			var pvc *homeClaim
			pvc, err = n.home(ctx, spec.Name)
			if err == nil && (pvc == nil || !pvc.mountable()) {
				return nil
			}
		}
		if err != nil {
			return err
		}
	}
	if err := n.api(ctx, "POST", "pods", n.pod(spec), nil); kube.Code(err) != http.StatusConflict {
		return err
	}
	return nil
}

type homeClaim struct {
	Metadata struct {
		UID               string
		DeletionTimestamp *string
	}
	Spec struct {
		Resources struct{ Requests struct{ Storage string } }
	}
	Status struct {
		Capacity   struct{ Storage string }
		Conditions []struct{ Type, Status string }
	}
}

// mountable keeps a new pod off a volume whose expansion is still in progress,
// even if the approving server stopped waiting or restarted. A new claim with
// no capacity binds only after pod creation. A pending filesystem resize also
// needs a pod to mount it.
func (p *homeClaim) mountable() bool {
	if p.Status.Capacity.Storage == "" || p.Status.Capacity.Storage == p.Spec.Resources.Requests.Storage {
		return true
	}
	for _, c := range p.Status.Conditions {
		if c.Type == "FileSystemResizePending" && c.Status == "True" {
			return true
		}
	}
	return false
}

// home returns nil for a missing or deleting claim.
func (n *Nitro) home(ctx context.Context, name string) (*homeClaim, error) {
	var pvc homeClaim
	err := n.api(ctx, "GET", "persistentvolumeclaims/"+name+"-home", nil, &pvc)
	if kube.Code(err) == http.StatusNotFound || (err == nil && pvc.Metadata.DeletionTimestamp != nil) {
		return nil, nil
	}
	return &pvc, err
}

// HomeDisk identifies the claim and requested size the manager was shown.
type HomeDisk struct {
	UID     string
	GiB     int
	Pending bool
}

const MaxHomeGiB = 1024

// Disk reads the existing claim without starting a pod. Kubernetes normalizes 1024Gi to 1Ti.
func (n *Nitro) Disk(ctx context.Context, name string) (HomeDisk, error) {
	pvc, err := n.home(ctx, name)
	if err != nil || pvc == nil {
		return HomeDisk{}, err
	}
	size := pvc.Spec.Resources.Requests.Storage
	value, ok := strings.CutSuffix(size, "Gi")
	if size == "1Ti" {
		value, ok = "1024", true
	}
	gib, err := strconv.Atoi(value)
	if !ok || err != nil || gib <= 0 {
		return HomeDisk{}, fmt.Errorf("nitro: unexpected home size %q", size)
	}
	return HomeDisk{UID: pvc.Metadata.UID, GiB: gib, Pending: pvc.Status.Capacity.Storage != size}, nil
}

// GrowDisk takes the pod offline before requesting expansion. Nitro cannot see a
// larger block device while mounted. A dry run checks admission (including the
// StorageClass) before interrupting a terminal. Both patches test the same claim
// and size so a stale confirmation can't change a replacement or race another grow.
// An error after acceptance means the result is unknown. The next pod still
// checks mountable before starting.
func (n *Nitro) GrowDisk(ctx context.Context, name string, disk HomeDisk, gib int) (accepted bool, err error) {
	if disk.UID == "" || disk.Pending || disk.GiB <= 0 || gib <= disk.GiB || gib > MaxHomeGiB {
		return false, errors.New("nitro: invalid disk growth")
	}
	path := "persistentvolumeclaims/" + name + "-home"
	const storage = "/spec/resources/requests/storage"
	patch := []map[string]string{
		{"op": "test", "path": "/metadata/uid", "value": disk.UID},
		{"op": "test", "path": storage, "value": strconv.Itoa(disk.GiB) + "Gi"},
		{"op": "replace", "path": storage, "value": strconv.Itoa(gib) + "Gi"},
	}
	if err := n.api(ctx, "PATCH", path+"?dryRun=All", patch, nil); err != nil {
		return false, err
	}
	var uid string
	for {
		var pod kube.Pod
		err := n.api(ctx, "GET", "pods/"+name, nil, &pod)
		if kube.Code(err) == http.StatusNotFound {
			break
		}
		if err != nil {
			return false, err
		}
		if uid == "" {
			uid = pod.Metadata.UID
			if pod.Metadata.DeletionTimestamp == nil {
				if _, err := n.deletePod(ctx, name, uid); err != nil {
					return false, err
				}
			}
		} else if pod.Metadata.UID != uid {
			return false, errors.New("nitro: another pod started during disk growth")
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(nitroPoll):
		}
	}
	if err := n.api(ctx, "PATCH", path, patch, nil); err != nil {
		return false, err
	}
	for {
		pvc, err := n.home(ctx, name)
		if err != nil {
			return true, err
		}
		if pvc == nil || pvc.Metadata.UID != disk.UID {
			return true, errors.New("nitro: home claim changed after disk growth")
		}
		if pvc.Status.Capacity.Storage != "" && pvc.mountable() {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-time.After(4 * nitroPoll):
		}
	}
}

// Ensure returns the coworker's running pod, making it, and its volume, when there is
// none, and replacing it when it has stopped. It polls until nitroMargin before ctx's
// deadline, or for 5 minutes, backing off from nitroPoll and honouring Retry-After. Its
// rounds are the provider's only retries: nothing in a round is retried, and the
// nitroFailures-th failed request ends Ensure.
func (n *Nitro) Ensure(ctx context.Context, spec Spec) (Sandbox, error) {
	return n.ensure(ctx, spec, true)
}

// Find is Ensure for a coworker whose home volume is there: it makes no volume, and no
// pod for one that is gone or being deleted. A pod it made for a volume that Remove deletes
// next waits for it in vain, so it deletes that pod too.
func (n *Nitro) Find(ctx context.Context, spec Spec) (Sandbox, error) {
	return n.ensure(ctx, spec, false)
}

func (n *Nitro) ensure(ctx context.Context, spec Spec, create bool) (Sandbox, error) {
	until := time.Now().Add(5 * time.Minute)
	if d, ok := ctx.Deadline(); ok {
		until = d.Add(-nitroMargin)
	}
	path := "pods/" + spec.Name
	var (
		pod      kube.Pod
		err      error     // the round's failed request
		last     error     // the last failed request
		failed   int       // how many requests failed
		replaced string    // the UID of the pod this Ensure deleted, or tried to, to make another
		pulling  time.Time // when ErrImagePull was first seen
		wait     = nitroPoll
	)
	for round := 0; ; round++ {
		if round > 0 {
			d := wait/2 + rand.N(wait) // [0.5, 1.5) × wait
			var e *kube.APIError
			if errors.As(err, &e) && e.RetryAfter > 0 {
				d = e.RetryAfter + rand.N(e.RetryAfter/2) // never sooner than asked
			}
			if time.Now().Add(d).After(until) {
				return nil, n.stuck(ctx, spec.Name, &pod, last)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(d):
			}
			wait = min(wait*3/2, 10*nitroPoll)
		}
		pod = kube.Pod{}
		err = n.api(ctx, "GET", path, nil, &pod)
		if err == nil && pod.Status.Phase == "Pending" && !create {
			var pvc *homeClaim
			pvc, err = n.home(ctx, spec.Name)
			if err == nil && pvc == nil {
				if _, err = n.deletePod(ctx, spec.Name, pod.Metadata.UID); err == nil {
					return nil, nil
				}
			}
		}
		stopped := pod.Status.Phase == "Succeeded" || pod.Status.Phase == "Failed" || pod.Status.Phase == "Unknown"
		switch {
		case kube.Code(err) == http.StatusNotFound && !create:
			var pvc *homeClaim
			pvc, err = n.home(ctx, spec.Name)
			if pvc == nil {
				return nil, err
			}
			if err == nil && pvc.mountable() {
				err = n.makePod(ctx, spec, false)
			}
		case kube.Code(err) == http.StatusNotFound:
			err = n.makePod(ctx, spec, true)
		case err != nil, pod.Metadata.DeletionTimestamp != nil:
			// A pod being deleted is waited out: its name and its volume are taken until then.
		case pod.Status.Phase == "Running":
			b := &nitroBox{n: n, name: spec.Name, uid: pod.Metadata.UID, keep: max(spec.Keep, nitroIdle)}
			// It also checks that the box is up.
			if err = b.Keepalive(ctx); err == nil {
				return b, nil
			}
		case (stopped || pod.Status.Phase == "Pending" && n.changed(&pod, spec)) && (replaced == "" || replaced == pod.Metadata.UID):
			// The precondition keeps a pod another task has made since from being deleted: the
			// answer is then a 409, and like a 404 it means the next round looks again. A pod
			// whose DELETE failed is deleted again; any pod after it is not, so one that stops
			// as soon as it is made ends Ensure rather than starting a loop.
			replaced = pod.Metadata.UID
			_, err = n.deletePod(ctx, spec.Name, pod.Metadata.UID)
		case pod.Status.Phase == "Pending":
			if why := cannotStart(&pod, &pulling); why != "" {
				return nil, fmt.Errorf("nitro: pod %s cannot start: %s", spec.Name, why)
			}
		case stopped:
			return nil, fmt.Errorf("nitro: pod %s stopped as soon as it was made: %s", spec.Name, describe(&pod))
		}
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		last, failed = err, failed+1
		// Another token or another round won't change these.
		if c := kube.Code(err); c == http.StatusUnauthorized || c == http.StatusForbidden || c == http.StatusUnprocessableEntity || failed == nitroFailures {
			return nil, err
		}
	}
}

// changed: pod was made for another size, or runs another image, than spec asks for.
func (n *Nitro) changed(pod *kube.Pod, spec Spec) bool {
	return n.made(pod) != n.describe(n.resolve(spec.Image))
}

// A saved image alias may have changed meaning since the pod was created.
// Prefer the box's requests in the whole CPUs and GiB that Nitro sets.
func (n *Nitro) made(pod *kube.Pod) string {
	box := ""
	for _, c := range pod.Spec.Containers {
		if c.Name == "box" {
			box = c.Image
			req := c.Resources.Requests
			memory, ok := strings.CutSuffix(req.Memory, "Gi")
			cpus, cpuErr := strconv.Atoi(req.CPU)
			gib, memErr := strconv.Atoi(memory)
			if ok && cpuErr == nil && memErr == nil && cpus > 0 && gib > 0 {
				return n.describe(box, cpus, gib)
			}
			break
		}
	}
	_, cpus, gib := n.resolve(pod.Metadata.Annotations[n.domain+"/image"])
	return n.describe(box, cpus, gib)
}

// running is the pod named name when it is running and not being deleted, else nil.
func (n *Nitro) running(ctx context.Context, name string) (*kube.Pod, error) {
	var pod kube.Pod
	err := n.api(ctx, "GET", "pods/"+name, nil, &pod)
	if kube.Code(err) == http.StatusNotFound {
		return nil, nil
	}
	if err != nil || pod.Status.Phase != "Running" || pod.Metadata.DeletionTimestamp != nil {
		return nil, err
	}
	return &pod, nil
}

// Resized looks at the coworker's pod without making or waking one. A running pod keeps
// the size and image it was made with: Ensure replaces only a stopped or pending one.
func (n *Nitro) Resized(ctx context.Context, spec Spec) (has, wants string, err error) {
	pod, err := n.running(ctx, spec.Name)
	if pod == nil || !n.changed(pod, spec) {
		return "", "", err
	}
	return n.made(pod), n.describe(n.resolve(spec.Image)), nil
}

// Restart deletes the coworker's running pod, not its home volume, when Resized finds it
// differs, and the next Ensure makes a pod for spec. The UID precondition leaves alone a pod
// another task has made since the look.
func (n *Nitro) Restart(ctx context.Context, spec Spec) (bool, error) {
	pod, err := n.running(ctx, spec.Name)
	if pod == nil || !n.changed(pod, spec) {
		return false, err
	}
	return n.deletePod(ctx, spec.Name, pod.Metadata.UID)
}

// cannotStart says why a Pending pod will never start, or "" if it may yet. ErrImagePull
// alone may pass, as when the registry was briefly unreachable, so it counts only once it
// has lasted 20 seconds; the kubelet shows ImagePullBackOff while it waits to retry.
func cannotStart(pod *kube.Pod, pulling *time.Time) string {
	for _, c := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		w := c.State.Waiting
		if w == nil {
			continue
		}
		bad := w.Reason == "ImagePullBackOff" || w.Reason == "InvalidImageName" ||
			strings.HasPrefix(w.Reason, "CreateContainer") && strings.HasSuffix(w.Reason, "Error")
		if w.Reason == "ErrImagePull" {
			if pulling.IsZero() {
				*pulling = time.Now()
			}
			bad = time.Since(*pulling) >= 20*time.Second
		}
		if bad {
			return fmt.Sprintf("%s %s: %s", c.Name, w.Reason, w.Message)
		}
	}
	return ""
}

// podOOMKilled reports whether any container in pod is currently terminated or waiting
// after an OOMKill. A stale LastState.Terminated OOMKilled on a container that restarted
// and is now running healthy is ignored.
func podOOMKilled(pod *kube.Pod) (container string, exitCode int, ok bool) {
	for _, c := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if t := c.State.Terminated; t != nil && t.Reason == "OOMKilled" {
			return c.Name, t.ExitCode, true
		}
		if (c.State.Waiting != nil || c.State.Terminated != nil) &&
			c.LastState.Terminated != nil && c.LastState.Terminated.Reason == "OOMKilled" {
			return c.Name, c.LastState.Terminated.ExitCode, true
		}
	}
	return "", 0, false
}

// describe says, for an error, what state pod is in: its phase, why it isn't scheduled,
// and why each container is waiting or has failed.
func describe(pod *kube.Pod) string {
	s := pod.Status.Phase
	if pod.Status.Reason != "" {
		s += fmt.Sprintf(" (%s: %s)", pod.Status.Reason, pod.Status.Message)
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == "PodScheduled" && c.Status == "False" {
			s += "; " + c.Message
		}
	}
	for _, c := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses) {
		if w := c.State.Waiting; w != nil {
			s += fmt.Sprintf("; %s %s %s", c.Name, w.Reason, w.Message)
		}
		if t := c.State.Terminated; t != nil && (t.ExitCode != 0 || t.Reason == "OOMKilled") {
			s += fmt.Sprintf("; %s %s (exit %d) %s", c.Name, t.Reason, t.ExitCode, t.Message)
		}
		if lt := c.LastState.Terminated; lt != nil && lt.Reason == "OOMKilled" &&
			(c.State.Waiting != nil || c.State.Terminated != nil) &&
			(c.State.Terminated == nil || c.State.Terminated.Reason != "OOMKilled") {
			s += fmt.Sprintf("; %s last terminated %s (exit %d) %s", c.Name, lt.Reason, lt.ExitCode, lt.Message)
		}
	}
	return strings.TrimSpace(s)
}

// stuck is Ensure's error when its time is up: the pod's state, the pod's latest Warning
// events, and the last request that failed. In a FailedScheduling event, "volume node
// affinity conflict" means no node can be had in the home volume's zone; a
// FailedAttachVolume event's "Multi-Attach" means an earlier pod still holds the volume.
func (n *Nitro) stuck(ctx context.Context, name string, pod *kube.Pod, last error) error {
	msg := fmt.Sprintf("nitro: pod %s did not start in time", name)
	if pod.Status.Phase != "" {
		msg += ": " + describe(pod)
	}
	sel := "involvedObject.name=" + name
	if pod.Metadata.UID != "" {
		sel += ",involvedObject.uid=" + pod.Metadata.UID
	}
	var events struct {
		Items []struct{ Type, Reason, Message string }
	}
	// Ensure stopped nitroMargin before ctx's deadline, which leaves this its time.
	ectx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if n.api(ectx, "GET", "events?"+url.Values{"fieldSelector": {sel}}.Encode(), nil, &events) == nil {
		var warnings []string
		for _, e := range events.Items {
			if e.Type == "Warning" {
				warnings = append(warnings, e.Reason+": "+e.Message)
			}
		}
		// The list is in the order the events were first seen: by name, which ends in that
		// time in hex.
		for _, w := range warnings[max(len(warnings)-3, 0):] {
			msg += "; " + w
		}
	}
	if last != nil {
		msg += "; the last request failed: " + last.Error()
	}
	return errors.New(msg)
}

// Remove deletes the pod, then the volume, which Kubernetes keeps (pvc-protection) until
// the pod is gone.
func (n *Nitro) Remove(ctx context.Context, spec Spec) error {
	paths := []string{"pods/" + spec.Name, "persistentvolumeclaims/" + spec.Name + "-home"}
	for _, p := range paths {
		if err := n.api(ctx, "DELETE", p, nil, nil); err != nil && kube.Code(err) != http.StatusNotFound {
			return err
		}
	}
	// A DELETE succeeds while a finalizer still holds the object, so Remove reports success
	// only once both are gone: a volume left behind is still billed.
	deadline := time.Now().Add(nitroRemoveWait)
	for _, p := range paths {
		for {
			err := n.api(ctx, "GET", p, nil, nil)
			if kube.Code(err) == http.StatusNotFound {
				break
			}
			if err != nil {
				return err
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("nitro: %s still present after delete", p)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(nitroPoll):
			}
		}
	}
	return nil
}

type nitroBox struct {
	n         *Nitro
	name, uid string        // the pod's
	keep      time.Duration // how long a Keepalive keeps the pod up
}

func (b *nitroBox) ID() string   { return "nitro:" + b.uid }
func (b *nitroBox) Home() string { return nitroHome }

// nitroKeepaliveCmd returns the shell script that atomically updates the single
// "$TAHOMA_KEEP/deadline" file without ever moving an existing deadline earlier.
// A mkdir lock serializes concurrent renewals (e.g. a turn and an open terminal).
// For pre-upgrade pods whose watchdog only reads legacy "<deadline>-<now>" files,
// it writes a legacy file when deadline does not exist alongside existing "*-*" files.
func nitroKeepaliveCmd(keep time.Duration) string {
	return fmt.Sprintf(`n=$(date +%%s); d=$((n + %d))
if [ ! -f "$TAHOMA_KEEP/deadline" ]; then
  for f in "$TAHOMA_KEEP"/*-*; do
    if [ -e "$f" ]; then
      : >"$TAHOMA_KEEP/$d-$n"
      exit 0
    fi
  done
fi
lock="$TAHOMA_KEEP/.lock"
i=0
while ! mkdir "$lock" 2>/dev/null; do
  i=$((i + 1))
  [ "$i" -ge 50 ] && { rmdir "$lock" 2>/dev/null; break; }
  sleep 0.05
done
trap 'rmdir "$lock" 2>/dev/null' EXIT
if [ -f "$TAHOMA_KEEP/deadline" ]; then
  read -r old _ <"$TAHOMA_KEEP/deadline" || old=0
  [ "${old:-0}" -gt "$d" ] && d=$old
fi
tmp=$(mktemp "$TAHOMA_KEEP/.deadline.XXXXXX") || exit 1
printf '%%s %%s\n' "$d" "$n" >"$tmp" && mv "$tmp" "$TAHOMA_KEEP/deadline"`, int(keep/time.Second))
}

// Keepalive keeps the pod up for b.keep from now, updating the single deadline file
// the watchdog reads. It never shortens a longer deadline already recorded.
func (b *nitroBox) Keepalive(ctx context.Context) error {
	res, err := b.Exec(ctx, nitroKeepaliveCmd(b.keep), nil)
	if err == nil && res.Exit != 0 {
		err = fmt.Errorf("nitro keepalive in pod %s: exit %d: %s", b.name, res.Exit, bytes.TrimSpace(res.Stderr))
	}
	return err
}

// exec is the path of an exec of command in the box. A terminal's stderr is its stdout.
func (b *nitroBox) exec(tty bool, command ...string) string {
	q := url.Values{"container": {"box"}, "stdin": {"true"}, "stdout": {"true"}, "command": command}
	if tty {
		q.Set("tty", "true")
	} else {
		q.Set("stderr", "true")
	}
	return "pods/" + b.name + "/exec?" + q.Encode()
}

// Exec sends the script, after the exports withEnv makes of env, on stdin to nitroExec.
// The script deletes its own file first: sh keeps reading it from the open file.
func (b *nitroBox) Exec(ctx context.Context, script string, env map[string]string) (Result, error) {
	payload := []byte(`rm -f "$0"` + "\n" + withEnv(`cd "$TAHOMA_HOME" || exit 1`+"\n"+script, env))
	res, err := b.execStream(ctx, payload, "sh", "-c", nitroExec, "tahoma-exec", strconv.Itoa(len(payload)), b.uid)
	if err == nil && res.Exit == 125 && bytes.Contains(res.Stderr, []byte("tahoma-exec: ")) {
		return Result{}, fmt.Errorf("nitro exec in pod %s: %s", b.name, bytes.TrimSpace(res.Stderr))
	}
	return res, err
}

// WriteFile streams data over the Kubernetes WebSocket exec stdin channel and writes it
// atomically to target with mode 0o600, creating missing parent directories with mode 0o700.
func (b *nitroBox) WriteFile(ctx context.Context, target string, data []byte) error {
	resolved, err := resolveSandboxPath(b.Home(), target)
	if err != nil {
		return err
	}
	res, err := b.execStream(ctx, data, "sh", "-c", nitroWrite, "tahoma-write", strconv.Itoa(len(data)), resolved, b.uid)
	if err != nil {
		return err
	}
	if res.Exit != 0 {
		return fmt.Errorf("nitro write %s in pod %s: %s", target, b.name, cmp.Or(string(bytes.TrimSpace(res.Stderr)), fmt.Sprintf("exit %d", res.Exit)))
	}
	return nil
}

// checkOOMKilled inspects the pod when an exec fails because the container stopped or the
// stream dropped, annotating the error with OOMKilled so callers classify it cleanly as
// coworker/sandbox/oom rather than a Nitro outage.
func (b *nitroBox) checkOOMKilled(ctx context.Context, err error) error {
	if err == nil || ctx.Err() != nil {
		return err
	}
	if c := kube.Code(err); c == http.StatusUnauthorized || c == http.StatusForbidden {
		return err
	}
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var pod kube.Pod
	if gerr := b.n.api(pctx, "GET", "pods/"+b.name, nil, &pod); gerr != nil || pod.Metadata.UID != b.uid {
		return err
	}
	if name, code, ok := podOOMKilled(&pod); ok {
		return fmt.Errorf("nitro pod %s container %s OOMKilled (exit %d): %w", b.name, name, code, err)
	}
	return err
}

func (b *nitroBox) execStream(ctx context.Context, payload []byte, command ...string) (Result, error) {
	c, err := b.n.dial(ctx, b.exec(false, command...))
	if err != nil {
		return Result{}, b.checkOOMKilled(ctx, err)
	}
	defer c.CloseNow()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go kube.Ping(ctx, c, nitroPing)
	// Sent while the answer is read: a script that exits before reading all of it, as a
	// refused one does, ends the stream while the rest is still being sent. A message,
	// channel byte included, is at most 32 KiB, a common default limit (coder/websocket's).
	go func() {
		for len(payload) > 0 {
			chunk := payload[:min(len(payload), 32<<10-1)]
			if c.Write(ctx, websocket.MessageBinary, append([]byte{0}, chunk...)) != nil {
				return
			}
			payload = payload[len(chunk):]
		}
		c.Write(ctx, websocket.MessageBinary, []byte{255, 0})
	}()
	limit := MaxOutput(ctx)
	out, errb := NewCappedBuffer(limit), NewCappedBuffer(limit)
	for {
		_, msg, err := c.Read(ctx)
		if err != nil {
			return Result{}, b.checkOOMKilled(ctx, fmt.Errorf("nitro exec in pod %s ended without an exit status: %w", b.name, err))
		}
		if len(msg) == 0 {
			continue
		}
		switch msg[0] {
		case 1:
			_, _ = out.Write(msg[1:])
		case 2:
			_, _ = errb.Write(msg[1:])
		case 3:
			// The status comes after all the output, and the server then closes the stream.
			exit, err := kube.ExitCode(msg[1:])
			if err != nil {
				return Result{}, fmt.Errorf("nitro exec in pod %s: %w", b.name, err)
			}
			return capturedResult(out, errb, exit), nil
		}
	}
}

// Shell starts bash as an interactive login shell on a terminal, as E2B's does. Its
// environment is the box's, with none of what Exec is given, such as a coworker's secrets.
func (b *nitroBox) Shell(ctx context.Context, cols, rows int) (Shell, error) {
	tag := fmt.Sprintf("%016x", rand.Uint64())
	c, err := b.n.dial(ctx, b.exec(true, "sh", "-c", nitroLogin, "tahoma-shell", tag))
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &nitroShell{ctx: ctx, cancel: cancel, b: b, c: c, tag: tag}
	go kube.Ping(ctx, c, nitroPing)
	if err := s.Resize(cols, rows); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

type nitroShell struct {
	ctx    context.Context // the stream's, which Close cancels
	cancel context.CancelFunc
	b      *nitroBox
	c      *websocket.Conn
	tag    string
	out    []byte      // printed, not yet Read
	exited atomic.Bool // the exec's status came, so the shell has ended
}

// Read returns io.EOF once the shell has exited, or the API server has closed the stream.
func (s *nitroShell) Read(p []byte) (int, error) {
	for len(s.out) == 0 {
		_, msg, err := s.c.Read(s.ctx)
		switch {
		case websocket.CloseStatus(err) != -1:
			return 0, io.EOF
		case err != nil:
			return 0, err
		case len(msg) > 0 && msg[0] == 1:
			s.out = msg[1:]
		case len(msg) > 0 && msg[0] == 3:
			s.exited.Store(true)
			return 0, io.EOF
		}
	}
	n := copy(p, s.out)
	s.out = s.out[n:]
	return n, nil
}

func (s *nitroShell) Write(p []byte) (int, error) {
	if err := s.c.Write(s.ctx, websocket.MessageBinary, append([]byte{0}, p...)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (s *nitroShell) Resize(cols, rows int) error {
	msg, _ := json.Marshal(struct{ Width, Height int }{cols, rows})
	return s.c.Write(s.ctx, websocket.MessageBinary, append([]byte{4}, msg...))
}

// Close kills the shell's process group, unless the shell has exited, and ends the stream:
// a shell keeps running after its stream ends.
func (s *nitroShell) Close() error {
	var err error
	if !s.exited.Load() {
		// Not s.ctx, which may be done already, as when Tahoma shuts down.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		var res Result
		res, err = s.b.Exec(ctx, fmt.Sprintf(`f=/tmp/tahoma-shell-%s; p=$(cat "$f") && rm -f "$f" && kill -KILL -"$p"`, s.tag), nil)
		cancel()
		if err == nil && res.Exit != 0 {
			err = fmt.Errorf("nitro: killing the shell in pod %s: exit %d: %s", s.b.name, res.Exit, bytes.TrimSpace(res.Stderr))
		}
	}
	s.cancel()
	s.c.CloseNow()
	return err
}
