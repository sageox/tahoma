import { parseFrontmatter } from "./highlight";
import { api } from "./lib";
import type { ConversationMeta } from "./types";

export type SkillSource = { Repo: string; Path: string; Ref: string; Commit: string };
export interface Proposal {
  Proposal: number;
  Name: string;
  Base: number;
  Description: string;
  Connections: string[];
  Source: SkillSource | null;
  Origin: string;
  Proposer: string;
  ProposedAt: number;
  Reviewer: string;
  ReviewedAt: number;
}

export interface Version extends Omit<Proposal, "Base"> {
  Version: number;
  Author: string;
  CreatedAt: number;
  Users: { ID: string; Name: string }[];
}

// The API orders releases newest first within each skill.
export async function library(signal?: AbortSignal) {
  const result = new Map<string, Version[]>();
  for (const v of await api<Version[]>("/api/skills", undefined, signal)) {
    if (!result.has(v.Name)) result.set(v.Name, []);
    result.get(v.Name)!.push(v);
  }
  return result;
}

// Match the brief locally against the latest version. A name or connection
// word counts as much as two distinct words in a description.
export function relatedSkills(brief: string, catalog: Map<string, Version[]>) {
  const words = (s: string) => new Set(s.toLowerCase().match(/[\p{L}\p{N}]{2,}/gu));
  const terms = [...words(brief)].filter(w => !/^(the|and|for|from|with|when|this|that|to|in|of|on|an|my|is|it|me)$/.test(w));
  if (!terms.length) return [];
  return [...catalog.values()].map(([v]) => {
    const ids = words([v.Name, ...v.Connections].join(" "));
    const description = words(v.Description);
    const score = terms.reduce((n, t) => n + (ids.has(t) ? 2 : description.has(t) ? 1 : 0), 0);
    return {v, score};
  }).filter(m => m.score >= 2).sort((a, b) => b.score - a.score).slice(0, 3).map(m => m.v);
}

// Only Review in Config supplies a version. Consume it once, before waiting
// for the library, so reload, Back and Discard never reapply it.
export function takeSkillProposal(): { name: string; version: number } | undefined {
  const proposal = history.state?.skill;
  if (proposal) history.replaceState(null, "");
  return proposal;
}

// Manual selection and Review in Config both edit the same unsaved revision.
export function skillChange(selected: Record<string, number>, files: Record<string, string>, name: string, version: number) {
  if (version && Object.keys(files).some(p => p.startsWith(`skills/${name}/`))) {
    return `Remove local skills/${name}/ files before selecting this skill.`;
  }
  const versions = { ...selected };
  if (version) versions[name] = version;
  else delete versions[name];
  return { skill_versions: Object.keys(versions).length ? versions : undefined };
}

// Accept a complete file, bare or in one outer fence. A plain answer stays
// editable as an example, even when it contains snippets or partial YAML.
export function skillDraft(answer: string, conversation?: ConversationMeta) {
  const raw = answer.trim().replace(/\r\n?/g, "\n");
  const fence = raw.match(/^(`{3,}|~{3,})(?:markdown|md|skill\.md)?[ \t]*\n([\s\S]*)\n\1$/i);
  if (fence && fence[2].split("\n").some(line => line.trim() === fence[1])) return;
  const text = fence ? fence[2].trim() : raw;
  const {meta, body} = parseFrontmatter(text);
  const fields = new Map(meta);
  const name = fields.get("name");
  if (!name || !fields.get("description") || !body.trim()) return;
  // The chat title is a hint for the editor, never authority to publish.
  // A suggested name in a reply alone always starts a new skill.
  const update = conversation?.Coworker === "tahoma" && conversation.Kind === "web"
    ? conversation.Title.match(/^([a-z0-9-]+) v([1-9]\d*) ·/) : null;
  return {name, text: text + "\n", update: update && {name: update[1], version: Number(update[2])}};
}
