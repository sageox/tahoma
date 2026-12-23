// People's words, not the machine's: the dashboard shows a person's name, a conversation's title
// and a schedule as a person would say them. The page escapes the labels like any other text.

import type { ScheduleRule, TahomaJSONFields, TahomaJSONResult, ImportState, ImportedFolder } from "./types";

// plainName is a person as the dashboard names them: "Daniel Reyes (U0EXAMPLE1)", Tahoma's
// label for a Slack user it knows, is "Daniel Reyes", and a web sign-in's "web:ana@example.com"
// is "ana@example.com". A bare Slack ID, with no name to show, stays as it is.
export function plainName(s: unknown): string {
  return String(s ?? "")
    .replace(/^web:/, "")
    .replace(/\s*\([UWB][A-Z0-9]{6,}\)$/, "");
}

// plainTitle is a conversation's title without Slack's markup. A title is the start of the
// message that began the conversation, so it can hold Slack's syntax: <@U123> mentions (the
// coworker's own, mostly) are dropped, as Tahoma adds the name before the ones it knows
// ("Ana <@U123>"); <#C123|ops> is "#ops"; <https://x|label> is "label" and <https://x> the
// address; *bold*, _italic_ and ~struck~ lose their marks; &amp;, &lt; and &gt; are characters.
export function plainTitle(s: unknown): string {
  return String(s ?? "")
    .replace(/<@[UW][A-Z0-9]+(?:\|([^>]*))?>/g, (_, label: string | undefined) =>
      label ? "@" + label : ""
    )
    .replace(/<!subteam\^[A-Z0-9]+(?:\|([^>]*))?>/g, (_, label: string | undefined) =>
      label ? (label.startsWith("@") ? label : "@" + label) : "a group"
    )
    .replace(/<!(here|channel|everyone)(?:\|[^>]*)?>/g, "@$1")
    .replace(/<#[A-Z0-9]+(?:\|([^>]*))?>/g, (_, label: string | undefined) =>
      label ? "#" + label : "a channel"
    )
    .replace(/<((?:https?|mailto):[^|>]+)(?:\|([^>]*))?>/g, (_, url: string, label?: string) =>
      label || url.replace(/^mailto:/, "")
    )
    .replace(/(^|[\s(])([*_~])(?=\S)([^*_~\n]*?\S)\2(?=$|[\s.,;:!?)])/g, "$1$3")
    .replace(/&lt;/g, "<")
    .replace(/&gt;/g, ">")
    .replace(/&amp;/g, "&")
    .replace(/\s+/g, " ")
    .trim();
}

// The owner sends normalized filters and the next instant. The browser only
// formats them. An interval of 24 hours can drift from local midnight at DST.
const dayNames: Record<string, string> = {
  mon: "Monday", tue: "Tuesday", wed: "Wednesday", thu: "Thursday",
  fri: "Friday", sat: "Saturday", sun: "Sunday",
};
const monthNames = [
  "January", "February", "March", "April", "May", "June",
  "July", "August", "September", "October", "November", "December",
];
const list = new Intl.ListFormat("en-GB");

function ordinal(day: number): string {
  if (day >= 11 && day <= 13) return day + "th";
  return day + (["th", "st", "nd", "rd"][day % 10] || "th");
}

export function scheduleWords(rule: ScheduleRule): string {
  if (rule?.version !== 1) return "Timing unavailable";
  const minutes = rule.every_minutes;
  if (minutes !== undefined) {
    if (minutes === 60) return "Every hour";
    return minutes % 60 === 0 ? `Every ${minutes / 60} hours` : `Every ${minutes} minutes`;
  }
  const calendar = rule.calendar;
  if (!calendar?.times.length) return "Timing unavailable";
  const { times, weekdays, months, month_days: dates } = calendar;
  const monthList = months?.length ? list.format(months.map(m => monthNames[m - 1])) : "";
  let when = "Every day";
  if (dates?.length) {
    const days = list.format(dates.map(ordinal));
    when = monthList ? `Every ${monthList} on the ${days}` : `Every month on the ${days}`;
  } else {
    if (weekdays?.length && weekdays.length < 7) {
      when = weekdays.join(",") === "mon,tue,wed,thu,fri"
        ? "Every weekday"
        : `Every ${list.format(weekdays.map(d => dayNames[d]))}`;
    }
    if (monthList) when += ` in ${monthList}`;
  }
  return `${when} at ${list.format(times.map(t => t.replace(/^0/, "")))}`;
}

