// md renders the markdown in a message (a coworker's answer, a status line, a person's
// prompt) as HTML for innerHTML. That text is model output that anyone who can put words in
// front of a coworker (a Slack message, a web page, a tool result) can steer, so md lets no
// HTML of its own through: every character of the source is escaped, and the only tags in its
// result are the ones md writes itself. Links keep only http, https, mailto and relative
// URLs. It reads the source in time and stack depth that grow with its length, not with how
// it nests: lists and quotes past MD_DEPTH levels are drawn as text, and no pattern here
// backtracks over a long line. What it writes is bounded too: a message draws at most
// MD_ELEMENTS elements (paragraphs, line breaks, list items, table cells, links, code, bold,
// italic...), and the rest of it is shown as plain text, and a table has at most MD_COLUMNS
// columns. So no message, however its markdown is built, makes the page build more than
// that many elements. And it judges at most MD_LINKS candidate links in a message, kept or
// refused, and reads at most MD_HREF_CHARS characters of their destinations; past either,
// link syntax is shown as written. A page that draws many messages at once calls mdPage
// first: then all of them together draw at most MD_PAGE elements and read at most
// MD_PAGE_HREF_CHARS characters of destinations, and what is past that is shown as written.
//
// It reads the markdown answers are written in (CommonMark and GitHub's tables): headings,
// paragraphs (a line break stays a line break), ordered and unordered lists, nested by
// indenting, blockquotes, tables, fenced code, horizontal rules, inline code, bold, italic,
// links and bare http(s) URLs. Not raw HTML, images, indented code or setext headings. It
// also reads the markup a Slack message is written in, as Slack shows it: <https://x|label> and
// <mailto:a@b|label> are links, <@U123> is @ and the person's name, <#C123|ops> is #ops, and
// <!here> is @here. Names come from mdNames (mdSetNames); a mention Tahoma has no name for
// shows its label, or else its ID.

const MD_DEPTH = 8;
const MD_COLUMNS = 64;
const MD_ELEMENTS = 20000;
const MD_LINKS = 2000;
const MD_PAGE = 50000;
const MD_RUNS = 2000;
const MD_HREF = 8192;
const MD_HREF_CHARS = 1 << 18;
const MD_PAGE_HREF_CHARS = 1 << 20;

// mdNames maps Slack IDs (U…, W…, C…) to the names Tahoma knows for them.
let mdNames: Record<string, string> = {};

export function mdSetNames(names?: Record<string, string> | null): void {
  mdNames = Object.assign({}, mdNames, names || {});
}

// The elements, candidate links and destination characters the message may still use.
let mdLeft = 0;
let mdLinksLeft = 0;
let mdHrefLeft = 0;
// What the page's messages may still use between them, after mdPage.
let mdPageLeft = Infinity;
let mdPageHrefLeft = Infinity;

// mdPage starts a page of messages: the md calls until the next mdPage draw at most n
// elements and read at most chars characters of link destinations between them.
export function mdPage(n = MD_PAGE, chars = n === Infinity ? Infinity : MD_PAGE_HREF_CHARS): void {
  mdPageLeft = n;
  mdPageHrefLeft = chars;
}

// mdRest shows lines as written, as the rest of a message past MD_ELEMENTS.
function mdRest(lines: string[]): string {
  return `<div class="md-rest">${mdEsc(lines.join("\n"))}</div>`;
}

const MD_ESC_MAP: Record<string, string> = {
  "&": "&amp;",
  "<": "&lt;",
  ">": "&gt;",
  '"': "&quot;",
  "'": "&#39;",
};

