package sandbox

import (
	"strings"
	"time"
)

// Traits describes static behavioral properties of a sandbox provider so callers
// outside internal/sandbox ask for capabilities instead of switching on provider names.
type Traits struct {
	// SharedHome is true when the sandbox shares the host user's home directory
	// (local, machine): no setup.sh, no skills install, and no repo pre-check.
	SharedHome bool
	// HostLocal is true when the sandbox runs directly on the Tahoma host (local):
	// refused on deployments that sign Tahoma-Asker stamps.
	HostLocal bool
	// SharedUser is true when multiple coworkers on a sandbox host run as one OS user
	// (machine, rex): another coworker's turn can read this turn's run token and replay
	// it for Tahoma-Asker stamps, so asker connections are refused (local is separately
	// refused by HostLocal when TAHOMA_ASKER_KEY is set).
	SharedUser bool
	// QueuedEnv is true when commands and their environment are queued in Tahoma's
	// database for a remote daemon to poll (machine): short-lived credentials (AWS,
	// OAuth provider tokens) are never queued, and Image names the registered machine.
	QueuedEnv bool
	// Monitored is true for sandbox providers whose resources Tahoma samples and
	// whose idle checkouts it cleans up (e2b, nitro).
	Monitored bool
	// ImageLocates is true when Remove needs Spec.Image to find the sandbox (machine: the
	// registered machine; rex: the server), so one name has a sandbox per image. Other
	// providers find it by name alone.
	ImageLocates bool
	// GrowDisk is true when a provider can expand an existing home volume offline.
	GrowDisk bool
	// KeepaliveEvery is how often a running turn pings Keepalive; 0 sends none. It is a
	// third of how long the provider keeps an idle machine up.
	KeepaliveEvery time.Duration
	// TailWait is how long one read of a running turn's output may wait inside the
	// sandbox for the output to grow or the harness to end; 0 reads without waiting.
	TailWait time.Duration
	// BaseURL returns the URL a sandbox uses to reach tahoma.
	BaseURL func(listenAddr, publicURL string) string
	// ContainerNetwork is true when sandboxes can reach Tahoma directly over a
	// container network using TAHOMA_DOCKER_MCP_URL.
	ContainerNetwork bool
	// GoalDefaultConcurrency is the default max concurrent goal swarm turns supported
	// in one sandbox of this provider; GoalLargeConcurrency applies when the image
	// matches GoalLargeImage (e.g. a larger VM image size).
	GoalDefaultConcurrency int
	GoalLargeConcurrency   int
	GoalLargeImage         string
}

// GoalConcurrency returns the maximum concurrent goal turns supported for one sandbox
// running image on this provider.
func (t Traits) GoalConcurrency(image string) int {
	if t.GoalLargeImage != "" && t.GoalLargeConcurrency > 0 && strings.EqualFold(strings.TrimSpace(image), t.GoalLargeImage) {
		return t.GoalLargeConcurrency
	}
	if t.GoalDefaultConcurrency > 0 {
		return t.GoalDefaultConcurrency
	}
	return 2
}

func publicBaseURL(_, publicURL string) string {
	return strings.TrimRight(publicURL, "/")
}

func localBaseURL(listenAddr, _ string) string {
	return "http://" + strings.Replace(listenAddr, "0.0.0.0", "127.0.0.1", 1)
}

func dockerBaseURL(listenAddr, _ string) string {
	_, port, _ := strings.Cut(listenAddr, ":")
	return "http://host.docker.internal:" + port
}

// DefaultTailWait is below the minute Tahoma gives one Exec. The machine provider reads
// without waiting: its daemon runs 16 commands at a time.
const DefaultTailWait = 20 * time.Second

var traitsTable = map[string]Traits{
	"local": {
		SharedHome: true,
		HostLocal:  true,
		TailWait:   DefaultTailWait,
		BaseURL:    localBaseURL,
	},
	"docker": {
		TailWait:               DefaultTailWait,
		BaseURL:                dockerBaseURL,
		ContainerNetwork:       true,
		GoalDefaultConcurrency: 4,
	},
	"e2b": {
		Monitored:              true,
		KeepaliveEvery:         e2bTimeout * time.Second / 3,
		TailWait:               DefaultTailWait,
		BaseURL:                publicBaseURL,
		GoalDefaultConcurrency: 4,
	},
	"daytona": {
		KeepaliveEvery:         20 * time.Second,
		TailWait:               DefaultTailWait,
		BaseURL:                publicBaseURL,
		GoalDefaultConcurrency: 4,
	},
	"nitro": {
		GrowDisk:               true,
		Monitored:              true,
		KeepaliveEvery:         nitroQuiet / 3, // a pod nitroAge old stops after nitroQuiet without one
		TailWait:               DefaultTailWait,
		BaseURL:                publicBaseURL,
		GoalDefaultConcurrency: 2,
		GoalLargeConcurrency:   4,
		GoalLargeImage:         "tahoma-base-large",
	},
	"machine": {
		SharedHome:   true,
		SharedUser:   true,
		QueuedEnv:    true,
		ImageLocates: true,
		BaseURL:      publicBaseURL,
	},
	"rex": {
		SharedUser:   true,
		ImageLocates: true,
		TailWait:     DefaultTailWait,
		BaseURL:      publicBaseURL,
	},
}

// TraitsOf returns the static Traits for provider name ("" aliases "local").
func TraitsOf(name string) (Traits, bool) {
	if name == "" {
		name = "local"
	}
	t, ok := traitsTable[name]
	return t, ok
}
