import { parseFrontmatter } from "./highlight";
import { api } from "./lib";
import type { ConversationMeta } from "./types";

export interface Version {
  Name: string;
  Version: number;
  Description: string;
  Author: string;
  CreatedAt: number;
  Connections: string[];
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

// Accept a complete file, bare or in one outer fence. A plain answer stays
// editable as an example, even when it contains snippets or partial YAML.
export function skillDraft(answer: string, conversation: ConversationMeta) {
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
  const update = conversation.Coworker === "tahoma" && conversation.Kind === "web"
    ? conversation.Title.match(/^([a-z0-9-]+) v([1-9]\d*) ·/) : null;
  return {name, text: text + "\n", update: update && {name: update[1], version: Number(update[2])}};
}
