import { skillDraft, type SkillSource } from "./skills";

type Entry = { path: string; mode: string; type: string; sha: string; size: number };
const sha = /^[0-9a-f]{40}$/;
const safePath = /^[a-zA-Z0-9_-][a-zA-Z0-9._-]*(\/[a-zA-Z0-9_-][a-zA-Z0-9._-]*)*$/;

function location(input: string) {
  const match = input.trim().match(/^https:\/\/(?:www\.)?(github\.com|skills\.sh)\/([a-zA-Z0-9-]+\/[a-zA-Z0-9_-][a-zA-Z0-9._-]*)(?:\/(.+?))?\/?$/);
  if (!match || (match[3] && !safePath.test(match[3]))) throw Error("Paste a public GitHub repository, GitHub folder or skills.sh skill link.");
  const [, host, repo, rest] = match;
  if (!rest) return { repo, ref: "HEAD" };
  const [kind, ref, ...parts] = rest.split("/");
  if (host === "skills.sh" && !ref) return { repo, ref: "HEAD", slug: kind };
  if (host === "github.com" && ref && (kind === "tree" || kind === "blob" && parts.at(-1) === "SKILL.md")) {
    if (parts.at(-1) === "SKILL.md") parts.pop();
    // A link to an exact commit imports that snapshot. Future checks follow the default branch.
    return { repo, ref, path: parts.join("/") };
  }
  throw Error("Use a GitHub folder or a skills.sh skill page.");
}

// Only explicit imports reach GitHub, directly from the browser. Ignore all
// URLs returned by the remote API. Never send dashboard or GitHub credentials.
export async function inspectSkill(input: string | SkillSource, signal: AbortSignal) {
  const target = typeof input === "string" ? location(input) : { repo: input.Repo, ref: input.Ref, path: input.Path };
  const { repo, slug } = target;
  let { ref, path } = target;
  if (!/^[a-zA-Z0-9-]+\/[a-zA-Z0-9_-][a-zA-Z0-9._-]*$/.test(repo) || !safePath.test(ref)) throw Error("Invalid source.");
  async function github(route: string, raw = false) {
    const res = await fetch(`https://api.github.com/repos/${repo}/${route}`, {
      credentials: "omit", referrerPolicy: "no-referrer", redirect: "error", signal,
      headers: { Accept: raw ? "application/vnd.github.raw+json" : "application/vnd.github+json" },
    });
    if (!res.ok) throw Error(`GitHub returned ${res.status}. Check the public link or try again later.`);
    return res;
  }
  // GitHub tree and blob links don't delimit a branch like feature/review
  // from the folder. Saved sources already have that boundary.
  if (typeof input === "string" && path && !sha.test(ref)) {
    const heads: { ref: string }[] = await (await github("git/matching-refs/heads/" + ref)).json();
    const full = `refs/heads/${ref}/${path}`;
    const branch = heads.find(h => full === h.ref || full.startsWith(h.ref + "/"));
    if (branch) {
      ref = branch.ref.slice("refs/heads/".length);
      path = full.slice(branch.ref.length + 1);
    }
  }
  const head = await (await github("commits/" + encodeURIComponent(ref))).json();
  const commit = head.sha;
  const tree = head.commit?.tree?.sha;
  if (!sha.test(commit) || !sha.test(tree) || (sha.test(ref) && ref !== commit)) throw Error("Invalid GitHub commit.");
  if (typeof input !== "string" && commit === input.Commit) throw Error("Already at this commit.");
  const data = await (await github(`git/trees/${tree}?recursive=1`)).json();
  if (data.truncated) throw Error("GitHub returned an incomplete tree. Upload the skill folder manually.");
  const entries: Entry[] = data.tree;
  const available = entries.filter(e => e.path === "SKILL.md" || e.path.endsWith("/SKILL.md"))
    .map(e => e.path.split("/").slice(0, -1).join("/"))
    .filter(p => (!p || safePath.test(p)) && (path === undefined || path === p));
  // A skills.sh slug may be the frontmatter name rather than the folder.
  // Let the person choose without fetching unselected files to guess.
  const matches = available.filter(p => !slug || (p || repo).split("/").at(-1) === slug);
  const paths = matches.length ? matches : available;
  if (!paths.length) throw Error("No matching SKILL.md found. Try a direct link to the GitHub folder.");
  async function load(dir: string) {
    if (!paths.includes(dir)) throw Error("Choose a skill folder.");
    const prefix = dir ? dir + "/" : "";
    const items = entries.filter(e => e.path.startsWith(prefix) && e.type !== "tree");
    if (items.length > 32 || items.reduce((sum, e) => sum + e.size, 0) > 1024 * 1024) {
      throw Error("Choose a folder with at most 32 files and 1 MiB of text.");
    }
    for (const e of items) {
      if (!safePath.test(e.path) || !sha.test(e.sha) || e.type !== "blob" || !["100644", "100755"].includes(e.mode)
        || !Number.isSafeInteger(e.size) || e.size < 0 || (e.path !== prefix + "SKILL.md" && e.path.endsWith("/SKILL.md"))) {
        throw Error("Select a single skill with regular files. Hidden paths, nested skills and links are unavailable.");
      }
    }
    const files = new Map<string, string>();
    for (const e of items) {
      const bytes = await (await github("git/blobs/" + e.sha, true)).arrayBuffer();
      const text = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true }).decode(bytes);
      if (bytes.byteLength !== e.size || text.includes("\0")) throw Error(`Could not read ${e.path} as text.`);
      files.set(e.path.slice(prefix.length), text);
    }
    const draft = skillDraft(files.get("SKILL.md") || "");
    if (!draft) throw Error("The skill needs a name, description and instructions in SKILL.md.");
    return { files, name: draft.name, source: { Repo: repo, Ref: sha.test(ref) ? "HEAD" : ref, Path: dir, Commit: commit } };
  }
  return { paths, commit, load, unmatched: !matches.length };
}
