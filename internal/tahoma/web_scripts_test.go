package tahoma

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

var dashboardScriptRe = regexp.MustCompile(`<script\s+type="module"[^>]*\ssrc="(/assets/dashboard[^"]+\.js)"`)

// dashboardEntryPath returns the built dashboard module script URL referenced by
// web/index.html (for example, "/assets/dashboard-<hash>.js").
func dashboardEntryPath(t *testing.T) string {
	t.Helper()
	page, err := os.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	m := dashboardScriptRe.FindSubmatch(page)
	if m == nil {
		t.Fatal("web/index.html does not reference a built /assets/dashboard-*.js module")
	}
	return string(m[1])
}

func dashboardTestNode(t *testing.T) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("dashboard tests require Node in CI")
		}
		t.Skip("node is not on PATH")
	}
	return node
}

// TestDashboardBundleLoads checks that web/index.html references an existing compiled
// dashboard module, every emitted JS chunk under web/assets/ parses cleanly in Node, and the
// entry module imports without DOM side effects.
func TestDashboardBundleLoads(t *testing.T) {
	t.Parallel()
	node := dashboardTestNode(t)
	entryRel := dashboardEntryPath(t)
	entryPath, err := filepath.Abs(filepath.Join("web", filepath.FromSlash(entryRel)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(entryPath); err != nil {
		t.Fatalf("index.html references missing script %s: %v", entryRel, err)
	}
	chunks, err := filepath.Glob(filepath.Join("web", "assets", "*.js"))
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) == 0 {
		t.Fatal("web/assets/ contains no compiled dashboard bundles")
	}
	for _, chunk := range chunks {
		if out, err := exec.Command(node, "--check", chunk).CombinedOutput(); err != nil {
			t.Fatalf("%s failed syntax check: %v\n%s", chunk, err, out)
		}
	}
	const checkImport = `
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { pathToFileURL } from "node:url";
const mod = await import(pathToFileURL(process.argv[1]).href);
for (const name of ["md", "mdPlain", "plainName", "pairAsks", "conversation"]) {
  if (typeof mod[name] !== "function") {
    console.error("missing expected export:", name);
    process.exit(1);
  }
}
assert.equal(mod.fileSize(0), "0\u00a0B");
assert.equal(mod.fileSize(999), "999\u00a0B");
assert.equal(mod.fileSize(1000), "1\u00a0KB");
assert.equal(mod.fileSize(92481), (92.5).toLocaleString() + "\u00a0KB");
assert.equal(mod.fileSize(999999), "1\u00a0MB");
assert.equal(mod.fileSize(4474368), (4.47).toLocaleString() + "\u00a0MB");
assert.equal(mod.fileSize(8000000), "8\u00a0MB");
assert.equal(mod.fileSize(1000000000), "1\u00a0GB");
const actor = "Daniel Reyes (U0EXAMPLE1)";
const label = mod.Actor({actor});
assert.equal(label.type, "span");
assert.equal(label.props.title, actor);
assert.equal(label.props.children, "Daniel Reyes");
assert.equal(mod.Actor({actor: "Ana <script>"}), "Ana <script>");
assert.equal(mod.Logo({name: "opencode", detail: "glm-5"}), "opencode · glm-5");
const sprite = readFileSync("web/logos.svg", "utf8");
for (const [name, id] of Object.entries({claude: "claude", codex: "openai", nitro: "aws", AWS: "aws"})) {
  const icon = mod.Logo({name});
  const use = icon.props.children.find(child => child.type === "use");
  assert.equal(use?.props.href, "/logos.svg#" + id);
  assert.ok(sprite.includes('<symbol id="' + id + '"'), "Missing dashboard logo for " + name);
}`
	if out, err := exec.Command(node, "--input-type=module", "-e", checkImport, entryPath).CombinedOutput(); err != nil {
		t.Fatalf("dashboard entry %s failed to import in Node: %v\n%s", entryRel, err, out)
	}
}
