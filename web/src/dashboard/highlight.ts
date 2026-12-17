// Lightweight, XSS-safe, single-pass syntax highlighting and markdown frontmatter parsing
// for coworker config files (AGENTS.md, SOUL.md, setup.sh, skills/*, tahoma.json).
// Every character of the input is HTML-escaped via esc() before wrapping in <span class="hl-*">.

import { esc } from "./lib";
import { md } from "./markdown";

export type FileLang = "markdown" | "shell" | "json" | "python" | "js" | "yaml" | "text";

export function fileLang(path: string): FileLang {
  const low = path.toLowerCase();
  if (low.endsWith(".md") || low.endsWith(".markdown")) return "markdown";
  if (low.endsWith(".sh") || low.endsWith(".bash") || low.endsWith(".zsh")) return "shell";
  if (low.endsWith(".json")) return "json";
  if (low.endsWith(".py")) return "python";
  if (/\.(?:[cm]?js|[cm]?ts|jsx|tsx)$/.test(low)) return "js";
  if (low.endsWith(".yml") || low.endsWith(".yaml")) return "yaml";
  return "text";
}

export function fileLangLabel(lang: FileLang): string {
  switch (lang) {
    case "markdown":
      return "Markdown";
    case "shell":
      return "Shell";
    case "json":
      return "JSON";
    case "python":
      return "Python";
    case "js":
      return "JavaScript";
    case "yaml":
      return "YAML";
    default:
      return "Plain text";
  }
}

const span = (cls: string, text: string): string => `<span class="hl-${cls}">${esc(text)}</span>`;

// Shell keywords and common setup.sh builtins/commands.
const SH_KEYWORDS = new Set([
  "if", "then", "else", "elif", "fi", "for", "in", "do", "done", "while", "until",
  "case", "esac", "function", "select", "time", "coproc", "set", "unset", "export",
  "local", "readonly", "declare", "typeset", "return", "exit", "break", "continue",
  "shift", "trap", "exec", "eval", "source", "true", "false",
]);

const SH_BUILTINS = new Set([
  "echo", "printf", "read", "cd", "pwd", "mkdir", "rmdir", "rm", "cp", "mv", "ln",
  "chmod", "chown", "touch", "cat", "head", "tail", "tee", "grep", "egrep", "sed",
  "awk", "cut", "sort", "uniq", "tr", "wc", "find", "xargs", "curl", "wget", "tar",
  "unzip", "gzip", "jq", "git", "npm", "npx", "node", "python", "python3", "pip",
  "pip3", "uv", "apt", "apt-get", "dpkg", "brew", "apk", "yum", "dnf", "sudo", "env",
  "which", "command", "test", "sleep", "kill", "mktemp", "install", "go", "cargo",
]);