// Calendar schedules display their own zone. Intervals use the viewer's local clock.
export function nextRunWords(at: number, tz: string | undefined, now: number): string {
  if (!at) return "";
  const when = new Date(at * 1000);
  const soon = at - now < 6 * 86400;
  const say = (timeZone?: string) =>
    when.toLocaleDateString(
      "en-US",
      soon ? { weekday: "short", timeZone } : { month: "short", day: "numeric", timeZone }
    ) +
    (soon ? " " : ", ") +
    when.toLocaleTimeString("en-US", { hour: "numeric", minute: "2-digit", timeZone });
  try {
    return say(tz || undefined);
  } catch {
    return say("UTC") + " UTC"; // The browser may lack a zone supported by the owner.
  }
}

// serviceName is a connection's id as people write the service's name: "github" is "GitHub",
// "google-drive" is "Google Drive".
const serviceNames: Record<string, string> = {
  github: "GitHub",
  gitlab: "GitLab",
  gmail: "Gmail",
  hubspot: "HubSpot",
  pagerduty: "PagerDuty",
  posthog: "PostHog",
  clickup: "ClickUp",
  youtube: "YouTube",
  linkedin: "LinkedIn",
  openai: "OpenAI",
  sageox: "SageOx",
};

export function serviceName(id: unknown): string {
  const s = String(id ?? "");
  return (
    serviceNames[s.toLowerCase()] ||
    s
      .split(/[-_ ]+/)
      .filter(Boolean)
      .map((w) => serviceNames[w.toLowerCase()] || w[0].toUpperCase() + w.slice(1))
      .join(" ")
  );
}

// connectionWords says one of a coworker's connections and where it stands: the service, who
// asked for its sign-in when someone did, and its state: "Linear, requested by Ana · connected".
// The person who asked is all Tahoma knows: whoever opened the link chose the account.
export function connectionWords(id: string, by: string, state: string): string {
  return serviceName(id) + (by ? ", requested by " + plainName(by) : "") + (state ? " · " + state : "");
}

// formKeyProblem says why the Config tab's form can't show settings (Edit raw's JSON) as
// Tahoma would read them, or "" when it can. Tahoma matches a key in any case and keeps the
// last of two that match, while the form reads only the lowercase key: with "Watch" it would
// show no channels, and with "url" and then "URL" in a connection it would show one server
// while Tahoma saved the other. Keys the form reads must be lowercase and appear once.
const formKeys = {
  top: ["watch", "connections", "call_people", "skill_versions", "workspace_files"],
  connection: ["id", "kind", "url", "app", "headers", "asker"],
};

export function formKeyProblem(v: unknown): string {
  const check = (o: unknown, known: string[], where: string): string => {
    if (!o || typeof o !== "object" || Array.isArray(o)) return "";
    const seen = new Set<string>();
    for (const k of Object.keys(o as Record<string, unknown>)) {
      const low = k.toLowerCase();
      if (!known.includes(low)) continue;
      if (k !== low) return `Write "${k}"${where} as "${low}" to use the form.`;
      if (seen.has(low)) return `"${low}" is in${where} twice.`;
      seen.add(low);
    }
    return "";
  };
  const top = check(v, formKeys.top, "");
  if (top) return top;
  const obj = v as Record<string, unknown> | null | undefined;
  const conns = Array.isArray(obj?.connections) ? obj.connections : [];
  for (const [i, c] of conns.entries()) {
    const p = check(c, formKeys.connection, ` in connection ${i + 1}`);
    if (p) return p;
  }
  return "";
}

// configNote is a revision's note for what the Config tab's form changed between the saved
// settings was and now, for a save with no note of its own: "Watch #deploys; stop watching
// #ops; call people a card waits on". names gives each channel's name by id, without the #.
export function configNote(
  was: { watch?: unknown; call_people?: unknown; skill_versions?: Record<string, number>; workspace_files?: unknown } | null | undefined,
  now: { watch?: unknown; call_people?: unknown; skill_versions?: Record<string, number>; workspace_files?: unknown } | null | undefined,
  names?: Record<string, string> | null
): string {
  const list = (v: unknown): string[] => (Array.isArray(v) ? (v as string[]) : []);
  const before = new Set(list(was?.watch));
  const after = new Set(list(now?.watch));
  const named = (ch: string) => (names?.[ch] ? "#" + names[ch] : "a channel");
  const added = [...after].filter((ch) => !before.has(ch)).map(named);
  const gone = [...before].filter((ch) => !after.has(ch)).map(named);
  const parts = [
    added.length ? "watch " + added.join(", ") : "",
    gone.length ? "stop watching " + gone.join(", ") : "",
  ];
  if ((was?.call_people === true) !== (now?.call_people === true))
    parts.push(
      now?.call_people === true ? "call people a card waits on" : "stop calling people a card waits on"
    );
  const pins = now?.skill_versions || {};
  for (const [name, version] of Object.entries(pins)) {
    if (Number.isInteger(version) && was?.skill_versions?.[name] !== version)
      parts.push(`use ${name} v${version}`);
  }
  for (const name of Object.keys(was?.skill_versions || {})) {
    if (!Object.hasOwn(pins, name)) parts.push(`remove ${name}`);
  }
  const workspace = list(now?.workspace_files);
  if (JSON.stringify(list(was?.workspace_files)) !== JSON.stringify(workspace)) {
    parts.push(workspace.length ? "update workspace backups" : "turn off workspace backups");
  }
  const note = parts.filter(Boolean).join("; ");
  return note.charAt(0).toUpperCase() + note.slice(1);
}

