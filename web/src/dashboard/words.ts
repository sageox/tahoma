// People's words, not the machine's: the dashboard shows a person's name, a conversation's title
// and a schedule as a person would say them. Each function takes text and gives text; the page
// escapes it as it does any other text.

import type { TahomaJSONFields, TahomaJSONResult, ImportState, ImportedFolder } from "./types";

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

// cronWords says a schedule's cron (robfig/cron's standard five fields, or a descriptor such as
// @daily) in words: "0 9 * * 1-5" is "Every weekday at 9:00". It knows the common patterns; for
// any other it gives "", and the page shows the cron itself.
const cronDays = ["Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"];
const cronDayNames: Record<string, number> = {
  sun: 0,
  mon: 1,
  tue: 2,
  wed: 3,
  thu: 4,
  fri: 5,
  sat: 6,
};

export function cronWords(expr: unknown): string {
  let s = String(expr ?? "")
    .trim()
    .replace(/^(?:CRON_)?TZ=\S+\s+/, "");
  const named: Record<string, string> = {
    "@yearly": "0 0 1 1 *",
    "@annually": "0 0 1 1 *",
    "@monthly": "0 0 1 * *",
    "@weekly": "0 0 * * 0",
    "@daily": "0 0 * * *",
    "@midnight": "0 0 * * *",
    "@hourly": "0 * * * *",
  };
  if (Object.hasOwn(named, s)) s = named[s];
  const every = s.match(/^@every\s+(\d+)([smh])$/);
  if (every) {
    const n = +every[1];
    const units: Record<string, string> = { s: "second", m: "minute", h: "hour" };
    const unit = units[every[2]];
    return n === 1 ? `Every ${unit}` : `Every ${n} ${unit}s`;
  }
  const f = s.split(/\s+/);
  if (f.length !== 5) return "";
  const [min, hour, dom, mon, dow] = f;
  const num = (v: string, lo: number, hi: number): number | null =>
    /^\d+$/.test(v) && +v >= lo && +v <= hi ? +v : null;
  const step = (v: string): number | null => {
    const m = v.match(/^\*\/(\d+)$/);
    return m && +m[1] > 0 ? +m[1] : null;
  };
  const pad = (n: number): string => String(n).padStart(2, "0");
  const and = (xs: string[]): string =>
    xs.length > 1 ? xs.slice(0, -1).join(", ") + " and " + xs[xs.length - 1] : xs[0];
  if (mon !== "*") return "";
  // The minutes and hours: every minute, every N minutes, every hour or N hours at a minute,
  // or one or more times of day.
  if (dom === "*" && dow === "*") {
    if (min === "*" && hour === "*") return "Every minute";
    // A step that doesn't divide the hour or the day leaves a shorter gap at its end
    // (*/45 fires at :00 and :45), so only a step that does is said as an interval.
    const minStep = step(min);
    if (minStep && 60 % minStep === 0 && hour === "*") return `Every ${minStep} minutes`;
    const m = num(min, 0, 59);
    if (m !== null && hour === "*") return m === 0 ? "Every hour" : `Every hour at ${pad(m)} past`;
    const hourStep = step(hour);
    if (m !== null && hourStep && 24 % hourStep === 0)
      return `Every ${hourStep} hours` + (m ? ` at ${pad(m)} past` : "");
  }
  const m = num(min, 0, 59);
  const hours = hour.split(",").map((h) => num(h, 0, 23));
  if (m === null || hours.some((h) => h === null)) return "";
  const at = "at " + and((hours as number[]).map((h) => `${h}:${pad(m)}`));
  // The days: every day, the days of the week, or a day of the month.
  if (dom === "*" && dow === "*") return `Every day ${at}`;
  if (dom === "*") {
    const days = new Set<number>();
    for (const part of dow.toLowerCase().split(",")) {
      const r = part
        .split("-")
        .map((d) => (Object.hasOwn(cronDayNames, d) ? cronDayNames[d] : num(d, 0, 7)));
      if (r.length > 2 || r.some((x) => x === null)) return "";
      const a = r[0] as number;
      const b = (r[1] ?? a) as number;
      if (b < a) return "";
      for (let d = a; d <= b; d++) days.add(d % 7);
    }
    const list = [...days].sort((a, b) => a - b);
    const key = list.join(",");
    if (key === "1,2,3,4,5") return `Every weekday ${at}`;
    if (key === "0,6") return `Every Saturday and Sunday ${at}`;
    if (list.length === 7) return `Every day ${at}`;
    // The week as people say it, Monday first.
    return `Every ${and(list.sort((a, b) => (a || 7) - (b || 7)).map((d) => cronDays[d]))} ${at}`;
  }
  const d = num(dom, 1, 31);
  if (d === null || dow !== "*") return "";
  const nth =
    d % 10 === 1 && d !== 11
      ? "st"
      : d % 10 === 2 && d !== 12
        ? "nd"
        : d % 10 === 3 && d !== 13
          ? "rd"
          : "th";
  return `Every month on the ${d}${nth} ${at}`;
}

// nextRunWords says when a schedule next fires, at (Unix seconds), on the clock of its
// timezone tz, as its cron is read: "Tue 9:00 AM" within the coming six days, so the day names
// it, and "Dec 24, 9:00 AM" after. now is Unix seconds too. No time, and the words are "".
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
    return say(undefined); // a timezone the browser doesn't know: its own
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
  top: ["watch", "connections", "call_people", "skill_versions"],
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
  was: { watch?: unknown; call_people?: unknown; skill_versions?: Record<string, number> } | null | undefined,
  now: { watch?: unknown; call_people?: unknown; skill_versions?: Record<string, number> } | null | undefined,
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

// Goal lifecycle states in plain English.
const goalStates: Record<string, string> = {
  planning: "Planning",
  working: "Working",
  checking: "Checking",
  ready: "Ready for review",
  needs_person: "Needs person",
  accepted: "Accepted",
  stopped: "Stopped",
};

export const goalStateWords = (s: unknown): string =>
  goalStates[String(s || "")] || String(s || "");

// Check states for a goal's submitted commit. Missing CI is always shown as
// "Not checked", never as a pass.
const goalChecks: Record<string, string> = {
  "": "Not checked",
  not_checked: "Not checked",
  pending: "Checking",
  passed: "Passed",
  failed: "Failed",
};

export const goalCheckWords = (s: unknown): string => {
  const key = String(s ?? "");
  return Object.hasOwn(goalChecks, key) ? goalChecks[key] : key;
};