export function mdEsc(s: unknown): string {
  return String(s).replace(/[&<>"']/g, (c) => MD_ESC_MAP[c]);
}

export function md(src: unknown): string {
  const lines = String(src ?? "").replace(/\r\n?/g, "\n").split("\n");
  const budget = Math.max(0, Math.min(MD_ELEMENTS, mdPageLeft));
  mdLeft = budget;
  mdLinksLeft = MD_LINKS;
  const chars = Math.max(0, Math.min(MD_HREF_CHARS, mdPageHrefLeft));
  mdHrefLeft = chars;
  const html = `<div class="md">${mdBlocks(lines, 0, false)}</div>`;
  mdPageLeft -= budget - mdLeft;
  mdPageHrefLeft -= chars - mdHrefLeft;
  return html;
}

// mdPlain renders text as written, for Tahoma's own messages (status lines), which hold
// words a model wrote beside links Tahoma made: no markdown is read in it, so those words
// cannot form a link, or turn the real one into code or text. Each place link appears in
// text, as written, is a link, if it is an http(s) URL; nothing else is. Line breaks show
// through CSS, so text of any size is one element and its links.
export function mdPlain(text: unknown, link?: unknown): string {
  const s = String(text ?? "");
  const safeLink =
    typeof link === "string" && /^https?:\/\//i.test(link) && mdHref(link) === link ? link : "";
  const a = safeLink
    ? `<a href="${mdEsc(safeLink)}" target="_blank" rel="noopener noreferrer">${mdEsc(safeLink)}</a>`
    : "";
  return `<div class="md-plain">${safeLink ? s.split(safeLink).map(mdEsc).join(a) : mdEsc(s)}</div>`;
}

const ENTITY_MAP: Record<string, string> = { colon: ":", tab: "", newline: "" };

// mdHref is the href md writes for a link to url, or "" when the link may not be followed:
// any scheme but http, https and mailto. It judges url as a browser would read it, and
// harder: tabs, newlines and other control characters are dropped and entities and percent
// escapes decoded first, so "java&#115;cript:", "JaVaScRiPt:" and " javascript%3A" are all
// refused. A relative URL with a colon before its first / ? or # is refused too, since a
// browser could take what is before the colon for a scheme.
export function mdHref(url: unknown): string {
  const raw = String(url);
  if (raw.length > MD_HREF) return ""; // no real link is this long, and decoding it is not free
  const s = raw.replace(/[\u0000- \u007f-\u009f]+/g, "");
  if (!s) return "";
  let probe = s;
  for (let i = 0; i < 3 && /[%&]/.test(probe); i++) {
    // undo up to three layers of encoding
    const next = probe
      .replace(/&#x([0-9a-f]+);?/gi, (_, h: string) =>
        String.fromCodePoint(Math.min(parseInt(h, 16), 0x10ffff))
      )
      .replace(/&#([0-9]+);?/g, (_, d: string) =>
        String.fromCodePoint(Math.min(parseInt(d, 10), 0x10ffff))
      )
      .replace(/&(colon|tab|newline);?/gi, (_, n: string) => ENTITY_MAP[n.toLowerCase()] ?? "")
      .replace(/%([0-9a-f]{2})/gi, (_, h: string) => String.fromCharCode(parseInt(h, 16)))
      .replace(/[\u0000- \u007f-\u009f]+/g, "");
    if (next === probe) break;
    probe = next;
  }
  const scheme = /^([a-z][a-z0-9+.-]*):/i.exec(probe);
  if (scheme) return /^(https?|mailto)$/i.test(scheme[1]) && /^(https?|mailto):/i.test(s) ? s : "";
  const colon = probe.indexOf(":");
  if (colon >= 0 && !/[/?#]/.test(probe.slice(0, colon))) return "";
  return s;
}

// The block patterns. Each is anchored and has no nested repetition, so it fails fast on a
// long line.
const MD_FENCE = /^ {0,3}(`{3,}|~{3,})/;
const MD_HEADING = /^ {0,3}(#{1,6})(?:[ \t]|$)/;
const MD_QUOTE = /^ {0,3}>/;
const MD_ITEM = /^( {0,3})([-*+]|[0-9]{1,9}[.)])(?:[ \t]|$)/;
const MD_INDENT = /^[ \t]*/;

function mdIsRule(line: string): boolean {
  if (!/^ {0,3}[-*_]/.test(line)) return false;
  const t = line.replace(/[ \t]/g, "");
  return t.length >= 3 && /^(?:-+|\*+|_+)$/.test(t);
}

// mdIndent is the width of line's indent, a tab counting four. It counts, rather than
// expanding the tabs, so a line of a million tabs costs no more than a line of a million
// letters.
function mdIndent(line: string): number {
  let w = 0;
  for (let i = 0; i < line.length; i++) {
    if (line[i] === " ") w++;
    else if (line[i] === "\t") w += 4;
    else break;
  }
  return w;
}

// mdDedent takes n columns of indent off line. What is left of the indent is spaces, as
// wide as before; past MD_RUNS characters of it, it is left as it was written, tabs and all,
// so a long indent is not expanded fourfold. Only its width matters past that point.
function mdDedent(line: string, n: number): string {
  let w = 0;
  let i = 0;
  while (w < n && (line[i] === " " || line[i] === "\t")) w += line[i++] === "\t" ? 4 : 1;
  const ws = MD_INDENT.exec(line.slice(i, i + MD_RUNS + 1))![0];
  if (ws.length <= MD_RUNS) return " ".repeat(w - n + mdIndent(ws)) + line.slice(i + ws.length);
  return " ".repeat(w - n) + line.slice(i);
}

// mdCells splits a table row into its first max cells, keeping \| as a | inside a cell. It
// reads no further than the end of the last of them, so a long row costs no more than those.
function mdCells(line: string, max: number): string[] {
  let s = line.trim();
  if (s.startsWith("|")) s = s.slice(1);
  if (s.endsWith("|") && !s.endsWith("\\|")) s = s.slice(0, -1);
  const cells: string[] = [];
  let cur = "";
  let from = 0;
  for (let i = s.indexOf("|"); cells.length < max; i = s.indexOf("|", i + 1)) {
    if (i < 0) {
      cells.push((cur + s.slice(from)).trim());
      break;
    }
    if (i > 0 && s[i - 1] === "\\") {
      cur += s.slice(from, i - 1) + "|";
      from = i + 1;
      continue;
    }
    cells.push((cur + s.slice(from, i)).trim());
    cur = "";
    from = i + 1;
  }
  return cells;
}

function mdTableAligns(line: string): string[] | null {
  if (!line.includes("-") || !/^[ \t|:-]+$/.test(line)) return null;
  const cells = mdCells(line, MD_COLUMNS + 1);
  if (!cells.every((c) => /^:?-+:?$/.test(c))) return null;
  return cells.map((c) => (c.endsWith(":") ? (c.startsWith(":") ? "c" : "r") : ""));
}

// mdStarts says whether line begins a block other than a paragraph, which ends the
// paragraph before it.
function mdStarts(line: string, depth: number): boolean {
  return (
    MD_FENCE.test(line) ||
    MD_HEADING.test(line) ||
    mdIsRule(line) ||
    (depth < MD_DEPTH && (MD_QUOTE.test(line) || MD_ITEM.test(line)))
  );
}

// mdBlocks renders lines as blocks. depth is how many lists and quotes hold them; tight
// draws paragraphs without <p>, as a list item with no blank lines in it is drawn.
function mdBlocks(lines: string[], depth: number, tight: boolean): string {
  const out: string[] = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    if (!line.trim()) {
      i++;
      continue;
    }
    // Past MD_ELEMENTS, the rest is text: in its own element at the top, and bare inside a
    // list item or quote, which is already an element.
    if (mdLeft <= 0) {
      out.push(depth ? mdEsc(lines.slice(i).join("\n")) : mdRest(lines.slice(i)));
      break;
    }

    let m = MD_FENCE.exec(line);
    if (m) {
      const fence = m[1];
      const body: string[] = [];
      i++;
      while (i < lines.length) {
        const close = MD_FENCE.exec(lines[i]);
        if (
          close &&
          close[1][0] === fence[0] &&
          close[1].length >= fence.length &&
          !lines[i].trim().slice(close[1].length).trim()
        ) {
          i++;
          break;
        }
        body.push(lines[i++]);
      }
      mdLeft -= 2;
      out.push(`<pre><code>${mdEsc(body.join("\n"))}</code></pre>`);
      continue;
    }

    m = MD_HEADING.exec(line);
    if (m) {
      let text = line.trim().slice(m[1].length).trim();
      const closing = /(?:^|[ \t])#+$/.exec(text.slice(-200)); // an optional closing run of #
      if (closing) text = text.slice(0, text.length - closing[0].length).trim();
      mdLeft--;
      out.push(`<h${m[1].length}>${mdInline(text)}</h${m[1].length}>`);
      i++;
      continue;
    }

    if (mdIsRule(line)) {
      mdLeft--;
      out.push("<hr>");
      i++;
      continue;
    }

    if (depth < MD_DEPTH && MD_QUOTE.test(line)) {
      const body: string[] = [];
      while (i < lines.length && MD_QUOTE.test(lines[i]))
        body.push(lines[i++].replace(/^ {0,3}> ?/, ""));
      mdLeft--;
      out.push(`<blockquote>${mdBlocks(body, depth + 1, false)}</blockquote>`);
      continue;
    }

    if (depth < MD_DEPTH && MD_ITEM.test(line)) {
      i = mdList(lines, i, depth, out);
      continue;
    }

    if (line.includes("|") && i + 1 < lines.length) {
      const aligns = mdTableAligns(lines[i + 1]);
      const head = mdCells(line, MD_COLUMNS + 1);
      // A table's wrapper, header and each row are drawn only while the message has the
      // elements for them; the rows past that are shown as text.
      if (
        aligns &&
        aligns.length === head.length &&
        head.length <= MD_COLUMNS &&
        mdLeft >= 2 * head.length + 6
      ) {
        mdLeft -= head.length + 5;
        const cell = (tag: string, c: string, k: number) =>
          `<${tag}${aligns[k] ? ` class="${aligns[k]}"` : ""}>${mdInline(c)}</${tag}>`;
        let html = `<div class="md-table"><table><thead><tr>${head.map((c, k) => cell("th", c, k)).join("")}</tr></thead><tbody>`;
        i += 2;
        while (
          i < lines.length &&
          lines[i].trim() &&
          lines[i].includes("|") &&
          !mdStarts(lines[i], depth) &&
          mdLeft >= aligns.length + 1
        ) {
          mdLeft -= aligns.length + 1;
          const row = mdCells(lines[i++], aligns.length);
          html += `<tr>${aligns.map((_, k) => cell("td", row[k] ?? "", k)).join("")}</tr>`;
        }
        out.push(html + "</tbody></table></div>");
        continue;
      }
    }

    // A paragraph is one element and each line after its first a <br>. Each line is drawn
    // as it is read, so the paragraph stops at the line where the message runs out.
    const para: string[] = [];
    mdLeft--;
    while (
      i < lines.length &&
      lines[i].trim() &&
      (para.length === 0 || (mdLeft > 0 && !mdStarts(lines[i], depth)))
    ) {
      if (para.length) mdLeft--;
      para.push(mdInline(lines[i++].trim()));
    }
    const text = para.join("<br>");
    out.push(tight ? text : `<p>${text}</p>`);
  }
  return out.join("");
}

// mdList renders the list that starts at lines[i] into out and returns the index of the
// line after it. An item runs on over lines indented past its marker, and over blank lines
// that such a line follows; the next marker of the same kind at the list's indent starts
// the next item.
function mdList(lines: string[], i: number, depth: number, out: string[]): number {
  const first = MD_ITEM.exec(lines[i])!;
  const base = first[1].length;
  const ordered = /[0-9]/.test(first[2]);
  const delim = first[2].slice(-1);
  const items: string[][] = [];
  let loose = false;
  mdLeft--; // the list, then each item; a list always has its first
  while (i < lines.length) {
    const m = MD_ITEM.exec(lines[i]);
    if (!m || m[1].length !== base || /[0-9]/.test(m[2]) !== ordered || m[2].slice(-1) !== delim)
      break;
    if (items.length && mdLeft <= 0) break; // the items past MD_ELEMENTS are shown as text
    mdLeft--;
    const offset = m[0].length + MD_INDENT.exec(lines[i].slice(m[0].length))![0].length;
    const body = [lines[i].slice(offset)];
    i++;
    let blank = false;
    while (i < lines.length) {
      const l = lines[i];
      if (!l.trim()) {
        let j = i;
        while (j < lines.length && !lines[j].trim()) j++;
        if (j >= lines.length || mdIndent(lines[j]) <= base) break;
        for (; i < j; i++) body.push(""); // the whole blank run, so it is scanned once
        blank = true;
        continue;
      }
      const ind = mdIndent(l);
      if (ind > base) {
        body.push(mdDedent(l, Math.min(offset, ind)));
        i++;
        continue;
      }
      if (MD_ITEM.test(l) || mdStarts(l, depth)) break;
      body.push(l);
      i++; // a lazy continuation of the item's paragraph
    }
    if (blank && body.slice(0, -1).some((l, k) => !l && body[k + 1] && !MD_ITEM.test(body[k + 1])))
      loose = true;
    items.push(body);
    if (i < lines.length && !lines[i].trim()) {
      let j = i;
      while (j < lines.length && !lines[j].trim()) j++;
      const nextItem = j < lines.length ? MD_ITEM.exec(lines[j]) : null;
      if (nextItem && nextItem[1].length === base) {
        loose = true;
        i = j;
      }
    }
  }
  const n = ordered ? parseInt(first[2], 10) : 1;
  const tag = ordered ? "ol" : "ul";
  out.push(
    `<${tag}${ordered && n !== 1 ? ` start="${n}"` : ""}>${items.map((b) => `<li>${mdBlocks(b, depth + 1, !loose)}</li>`).join("")}</${tag}>`
  );
  return i;
}

// mdInline renders one line's inline markdown. Code spans come first, and their insides are
// taken as they are; each becomes a placeholder (\uE000 index \uE001) while links, bold and
// italic are read around it, so a span can sit in a link's text or in bold, and becomes
// <code> at the end. The source's own \uE000 and \uE001 become U+FFFD, so it cannot forge one.
function mdInline(s: string): string {
  s = s.replace(/[\uE000\uE001]/g, "\uFFFD");
  // The first MD_RUNS runs of backticks, once; next[k] is the next run as long as run k. A
  // backtick past them is shown as written, so a line of them costs no more than a short one.
  const at: number[] = [];
  const len: number[] = [];
  const next: Array<number | undefined> = [];
  const seen = new Map<number, number>();
  for (let i = s.indexOf("`"); i >= 0 && at.length < MD_RUNS; i = s.indexOf("`", i)) {
    let j = i;
    while (s[j] === "`") j++;
    at.push(i);
    len.push(j - i);
    i = j;
  }
  for (let k = at.length - 1; k >= 0; k--) {
    next[k] = seen.get(len[k]);
    seen.set(len[k], k);
  }
  const codes: string[] = [];
  let text = "";
  let from = 0;
  for (let k = 0; k < at.length; k++) {
    const close = next[k];
    if (close === undefined || mdLeft <= 0) continue;
    mdLeft--;
    const n = len[k];
    const end = at[close];
    let code = s.slice(at[k] + n, end);
    if (code.length > 1 && code.startsWith(" ") && code.endsWith(" ") && /[^ ]/.test(code))
      code = code.slice(1, -1);
    text += s.slice(from, at[k]) + "\uE000" + codes.length + "\uE001";
    codes.push(`<code>${mdEsc(code)}</code>`);
    from = end + n;
    k = close;
  }
  text += s.slice(from);
  const out = mdSpans(text);
  return codes.length ? out.replace(/\uE000([0-9]+)\uE001/g, (_, k: string) => codes[+k]) : out;
}

// A link's text holds no brackets and its URL no spaces, parentheses or code spans, so each
// [ starts at most one scan, which the next [ stops. A bare URL ends at a code span too. Slack's
// <url|label> and <@U123|label> end at the first >, and their parts hold no line break.
const MD_LINK =
  /<(?<surl>(?:https?|mailto):[^|<>\s\uE000\uE001]+)(?:\|(?<slabel>[^<>\n\uE000\uE001]*))?>|<(?<sig>[@#!])(?<sid>[A-Za-z0-9^]{1,64})(?:\|(?<mlabel>[^<>\n\uE000\uE001]*))?>|\[(?<text>[^[\]\n]+)\]\((?<url>[^()\s\uE000\uE001]*)\)|\bhttps?:\/\/[^\s<>"'`\uE000\uE001]+/gi;

// mdMention is what a Slack mention shows: @ and a person's or group's name, # and a channel's,
// or "" when the text is not a mention Slack writes (it then shows as written).
function mdMention(sig: string, id: string, label?: string): string {
  if (sig === "@" && /^[UW][A-Z0-9]+$/.test(id)) return "@" + (mdNames[id] || label || id);
  if (sig === "#" && /^[CGD][A-Z0-9]+$/.test(id))
    return "#" + String(label || mdNames[id] || id).replace(/^#/, "");
  if (sig === "!" && /^(here|channel|everyone)$/.test(id)) return "@" + id;
  if (sig === "!" && /^subteam\^[A-Z0-9]+$/.test(id))
    return label ? (label.startsWith("@") ? label : "@" + label) : "a group";
  return "";
}

function mdSpans(s: string): string {
  let out = "";
  let last = 0;
  let m: RegExpExecArray | null;
  MD_LINK.lastIndex = 0;
  while (mdLeft > 0 && mdLinksLeft > 0 && (m = MD_LINK.exec(s))) {
    mdLinksLeft--;
    const g = m.groups!;
    if (g.sig) {
      // a Slack mention: names come from Tahoma's directory, not the message, so strip
      // private-use placeholder chars to prevent forging code-span tokens.
      const name = mdMention(g.sig, g.sid, g.mlabel).replace(/[\uE000\uE001]/g, "\uFFFD");
      if (name) mdLeft--;
      out +=
        mdEmph(s.slice(last, m.index)) +
        (name ? `<span class="md-ment">${mdEsc(name)}</span>` : mdEsc(m[0]));
      last = MD_LINK.lastIndex;
      continue;
    }
    const text = g.surl ? g.slabel || g.surl.replace(/^mailto:/i, "") : g.text;
    let url = g.surl || g.url || "";
    let end = MD_LINK.lastIndex;
    if (text === undefined) {
      // a bare URL, less the punctuation that ends its sentence
      let tail = m[0].length;
      while (tail > 0 && ".,;:!?*_".includes(m[0][tail - 1])) tail--;
      url = m[0].slice(0, tail);
      if (url.endsWith(")") && !url.includes("(")) url = url.slice(0, -1);
      end = m.index + url.length;
      MD_LINK.lastIndex = end;
    }
    // Each destination read, kept or refused, spends its length; one past what is left is
    // not read, and shows as written.
    const href = url.length <= mdHrefLeft ? ((mdHrefLeft -= url.length), mdHref(url)) : "";
    if (href) mdLeft--;
    out +=
      mdEmph(s.slice(last, m.index)) +
      (href
        ? `<a href="${mdEsc(href)}" target="_blank" rel="noopener noreferrer">${text === undefined ? mdEsc(url) : mdEmph(text)}</a>`
        : mdEmph(s.slice(m.index, end)));
    last = end;
  }
  return out + mdEmph(s.slice(last));
}

const MD_EMPH: Array<[RegExp, string]> = [
  [/()\*\*([^*\n]+)\*\*/g, "strong"],
  [/(^|[^\w])__([^_\n]+)__(?!\w)/g, "strong"],
  [/(^|[^*\w])\*([^*\s](?:[^*\n]*[^*\s])?)\*(?![*\w])/g, "em"],
  [/(^|[^_\w])_([^_\s](?:[^_\n]*[^_\s])?)_(?![_\w])/g, "em"],
];

// mdEmph renders bold (**x**, __x__) and italic (*x*, _x_), escaping everything else. Each
// pattern's middle stops at the next marker character, so a line full of * fails in one
// pass rather than trying every pair. Past MD_ELEMENTS the markers stay as text.
function mdEmph(s: string): string {
  s = mdEsc(s);
  for (const [re, tag] of MD_EMPH) {
    if (mdLeft <= 0) break; // the rest stays as written, unread
    let out = "";
    let last = 0;
    let m: RegExpExecArray | null;
    re.lastIndex = 0;
    while (mdLeft > 0 && (m = re.exec(s))) {
      mdLeft--;
      out += s.slice(last, m.index) + `${m[1]}<${tag}>${m[2]}</${tag}>`;
      last = re.lastIndex;
    }
    s = out + s.slice(last);
  }
  return s;
}