function highlightShellDoubleQuoted(s: string): string {
  let out = "";
  let i = 0;
  let buf = "";
  const flush = () => {
    if (buf) {
      out += span("str", buf);
      buf = "";
    }
  };
  while (i < s.length) {
    if (s[i] === "\\" && i + 1 < s.length) {
      buf += s.slice(i, i + 2);
      i += 2;
      continue;
    }
    if (s[i] === "$") {
      const m = s.slice(i).match(/^\$(?:\{[^}\n]+\}|[A-Za-z_][A-Za-z0-9_]*|[0-9@#?$!*-])/);
      if (m) {
        flush();
        out += span("var", m[0]);
        i += m[0].length;
        continue;
      }
    }
    buf += s[i++];
  }
  flush();
  return out;
}

function highlightShellLine(line: string, lineIndex: number): string {
  if (lineIndex === 0 && line.startsWith("#!")) {
    return span("shebang", line);
  }
  let out = "";
  let i = 0;
  let cmdPos = true; // true at start of line or right after ; | && || ( { then do else

  while (i < line.length) {
    const ch = line[i];

    // Whitespace (match \s so non-ASCII spaces like NBSP or form feed never stall the bare-word reader)
    if (/\s/.test(ch)) {
      let j = i + 1;
      while (j < line.length && /\s/.test(line[j])) j++;
      out += esc(line.slice(i, j));
      i = j;
      continue;
    }

    // Comment (when preceded by start or whitespace)
    if (ch === "#" && (i === 0 || /\s/.test(line[i - 1]))) {
      out += span("cmt", line.slice(i));
      break;
    }

    // Single-quoted string
    if (ch === "'") {
      const end = line.indexOf("'", i + 1);
      const tok = end >= 0 ? line.slice(i, end + 1) : line.slice(i);
      out += span("str", tok);
      i += tok.length;
      cmdPos = false;
      continue;
    }

    // Double-quoted string (with $VAR highlighting inside)
    if (ch === '"') {
      let j = i + 1;
      while (j < line.length) {
        if (line[j] === "\\" && j + 1 < line.length) j += 2;
        else if (line[j] === '"') {
          j++;
          break;
        } else j++;
      }
      out += highlightShellDoubleQuoted(line.slice(i, j));
      i = j;
      cmdPos = false;
      continue;
    }

    // Backtick command substitution
    if (ch === "`") {
      const end = line.indexOf("`", i + 1);
      const tok = end >= 0 ? line.slice(i, end + 1) : line.slice(i);
      out += span("str", tok);
      i += tok.length;
      cmdPos = false;
      continue;
    }

    // Variable expansion $VAR / ${VAR} / $(...)
    if (ch === "$") {
      if (line[i + 1] === "(") {
        out += span("op", "$(");
        i += 2;
        cmdPos = true;
        continue;
      }
      const m = line.slice(i).match(/^\$(?:\{[^}\n]+\}|[A-Za-z_][A-Za-z0-9_]*|[0-9@#?$!*-])/);
      if (m) {
        out += span("var", m[0]);
        i += m[0].length;
        cmdPos = false;
        continue;
      }
    }

    // Operators, pipes, redirects
    const op = line.slice(i).match(/^(?:2>&1|>&2|>>|<<-?|&&|\|\||;;|[|;&()<>])/);
    if (op) {
      out += span("op", op[0]);
      i += op[0].length;
      if (/^(?:&&|\|\||[|;(])$/.test(op[0])) cmdPos = true;
      continue;
    }

    // Read a bare word token
    let j = i;
    while (j < line.length && !/[\s'"`|;&()<>]/.test(line[j])) {
      if (line[j] === "\\" && j + 1 < line.length) j += 2;
      else j++;
    }
    if (j === i) {
      out += esc(line[i++]);
      continue;
    }
    const word = line.slice(i, j);
    i = j;

    // Assignment: FOO=bar (at command position)
    const assign = cmdPos && word.match(/^([A-Za-z_][A-Za-z0-9_]*)(=)(.*)$/);
    if (assign) {
      out += span("var", assign[1]) + span("op", assign[2]);
      if (assign[3]) out += highlightShellWordValue(assign[3]);
      // stay in cmdPos for `FOO=1 cmd`
      continue;
    }

    if (SH_KEYWORDS.has(word)) {
      out += span("kw", word);
      cmdPos = /^(?:then|do|else|elif|time|coproc|!|export|local|readonly|declare|typeset)$/.test(word);
    } else if (cmdPos && SH_BUILTINS.has(word)) {
      out += span("fn", word);
      cmdPos = false;
    } else if (/^--?[A-Za-z0-9][\w-]*(=.*)?$/.test(word)) {
      const eq = word.indexOf("=");
      if (eq > 0) {
        out += span("flag", word.slice(0, eq)) + span("op", "=") + highlightShellWordValue(word.slice(eq + 1));
      } else {
        out += span("flag", word);
      }
      cmdPos = false;
    } else if (/^\d+(?:\.\d+)?$/.test(word)) {
      out += span("num", word);
      cmdPos = false;
    } else if (cmdPos) {
      out += span("fn", word);
      cmdPos = false;
    } else {
      out += highlightShellWordValue(word);
    }
  }
  return out;
}

function highlightShellWordValue(word: string): string {
  if (!word.includes("$")) return esc(word);
  let out = "";
  let i = 0;
  while (i < word.length) {
    if (word[i] === "$") {
      const m = word.slice(i).match(/^\$(?:\{[^}\n]+\}|[A-Za-z_][A-Za-z0-9_]*|[0-9@#?$!*-])/);
      if (m) {
        out += span("var", m[0]);
        i += m[0].length;
        continue;
      }
    }
    const next = word.indexOf("$", i + 1);
    const end = next >= 0 ? next : word.length;
    out += esc(word.slice(i, end));
    i = end;
  }
  return out;
}

function highlightJSONLine(line: string): string {
  const re = /("(?:\\.|[^"\\])*")(\s*:)?|\b(true|false|null)\b|-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|[{}\[\],:]/g;
  let out = "";
  let last = 0;
  let m: RegExpExecArray | null;
  while ((m = re.exec(line)) !== null) {
    if (m.index > last) out += esc(line.slice(last, m.index));
    if (m[1]) {
      if (m[2]) out += span("key", m[1]) + span("op", m[2]);
      else out += span("str", m[1]);
    } else if (m[3]) {
      out += span("kw", m[3]);
    } else if (/^[{}\[\],:]$/.test(m[0])) {
      out += span("op", m[0]);
    } else {
      out += span("num", m[0]);
    }
    last = re.lastIndex;
  }
  if (last < line.length) out += esc(line.slice(last));
  return out;
}

const PY_KEYWORDS = new Set([
  "and", "as", "assert", "async", "await", "break", "class", "continue", "def",
  "del", "elif", "else", "except", "False", "finally", "for", "from", "global",
  "if", "import", "in", "is", "lambda", "None", "nonlocal", "not", "or", "pass",
  "raise", "return", "True", "try", "while", "with", "yield",
]);

const JS_KEYWORDS = new Set([
  "async", "await", "break", "case", "catch", "class", "const", "continue", "default",
  "delete", "do", "else", "export", "extends", "false", "finally", "for", "from",
  "function", "if", "import", "in", "instanceof", "interface", "let", "new", "null",
  "of", "return", "static", "super", "switch", "this", "throw", "true", "try", "type",
  "typeof", "undefined", "var", "void", "while", "yield",
]);

function highlightGenericCodeLine(line: string, lang: "python" | "js"): string {
  const cmtChar = lang === "python" ? "#" : "//";
  const kws = lang === "python" ? PY_KEYWORDS : JS_KEYWORDS;
  let out = "";
  let i = 0;
  while (i < line.length) {
    if (line.startsWith(cmtChar, i)) {
      out += span("cmt", line.slice(i));
      break;
    }
    const ch = line[i];
    if (ch === '"' || ch === "'" || (lang === "js" && ch === "`")) {
      let j = i + 1;
      while (j < line.length) {
        if (line[j] === "\\" && j + 1 < line.length) j += 2;
        else if (line[j] === ch) {
          j++;
          break;
        } else j++;
      }
      out += span("str", line.slice(i, j));
      i = j;
      continue;
    }
    const num = line.slice(i).match(/^(?:0x[0-9a-fA-F]+|\d+(?:\.\d+)?)\b/);
    if (num && (i === 0 || !/[A-Za-z0-9_$]/.test(line[i - 1]))) {
      out += span("num", num[0]);
      i += num[0].length;
      continue;
    }
    const id = line.slice(i).match(/^[A-Za-z_$][A-Za-z0-9_$]*/);
    if (id) {
      const w = id[0];
      if (kws.has(w)) out += span("kw", w);
      else if (line[i + w.length] === "(") out += span("fn", w);
      else out += esc(w);
      i += w.length;
      continue;
    }
    out += esc(ch);
    i++;
  }
  return out;
}

function highlightYamlLine(line: string): string {
  if (/^\s*#/.test(line)) return span("cmt", line);
  const m = line.match(/^(\s*(?:-\s+)?)([A-Za-z0-9_.-]+)(:)(\s*)(.*)$/);
  if (!m) return esc(line);
  const [, lead, key, colon, space, rest] = m;
  let val = esc(rest);
  if (rest) {
    if (/^(?:true|false|null|~)$/i.test(rest)) val = span("kw", rest);
    else if (/^-?\d+(?:\.\d+)?$/.test(rest)) val = span("num", rest);
    else if (/^["'].*["']$/.test(rest)) val = span("str", rest);
    else val = span("str", rest);
  }
  return esc(lead) + span("key", key) + span("op", colon) + esc(space) + val;
}

// highlightCode renders code with syntax colors and a line-number gutter.
export function highlightCode(src: string, lang: FileLang): string {
  const normalized = src.replace(/\r\n?/g, "\n");
  const lines = normalized.split("\n");
  const rows = lines
    .map((line, idx) => {
      let html: string;
      if (lang === "shell") html = highlightShellLine(line, idx);
      else if (lang === "json") html = highlightJSONLine(line);
      else if (lang === "python" || lang === "js") html = highlightGenericCodeLine(line, lang);
      else if (lang === "yaml") html = highlightYamlLine(line);
      else html = esc(line);
      return `<div class="code-line"><span class="code-ln" aria-hidden="true">${idx + 1}</span><span class="code-tx">${html || " "}</span></div>`;
    })
    .join("");
  return `<div class="codeview" data-lang="${esc(lang)}"><code>${rows}</code></div>`;
}

// parseFrontmatter splits optional YAML frontmatter (---\nkey: val\n---) at the top of a
// markdown file (such as skills/<name>/SKILL.md) from its markdown body.
export function parseFrontmatter(src: string): { meta: Array<[string, string]>; body: string } {
  const norm = src.replace(/\r\n?/g, "\n");
  const m = norm.match(/^---\n([\s\S]*?)\n---(?:\n|$)/);
  if (!m) return { meta: [], body: norm };
  const meta: Array<[string, string]> = [];
  for (const raw of m[1].split("\n")) {
    // Match skillFrontmatter and yamlValue on the server. Nested keys
    // cannot override the skill name, and quoted hashes are literal.
    const kv = raw.match(/^([A-Za-z0-9_.-]+):\s*(.*)$/);
    if (!kv) continue;
    const value = kv[2].trim();
    const quoted = value.match(/^(["'])(.*?)\1(?:\s+#.*)?$/);
    meta.push([kv[1], quoted ? quoted[2] : value.replace(/(?:^| )#.*/, "").trimEnd()]);
  }
  return { meta, body: norm.slice(m[0].length) };
}

// renderMarkdownFile renders a markdown config file with optional frontmatter chips and
// syntax-highlighted fenced code blocks (shell/json/python/js/yaml) via md().
export function renderMarkdownFile(src: string): string {
  const { meta, body } = parseFrontmatter(src);
  const fm = meta.length
    ? `<dl class="cfg-fm">${meta
        .map(([k, v]) => `<div><dt>${esc(k)}</dt><dd>${esc(v)}</dd></div>`)
        .join("")}</dl>`
    : "";
  const rendered = body.trim() ? md(body) : "";
  return `${fm}<div class="cfg-md">${rendered}</div>`;
}

// The grid and revision headings belong to the caller. Bound the quadratic
// line comparison for large files by showing both complete sides instead.
export function textDiff(before = "", after = ""): string {
  const lines = (s: string) => (s ? s.split("\n") : []);
  const a = lines(before);
  const b = lines(after);
  if ((a.length + 1) * (b.length + 1) > 1_000_000 || a.length + b.length > 10_000) {
    return `<div class="del">${esc(before)}</div><div class="add">${esc(after)}</div>`;
  }
  return sideBySide(lineDiff(a, b));
}

type DiffSide = [" " | "-" | "+", string] | null;
type DiffRow = [DiffSide, DiffSide];

// lineDiff pairs the lines of a and b as rows of [old, new] sides. A side is [" ", line] for a
// line in both, ["-", line] for one only in a, or ["+", line] for one only in b. The lines
// removed between two lines in both sit beside the lines added there, the shorter run padded
// with null.
function lineDiff(a: string[], b: string[]): DiffRow[] {
  // LCS line diff; configs are small.
  const n = a.length;
  const m = b.length;
  const L = Array.from({ length: n + 1 }, () => new Int32Array(m + 1));
  for (let i = n - 1; i >= 0; i--)
    for (let j = m - 1; j >= 0; j--)
      L[i][j] = a[i] === b[j] ? L[i + 1][j + 1] + 1 : Math.max(L[i + 1][j], L[i][j + 1]);
  let i = 0;
  let j = 0;
  const del: DiffSide[] = [];
  const add: DiffSide[] = [];
  const rows: DiffRow[] = [];
  const pair = () => {
    while (del.length || add.length) rows.push([del.shift() ?? null, add.shift() ?? null]);
  };
  while (i < n || j < m) {
    if (i < n && j < m && a[i] === b[j]) {
      pair();
      rows.push([
        [" ", a[i++]],
        [" ", b[j++]],
      ]);
    } else if (j < m && (i === n || L[i][j + 1] >= L[i + 1][j])) {
      add.push(["+", b[j++]]);
    } else {
      del.push(["-", a[i++]]);
    }
  }
  pair();
  return rows;
}

// sideBySide is lineDiff's rows as the diff grid's cells, two to a row. Consecutive lines in
// both with no change within 3 rows fold into one row, as git diff shows only hunks; a single
// such line stays, since its fold would take as much room.
function sideBySide(rows: DiffRow[]): string {
  const near = rows.map((_, k) =>
    rows.slice(Math.max(0, k - 3), k + 4).some(([old]) => old?.[0] !== " ")
  );
  const cell = (s: DiffSide, right = false) =>
    s
      ? `<div class="${s[0] === "-" ? "del" : s[0] === "+" ? "add" : right ? "repeat" : ""}">${s[0]} ${esc(s[1])}</div>`
      : `<div class="none"></div>`;
  let out = "";
  let folded = 0;
  const fold = () => {
    const f = folded ? `<div class="fold">⋯ ${folded} unchanged lines</div>` : "";
    folded = 0;
    return f;
  };
  rows.forEach((r, k) => {
    if (r[0]?.[0] !== " ") {
      if (!k || rows[k - 1][0]?.[0] === " ") out += fold() + '<div class="changes">';
      out += cell(r[0]) + cell(r[1]);
      if (k === rows.length - 1 || rows[k + 1][0]?.[0] === " ") out += "</div>";
    } else if (near[k] || ((near[k - 1] ?? true) && (near[k + 1] ?? true))) {
      out += fold() + cell(r[0]) + cell(r[1], true);
    } else {
      folded++;
    }
  });
  return out + fold();
}