// choiceRisk is what a person should know before giving a new coworker this harness or sandbox
// (field "harness" or "sandbox"), or "" when it is an ordinary choice. args is the args an
// imported tahoma.json sets, if any: the script harness runs args[0] as a shell script (or one
// that echoes each message back), the acp harness runs args as its agent's command, and any other
// harness gets them as extra arguments, all in the sandbox with its environment. The local and machine sandboxes share a computer account's
// files and sign-ins. A command is shown whole, never cut short: the page lets it wrap and scroll.
export function choiceRisk(field: string, value: string, args?: unknown): string {
  const list = Array.isArray(args) ? (args as string[]) : [];
  if (field === "harness" && value === "script")
    return (
      "The script harness is for testing Tahoma: it runs a shell script instead of an agent, by default one that echoes each message back." +
      (list.length
        ? ` The imported tahoma.json sets that script, and it runs in the coworker's sandbox, with the sandbox's environment:\n${list[0]}`
        : "")
    );
  if (field === "harness" && value === "acp")
    return list.length
      ? `The acp harness runs this command as the coworker's agent, in its sandbox, with the sandbox's environment and secrets:\n${shellWords(list)}`
      : "The acp harness runs the command in the coworker's args as its agent, and this tahoma.json sets none.";
  // Another harness that takes args (claude, opencode) gets them as extra arguments to its CLI, which
  // can change what it runs, such as a config override that adds an MCP server's command.
  if (field === "harness" && list.length)
    return `The imported tahoma.json passes these extra arguments to ${value || "the harness"}, and they can change what it runs, such as adding an MCP server's command:\n${shellWords(list)}`;
  if (field === "sandbox" && value === "local")
    return "The local sandbox is not isolated: the coworker runs on Tahoma's own computer, with its home folder, files and sign-ins. Use it only for development.";
  if (field === "sandbox" && value === "machine")
    return "The machine sandbox is not isolated: the coworker runs on the machine named in Image, as the user running tahoma machine there, with that account's home folder, files and sign-ins.";
  if (field === "sandbox" && value === "rex")
    return "The rex sandbox is not isolated from the other coworkers on its server: the coworker runs on the Rex server named in Image, as the user the server runs as, and can read the files of every coworker there.";
  return "";
}

// setupRisk is what a person should know before creating a coworker with an imported setup.sh:
// it runs as the sandbox is set up, before the agent starts, with the sandbox's environment and
// secrets; or "" without one. It is shown whole.
export function setupRisk(script?: string): string {
  return script
    ? `The imported setup.sh runs in the coworker's sandbox as it is set up, before the agent starts, with the sandbox's environment and secrets:\n${script}`
    : "";
}

// imageRisk is what a person should know before creating a coworker whose image an imported
// tahoma.json chose: its sandbox starts from that image and runs its commands with the
// sandbox's environment and secrets; or "" without one.
export function imageRisk(image?: string): string {
  return image
    ? `The imported tahoma.json sets the image ${image}. The sandbox starts from it and runs it with the coworker's environment and secrets.`
    : "";
}

// importAfter is the New coworker dialog's import state after importing a folder: got is
// importFolder's answer, or the Error it threw, and fieldImage the Image field as it holds the
// imported image once applied (it drops line breaks). A failed import changes nothing. A good
// one replaces the files and settings; its image is remembered as the field holds it, and an
// import that sets no image keeps the last one's, since that image is still in the field.
export function importAfter(
  prev: ImportState,
  got: ImportedFolder | Error,
  fieldImage = ""
): ImportState {
  if (got instanceof Error) return prev;
  return { files: got.files, settings: got.settings, image: "#n_img" in got.form ? fieldImage : prev.image };
}

// importedImageWarns is whether the Image field holds an image an import chose.
export const importedImageWarns = (field: string, state: ImportState): boolean =>
  !!field && field === state.image;

interface CreateConfirmInput {
  harness?: string;
  sandbox?: string;
  args?: unknown;
  setup?: boolean;
  image?: boolean;
}

// createConfirm is what Create asks before making a coworker with any of these risks: a short
// line for each, the sandbox's first, since a browser's own dialog cuts long text. The
// commands, scripts and image themselves are shown in full under their fields, so the lines
// name them without repeating them. r is {harness, sandbox} as they will be (a default
// filled in), args from an imported tahoma.json, setup (whether one was imported) and
// image (an imported image still in the field); it gives "" when there is nothing to ask.
export function createConfirm(r: CreateConfirmInput): string {
  const args = Array.isArray(r.args) ? r.args : [];
  const lines: string[] = [];
  if (r.sandbox === "local")
    lines.push("The local sandbox is not isolated: the coworker runs on Tahoma's own computer.");
  if (r.sandbox === "machine")
    lines.push("The machine sandbox is not isolated: the coworker runs as a user on the machine in Image.");
  if (r.setup) lines.push("An imported setup.sh runs as the sandbox is set up.");
  if (r.image) lines.push("The sandbox starts from an imported image.");
  if (r.harness === "script")
    lines.push(
      args.length
        ? "The script harness runs the imported script instead of an agent."
        : "The script harness runs a shell script instead of an agent."
    );
  else if (r.harness === "acp")
    lines.push(
      args.length
        ? "The acp harness runs the imported command as its agent."
        : "The acp harness has no command to run."
    );
  else if (args.length)
    lines.push(`${r.harness || "The harness"} gets imported extra arguments, which can change what it runs.`);
  return lines.length
    ? lines.map((l) => "• " + l).join("\n") + "\n\nEach is shown in full in the form. Create it anyway?"
    : "";
}

// shellWords is a command's words as a shell would take them: one with a space or a quote in it
// is single-quoted.
const shellWords = (args: string[]): string =>
  args.map((a) => (/^[\w@%+=:,./-]+$/.test(a) ? a : "'" + a.replace(/'/g, "'\\''") + "'")).join(" ");

// readTahomaJSON reads an exported tahoma.json as Tahoma will: Tahoma matches its keys
// without regard to case, the last of two that differ only in case winning, so they are
// lowercased here, and a key with anything but ASCII letters, digits and _ is refused, and the dialog's warnings and the request to create the coworker both use
// what this returns. args must be a list of strings, as Tahoma requires. It returns the
// fields the New coworker form has (name, harness, sandbox…) and the settings it has none for.
export function readTahomaJSON(text: string): TahomaJSONResult {
  const raw: unknown = JSON.parse(text);
  if (!raw || typeof raw !== "object" || Array.isArray(raw))
    throw new Error("tahoma.json is not an object");
  const cfg: Record<string, unknown> = {};
  for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
    // Go also folds some letters outside ASCII into ASCII ones ("argſ" is args, "\u212Aey" is
    // key), which lowercasing doesn't, so a key Tahoma would read under another name is refused.
    if (!/^[A-Za-z][A-Za-z0-9_]*$/.test(k))
      throw new Error(`tahoma.json: ${JSON.stringify(k)} is not a setting's name`);
    cfg[k.toLowerCase()] = v;
  }
  const strings = (v: unknown): v is string[] =>
    Array.isArray(v) && v.every((a) => typeof a === "string");
  if ("args" in cfg && !strings(cfg.args))
    throw new Error("tahoma.json: args must be a list of strings");
  // The values that go into the form's fields are checked here, before any is applied, so a
  // tahoma.json the form can't take changes nothing.
  for (const k of ["name", "handle", "harness", "model", "sandbox", "image", "channel"])
    if (cfg[k] != null && typeof cfg[k] !== "string")
      throw new Error(`tahoma.json: ${k} must be text`);
  if (cfg.repos != null && !strings(cfg.repos))
    throw new Error("tahoma.json: repos must be a list of strings");
  const { name, handle, schedules: _schedules, harness, model, sandbox, image, repos, channel, ...settings } =
    cfg;
  void _schedules;
  const fields: TahomaJSONFields = {
    name: name as string | undefined,
    handle: handle as string | undefined,
    harness: harness as string | undefined,
    model: model as string | undefined,
    sandbox: sandbox as string | undefined,
    image: image as string | undefined,
    repos: repos as string[] | undefined,
    channel: channel as string | undefined,
  };
  return { fields, settings: settings as Record<string, unknown> & { args?: string[] } };
}

// The coworker states, by the word that goes with each dot: indigo for running, an indigo ring
// for queued, grey for idle and hollow for paused. Gold is kept for what needs a person.
const cwStateWords: Record<string, string> = {
  running: "running",
  queued: "queued",
  idle: "idle",
  paused: "paused",
};

export const stateWord = (s: unknown): string => cwStateWords[String(s || "")] || String(s || "");
