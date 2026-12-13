// Tests for the dashboard's markdown renderer (web/src/dashboard/markdown.ts, compiled into
// internal/tahoma/web/assets/). TestMarkdownRenderer (markdown_test.go) runs this file with
// `node --test`; run it alone with
//
//   node --test internal/tahoma/testdata/markdown_test.mjs
//
// The dashboard bundle exports its pure helpers without DOM side effects when loaded in Node,
// so this imports the compiled ESM entry referenced by web/index.html and calls md directly.
// md returns a string of HTML, so no DOM is needed: safeTags checks that every tag in that
// string is one md writes.
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";

const indexHTML = readFileSync(new URL("../web/index.html", import.meta.url), "utf8");
const entryMatch = indexHTML.match(/<script\s+type="module"[^>]*\ssrc="(\/assets\/dashboard[^"]+\.js)"/);
assert.ok(entryMatch, "web/index.html has no dashboard module script");
const dashboard = await import(new URL("../web" + entryMatch[1], import.meta.url).href);
const md = s => dashboard.md(s);
const mdPlain = (s, link) => dashboard.mdPlain(s, link);

// The tags and attributes md may write. Its text is escaped, so every < in what it returns
// starts one of these, and a quote never appears inside an attribute's value.
const TAGS = new Set(["div", "p", "br", "h1", "h2", "h3", "h4", "h5", "h6", "ul", "ol", "li", "blockquote", "pre", "code",
  "strong", "em", "a", "hr", "table", "thead", "tbody", "tr", "th", "td", "span"]);
const ATTRS = { a: new Set(["href", "target", "rel"]), ol: new Set(["start"]), div: new Set(["class"]), span: new Set(["class"]), th: new Set(["class"]), td: new Set(["class"]) };
const TAG = /<(\/?)([a-z0-9]+)((?:\s+[a-z-]+="[^"<>]*")*)\s*>/g;

function safeTags(html) {
  for (const m of html.matchAll(TAG)) {
    const name = m[2];
    assert.ok(TAGS.has(name), `tag <${name}> in ${html.slice(0, 200)}`);
    for (const a of m[3].matchAll(/([a-z-]+)="([^"]*)"/g)) {
      assert.ok(ATTRS[name]?.has(a[1]), `attribute ${a[1]} on <${name}>`);
      if (a[1] === "href") assert.match(a[2], /^(https?:|mailto:|[^:]*$|[^:]*[/?#])/i, `href ${a[2]}`);
      if (a[1] === "start") assert.match(a[2], /^[0-9]+$/);
      if (a[1] === "class") assert.match(a[2], /^(md|md-table|md-rest|md-plain|md-ment|c|r)$/);
    }
    if (name === "a" && !m[1]) assert.match(m[3], /target="_blank" rel="noopener noreferrer"/);
  }
  const rest = html.replace(TAG, "");
  assert.ok(!/[<>]/.test(rest), `a < or > outside md's tags: ${rest.slice(0, 200)}`);
  return html;
}

const hrefs = html => [...html.matchAll(/href="([^"]*)"/g)].map(m => m[1]);

test("script and event-handler HTML is shown as text", () => {
  for (const s of [
    "<script>alert(1)</script>",
    '<img src=x onerror="alert(1)">',
    "<svg/onload=alert(1)>",
    "**<b onmouseover=alert(1)>bold</b>**",
    "[<img src=x onerror=alert(1)>](https://example.com)",
    "| <script>x</script> | b |\n|---|---|\n| <img onerror=1> | c |",
    "# <iframe src=javascript:alert(1)>",
    "> <style>body{display:none}</style>",
    "- <a href=javascript:alert(1)>x</a>",
    "`<script>`",
    "```\n<script>alert(1)</script>\n```",
    '[x](https://e.com" onclick="alert(1))',
    "[x](https://e.com'onmouseover='alert(1))",
  ]) {
    const html = safeTags(md(s));
    assert.ok(!/<(script|img|svg|iframe|style|b )/i.test(html), html);
  }
  assert.match(md("<script>alert(1)</script>"), /&lt;script&gt;alert\(1\)&lt;\/script&gt;/);
});

test("a raw HTML block is text", () => {
  const html = safeTags(md('<div onclick="steal()">\n<p>hi</p>\n</div>\n\n<details open ontoggle=alert(1)>'));
  assert.match(html, /&lt;div onclick=&quot;steal\(\)&quot;&gt;/);
  assert.ok(!html.includes("<details"));
});

test("links with a script scheme are not links, in every spelling", () => {
  const bad = [
    "javascript:alert(1)", "JaVaScRiPt:alert(1)", " javascript:alert(1)", "\tjavascript:alert(1)",
    "java\tscript:alert(1)", "java\nscript:alert(1)", "javascript\u0000:alert(1)", "\u0001javascript:alert(1)",
    "javascript%3Aalert(1)", "javascript%253Aalert(1)", "%6A%61%76%61%73%63%72%69%70%74:alert(1)",
    "&#106;avascript:alert(1)", "&#x6A;avascript:alert(1)", "&#0000106avascript:alert(1)", "javascript&colon;alert(1)",
    "java&#115;cript:alert(1)", "vbscript:msgbox(1)", "VBScript:msgbox(1)", "data:text/html,<script>alert(1)</script>",
    "data:text/html;base64,PHNjcmlwdD5hbGVydCgxKTwvc2NyaXB0Pg==", "DATA:text/html,x", "file:///etc/passwd", "foo:bar",
  ];
  for (const url of bad) {
    // The URL as a link's target, written with no spaces or parentheses as a link's URL is.
    const target = url.replace(/[\s()]/g, c => c === "(" || c === ")" ? "" : c);
    for (const s of [`[click](${target})`, `[click](${url.replace(/[()]/g, "")})`]) {
      const html = safeTags(md(s));
      assert.deepEqual(hrefs(html), [], `${JSON.stringify(s)} -> ${html}`);
    }
  }
});

test("http, https, mailto and relative links are links", () => {
  const cases = {
    "[a](https://example.com/x?y=1&z=2)": "https://example.com/x?y=1&amp;z=2",
    "[a](HTTP://example.com)": "HTTP://example.com",
    "[a](mailto:team@example.com)": "mailto:team@example.com",
    "[a](/conv/12)": "/conv/12",
    "[a](../runs#x)": "../runs#x",
    "[a](runs?at=12:30)": "runs?at=12:30",
    "see https://example.com/a_b.": "https://example.com/a_b",
    "(https://example.com/x)": "https://example.com/x",
  };
  for (const [s, href] of Object.entries(cases)) {
    const html = safeTags(md(s));
    assert.deepEqual(hrefs(html), [href], `${s} -> ${html}`);
    assert.match(html, /target="_blank" rel="noopener noreferrer"/);
  }
  assert.match(md("see https://example.com/a_b."), /<\/a>\.<\/p>/);
});

test("nesting 1000 deep neither overflows the stack nor hides text", () => {
  for (const s of [
    ">".repeat(1000) + " deep",
    Array.from({ length: 1000 }, (_, i) => " ".repeat(2 * i) + "- level " + i).join("\n"),
    Array.from({ length: 1000 }, (_, i) => "  ".repeat(i) + (i + 1) + ". n").join("\n"),
    Array.from({ length: 1000 }, (_, i) => "> ".repeat(i) + "- q" + i).join("\n"),
    "- ".repeat(1000) + "x",
    "[".repeat(1000) + "x" + "](https://e.com)".repeat(1000),
    "**".repeat(1000) + "x" + "*".repeat(1000),
  ]) {
    const t = Date.now(), html = safeTags(md(s));
    assert.ok(Date.now() - t < 2000, `took ${Date.now() - t}ms`);
    assert.ok((html.match(/<(ul|ol|blockquote)>/g) || []).length <= 1000);
  }
  const deep = md(Array.from({ length: 1000 }, (_, i) => " ".repeat(2 * i) + "- level " + i).join("\n"));
  assert.match(deep, /level 999/);
  const quotes = md(">".repeat(1000) + " deep");
  assert.equal((quotes.match(/<blockquote>/g) || []).length, 8); // MD_DEPTH; the rest is text
  assert.match(quotes, /&gt;&gt;.* deep/);
});

test("a 1 MB line renders in linear time", () => {
  const MB = 1 << 20;
  for (const [name, s] of Object.entries({
    letters: "a".repeat(MB),
    stars: "*".repeat(MB),
    underscores: "_".repeat(MB),
    "star words": "*a ".repeat(MB / 3),
    backticks: "`a".repeat(MB / 2),
    "backtick runs": Array.from({ length: 2000 }, (_, i) => "`".repeat(1 + (i % 40)) + "x").join("").padEnd(MB, "y"),
    brackets: "[".repeat(MB),
    "link openers": "[a](".repeat(MB / 4),
    "bracket text": "[a ".repeat(MB / 3),
    urls: "https://e.com/".repeat(MB / 14),
    pipes: "|".repeat(MB) + "\n|-|",
    "table row": "| a ".repeat(MB / 4) + "|\n" + "|-".repeat(MB / 4) + "|",
    heading: "# " + " ".repeat(MB) + "x",
    "heading hashes": "# a" + " #".repeat(MB / 2),
    rule: "- ".repeat(MB / 2) + "x",
    entities: "&#".repeat(MB / 2),
    "html": "<".repeat(MB),
    // Slack markup that never closes: each "<" must end the candidate before it.
    "unclosed mentions": "<@U1|".repeat(MB / 5),
    "unclosed channel labels": "<#C1|a ".repeat(MB / 7),
    "unclosed Slack links": "<https://e.com|".repeat(MB / 15),
    "unclosed Slack addresses": "<mailto:a".repeat(MB / 9),
  })) {
    const t = Date.now();
    safeTags(md(s));
    const ms = Date.now() - t;
    assert.ok(ms < 3000, `${name}: ${ms}ms`);
  }
  const href = mdHrefTime("javascript:" + "%25".repeat(MB / 3));
  assert.ok(href < 3000, `encoded href: ${href}ms`);
});

function mdHrefTime(url) {
  const t = Date.now();
  assert.equal(dashboard.mdHref(url), "");
  return Date.now() - t;
}

test("headings", () => {
  assert.equal(md("# One"), '<div class="md"><h1>One</h1></div>');
  assert.equal(md("### Three ###"), '<div class="md"><h3>Three</h3></div>');
  assert.equal(md("###### Six"), '<div class="md"><h6>Six</h6></div>');
  assert.equal(md("####### Seven"), '<div class="md"><p>####### Seven</p></div>');
  assert.equal(md("#tag"), '<div class="md"><p>#tag</p></div>');
  assert.equal(md("## C# and F#"), '<div class="md"><h2>C# and F#</h2></div>');
});

test("paragraphs keep their line breaks", () => {
  assert.equal(md("one\ntwo\n\nthree"), '<div class="md"><p>one<br>two</p><p>three</p></div>');
  assert.equal(md(""), '<div class="md"></div>');
  assert.equal(md(null), '<div class="md"></div>');
});

test("lists, nested and ordered", () => {
  assert.equal(md("- a\n- b\n  - c\n  - d\n- e"),
    '<div class="md"><ul><li>a</li><li>b<ul><li>c</li><li>d</li></ul></li><li>e</li></ul></div>');
  assert.equal(md("1. one\n2. two\n   1. sub"), '<div class="md"><ol><li>one</li><li>two<ol><li>sub</li></ol></li></ol></div>');
  assert.equal(md("3. three\n4. four"), '<div class="md"><ol start="3"><li>three</li><li>four</li></ol></div>');
  assert.equal(md("* star\n+ plus"), '<div class="md"><ul><li>star</li></ul><ul><li>plus</li></ul></div>');
  assert.equal(md("- a\n\n- b"), '<div class="md"><ul><li><p>a</p></li><li><p>b</p></li></ul></div>');
  assert.equal(md("intro:\n- a\n- b"), '<div class="md"><p>intro:</p><ul><li>a</li><li>b</li></ul></div>');
  assert.equal(md("- **bold** item\n- `code` item"),
    '<div class="md"><ul><li><strong>bold</strong> item</li><li><code>code</code> item</li></ul></div>');
  assert.equal(md("1. a\n\n   more\n2. b"), '<div class="md"><ol><li><p>a</p><p>more</p></li><li><p>b</p></li></ol></div>');
});

test("tables", () => {
  assert.equal(md("| Name | Count |\n|:-----|------:|\n| a | 1 |\n| b \\| c | 2 |"),
    '<div class="md"><div class="md-table"><table><thead><tr><th>Name</th><th class="r">Count</th></tr></thead>' +
    '<tbody><tr><td>a</td><td class="r">1</td></tr><tr><td>b | c</td><td class="r">2</td></tr></tbody></table></div></div>');
  assert.equal(md("a | b\n:-:|---\n1 | 2 | 3\n4"),
    '<div class="md"><div class="md-table"><table><thead><tr><th class="c">a</th><th>b</th></tr></thead>' +
    '<tbody><tr><td class="c">1</td><td>2</td></tr></tbody></table></div><p>4</p></div>');
  assert.equal(md("a | b\n---"), '<div class="md"><p>a | b</p><hr></div>'); // the delimiter row has too few cells
});

test("code", () => {
  assert.equal(md("```go\nfunc main() { x := `a` }\n```"), '<div class="md"><pre><code>func main() { x := `a` }</code></pre></div>');
  assert.equal(md("~~~\n# not a heading\n- not a list\n~~~"), '<div class="md"><pre><code># not a heading\n- not a list</code></pre></div>');
  assert.equal(md("```\nunclosed"), '<div class="md"><pre><code>unclosed</code></pre></div>');
  assert.equal(md("use `a **b** [c](https://e.com)` here"), '<div class="md"><p>use <code>a **b** [c](https://e.com)</code> here</p></div>');
  assert.equal(md("``a ` b``"), '<div class="md"><p><code>a ` b</code></p></div>');
  assert.equal(md("a ` b"), '<div class="md"><p>a ` b</p></div>');
});

test("emphasis, quotes and rules", () => {
  assert.equal(md("**bold** and *it* and _it_ and __bold__"),
    '<div class="md"><p><strong>bold</strong> and <em>it</em> and <em>it</em> and <strong>bold</strong></p></div>');
  assert.equal(md("snake_case_name and 2*3*4"), '<div class="md"><p>snake_case_name and 2*3*4</p></div>');
  assert.equal(md("> quoted\n> **line**\n\nafter"), '<div class="md"><blockquote><p>quoted<br><strong>line</strong></p></blockquote><p>after</p></div>');
  assert.equal(md("a\n\n---\n\n***\nb"), '<div class="md"><p>a</p><hr><hr><p>b</p></div>');
  assert.equal(md("[**docs**](https://e.com)"), '<div class="md"><p><a href="https://e.com" target="_blank" rel="noopener noreferrer"><strong>docs</strong></a></p></div>');
});

test("an answer with a heading, a list and a table", () => {
  const html = safeTags(md("## Deploy status\n\nThree services:\n\n- api: **green**\n- web: green\n  - canary at 10%\n\n| service | p50 | errors |\n|---|--:|--:|\n| api | 41 ms | 0 |\n| web | 88 ms | 2 |\n\nSee [the runbook](https://example.com/runbook)."));
  for (const tag of ["<h2>", "<ul>", "<table>", "<strong>", '<a href="https://example.com/runbook"']) assert.ok(html.includes(tag), tag);
});

// Found in review: inputs that are small but cost the page far more than their size.
test("a short message cannot make the page draw millions of table cells", () => {
  const wide = "|" + "a|".repeat(2000) + "\n|" + "-|".repeat(2000) + "\n" + "|\n".repeat(2000); // 12 KB
  let html = safeTags(md(wide));
  assert.ok(!html.includes("<table>"), "a 2000-column table is drawn as text");
  const sparse = "|" + "a|".repeat(64) + "\n|" + "-|".repeat(64) + "\n" + "|\n".repeat(5000); // 64 columns, 5000 empty rows
  html = safeTags(md(sparse));
  const cells = (html.match(/<t[hd][ >]/g) || []).length;
  assert.ok(cells <= 20000, `${cells} cells`);
  assert.match(html, /<table>/);
  assert.match(html, /<\/table><\/div>(<p>\|(<br>\|)*<\/p>)?<div class="md-rest">\|\n\|/, "the rows past the limit are text");
  const many = Array.from({ length: 400 }, () => "| a | b | c |\n|---|---|---|\n" + "| 1 | 2 | 3 |\n".repeat(30)).join("\n");
  html = safeTags(md(many));
  assert.ok((html.match(/<t[hd][ >]/g) || []).length <= 20000, "the limit is per message, not per table");
  assert.equal((md("| a | b |\n|---|---|\n| 1 | 2 |").match(/<td>/g) || []).length, 2);
});

test("blank lines in a list are read once", () => {
  for (const n of [20000, 100000]) {
    const t = Date.now(), html = md("- a\n" + "\n".repeat(n) + "  b");
    assert.ok(Date.now() - t < 1000, `${n} blank lines: ${Date.now() - t}ms`);
    assert.equal(html, '<div class="md"><ul><li><p>a</p><p>b</p></li></ul></div>');
  }
});

test("backtick runs of many lengths are read once", () => {
  // Every run length from 1 to 4000 once, none closed: each used to scan the rest of the line.
  const s = Array.from({ length: 4000 }, (_, i) => "`".repeat(i + 1) + "x").join("");
  const t = Date.now();
  safeTags(md(s));
  assert.ok(Date.now() - t < 1000, `${Date.now() - t}ms`);
});

test("a long code span or URL tail is trimmed in linear time", () => {
  for (const [name, s] of Object.entries({
    "code span with a leading space": "` " + "a ".repeat(40000) + "b`",
    "URL with a long punctuation run": "https://e.com/" + ".".repeat(40000) + "x",
    "URL ending in punctuation": "https://e.com/" + ".,;".repeat(40000),
  })) {
    const t = Date.now();
    safeTags(md(s));
    assert.ok(Date.now() - t < 500, `${name}: ${Date.now() - t}ms`);
  }
  assert.equal(md("` a `"), '<div class="md"><p><code>a</code></p></div>');
  assert.equal(md("`  `"), '<div class="md"><p><code>  </code></p></div>');
  assert.equal(md("` a`"), '<div class="md"><p><code> a</code></p></div>');
});

test("a code span can be a link's text or bold", () => {
  const a = '<a href="/docs/serve" target="_blank" rel="noopener noreferrer">';
  assert.equal(md("[`serve`](/docs/serve)"), `<div class="md"><p>${a}<code>serve</code></a></p></div>`);
  assert.equal(md("run [`tahoma serve`](/docs/serve) now"), `<div class="md"><p>run <a href="/docs/serve" target="_blank" rel="noopener noreferrer"><code>tahoma serve</code></a> now</p></div>`);
  assert.equal(md("**`x`**"), '<div class="md"><p><strong><code>x</code></strong></p></div>');
  // A span's inside is still taken as written, and a link cannot reach into it.
  assert.equal(md("`[a](https://e.com)`"), '<div class="md"><p><code>[a](https://e.com)</code></p></div>');
  assert.deepEqual(hrefs(md("[x](`javascript:alert(1)`)")), []);
  assert.deepEqual(hrefs(md("[x](java`x`script:alert(1))")), []);
  assert.deepEqual(hrefs(md("https://e.com/`<img onerror=1>`")), ["https://e.com/"]);
  // The source's own placeholder characters are not placeholders.
  for (const s of ["\uE0000\uE001", "`a` \uE0000\uE001", "[\uE0000\uE001](https://e.com)", "\uE000<script>\uE001"]) {
    const html = safeTags(md(s));
    assert.ok(!/[\uE000\uE001]/.test(html), html);
    assert.ok((html.match(/<code>/g) || []).length <= 1, html);
  }
});

// A message draws at most MD_ELEMENTS elements, whatever they are; the rest is shown as
// written. Found in review: a 1 MB prompt of short links drew 170,000 anchors.
test("a message draws a bounded number of elements, and the rest as text", () => {
  const LIMIT = 20000, MB = 1 << 20;
  const tags = html => (html.match(/<[a-z]/g) || []).length;
  for (const [name, unit] of Object.entries({
    links: "[a](/b) ",
    "bare URLs": "https://e.com ",
    "lines (line breaks)": "a\n",
    paragraphs: "a\n\n",
    "list items": "- a\n",
    "ordered items": "1. a\n",
    "nested items": "- a\n  - b\n",
    "loose items": "- a\n\n",
    headings: "# a\n",
    rules: "---\n",
    quotes: "> a\n\n",
    fences: "```\na\n```\n",
    "code spans": "`a` ",
    bold: "**a** ",
    italic: "*a* ",
    "bold links": "**[`a`](/b)** ",
    "one-column tables": "|a|\n|-|\n|b|\n\n",
  })) {
    const s = unit.repeat(Math.floor(MB / unit.length)), t = Date.now();
    const html = safeTags(md(s));
    assert.ok(Date.now() - t < 3000, `${name}: ${Date.now() - t}ms`);
    // + the outer div, the rest's, and a list's first item, which it always has
    assert.ok(tags(html) <= LIMIT + 3, `${name}: ${tags(html)} elements`);
    assert.ok(html.length < 4 * MB, `${name}: ${html.length} bytes of HTML`);
  }
  // The rest is shown, as written, after the elements that fit.
  const html = md("[a](/b)\n".repeat(30000) + "the end");
  assert.equal((html.match(/<a /g) || []).length, 2000); // MD_LINKS; then each line is text and a <br>
  assert.match(html, /<div class="md-rest">\[a\]\(\/b\)\n[^]*the end<\/div><\/div>$/);
  const plain = md("a\n".repeat(30000) + "the end");
  assert.equal((plain.match(/<br>/g) || []).length, 19999); // the <p>, then a <br> per line, to MD_ELEMENTS
  // An answer of ordinary size is untouched.
  const answer = "## Status\n\n" + "- **item** with [a link](https://e.com) and `code`\n".repeat(500);
  assert.ok(!md(answer).includes("md-rest"));
});

// Found in review: refused links spent nothing, so a message of them made the renderer judge
// every one. A message judges at most MD_LINKS candidates; the rest are shown as written.
// Each is timed against a megabyte of plain prose on the same machine, so a slow CI runner
// slows both alike; judging every refused link took four to five times as long as the prose.
test("a message judges a bounded number of candidate links", () => {
  const MB = 1 << 20;
  const time = unit => {
    const s = unit.repeat(Math.floor(MB / unit.length));
    safeTags(md(s));
    const t = performance.now();
    for (let k = 0; k < 10; k++) md(s); // ten events of a conversation page
    return performance.now() - t;
  };
  time("a b c d e f g\n"); // warm up
  const prose = time("a b c d e f g\n");
  for (const unit of ["[a](javascript:x) ", "[a](%6a%61vascript:x) ", "[a](&#106;avascript:x) ", "[a](j:x) [b](k:y)\n", "https://e.com/ "]) {
    const ms = time(unit);
    assert.ok(ms < 2 * prose + 50, `${JSON.stringify(unit)} x10: ${Math.round(ms)}ms, prose ${Math.round(prose)}ms`);
  }
  const html = md("[a](javascript:x) ".repeat(3000) + "[ok](https://e.com)");
  assert.deepEqual(hrefs(html), [], "past the limit, even a good link is shown as written");
  assert.match(html, /\[ok\]\(https:\/\/e\.com\)/);
  assert.equal(hrefs(md("[ok](https://e.com) ".repeat(1999))).length, 1999);
});

// Found in review: every run of backticks in a line was indexed before any budget applied, so
// a line of megabytes of them took hundreds of megabytes. A line indexes its first MD_RUNS
// runs; a backtick past them is shown as written.
test("a line indexes a bounded number of backtick runs", () => {
  const spans = n => (md(n).match(/<code>/g) || []).length;
  assert.equal(spans("`a` ".repeat(999) + "`b`"), 1000); // 2000 runs
  assert.equal(spans("`a` ".repeat(1000) + "`b`"), 1000, "the runs past MD_RUNS are text");
  assert.match(md("`a` ".repeat(1000) + "`b`"), /<\/code> `b`<\/p>/);
  const s = "` ".repeat(2e6), before = process.memoryUsage().heapUsed;
  safeTags(md(s));
  assert.ok(process.memoryUsage().heapUsed - before < 64 * (1 << 20), "a 4 MB line of backticks");
});

// Found in review: a table row was split into all its cells before the column limit applied,
// so a 4 MB row took tens of megabytes to draw one cell. A row is read only as far as the
// table's columns, and a header or delimiter row only to one past MD_COLUMNS.
test("a table row is split only as far as its table's columns", () => {
  const big = "|x".repeat(2e6) + "|";
  const row = "|a|\n|-|\n" + big, html = safeTags(md(row));
  assert.equal((html.match(/<td>/g) || []).length, 1);
  // Timed against 4 MB of plain prose on the same machine: splitting every cell took about
  // four times as long as the prose, and reading one cell takes a fraction of it.
  const time = s => { md(s); const t = performance.now(); for (let k = 0; k < 5; k++) md(s); return performance.now() - t };
  const prose = time("a b c d e f g ".repeat(3e5)), ms = time(row);
  assert.ok(ms < prose + 20, `a 4 MB body row x5: ${Math.round(ms)}ms, prose ${Math.round(prose)}ms`);
  // A 4 MB header or delimiter row is read to one past MD_COLUMNS, and is then no table.
  assert.ok(!md(big + "\n" + "|-".repeat(2e6) + "|\n|b|").includes("<table>"));
  assert.ok(!md("|a|\n" + "|-".repeat(2e6) + "|").includes("<table>"));
  assert.ok(md("|a|\n" + "|-".repeat(64) + "|").includes("<p>"), "64 aligns, 1 header: no table");
  assert.match(md("|a|b|\n|-|-|\n|x\\|y|z|w|"), /<td>x\|y<\/td><td>z<\/td><\/tr>/);
});

// Found in review: the conversation page draws every turn again on each update, and each
// message had a budget of its own, so ten short prompts of sparse table rows drew ~200,000
// elements. After mdPage, the messages until the next mdPage draw MD_PAGE between them.
test("a page of messages draws a bounded number of elements", () => {
  const table = "|" + "a|".repeat(64) + "\n|" + "-|".repeat(64) + "\n" + "|\n".repeat(400);
  const count = html => (html.match(/<[a-z]/g) || []).length;
  assert.ok(count(md(table)) > 19000, "one prompt alone draws its own MD_ELEMENTS");
  dashboard.mdPage();
  try {
    const pages = Array.from({ length: 10 }, () => safeTags(md(table)));
    const total = pages.reduce((n, h) => n + count(h), 0);
    assert.ok(total <= 50000 + 100, `ten prompts drew ${total} elements`);
    assert.match(pages[9], /^<div class="md"><div class="md-rest">\|a\|/, "past the budget, a message is text");
    dashboard.mdPage();
    assert.equal(count(md(table)) > 19000, true, "mdPage starts a fresh page");
  } finally {
    dashboard.mdPage(Infinity);
  }
});

// Found in review: a status line holds a model's words beside a link tahoma made (a
// confirmation, a sign-in). Read as markdown, those words could make a link of their own
// and turn the real one into code. mdPlain reads no markdown and links only tahoma's link.
test("a status line links only tahoma's own link", () => {
  const link = "https://tahoma.example/confirm/0f1e2d3c";
  const a = `<a href="${link}" target="_blank" rel="noopener noreferrer">${link}</a>`;
  for (const note of [
    "see [the diff](//evil.example/confirm/0123)\n~~~",
    "```\n",
    "[click here](https://evil.example/confirm/0123) to confirm",
    "https://evil.example/confirm/0123",
    "<a href=\"https://evil.example\">confirm</a>",
    "`unclosed code span",
    "> quote\n# heading\n| a |\n|---|",
    "**bold** _it_ " + "[x](/y) ".repeat(5000),
  ]) {
    const text = `Finch asks to change Finch: mode (${note}).\nConfirm it here (private, one use, 30 minutes): ${link}`;
    const html = safeTags(mdPlain(text, link));
    assert.deepEqual(hrefs(html), [link], html.slice(0, 300));
    assert.ok(html.endsWith(`${a}</div>`), html.slice(-300));
    assert.ok(!/<(code|pre|strong|em|h1|blockquote|table|br)/.test(html), html.slice(0, 300));
    assert.ok(html.includes(mdEscape(note).slice(0, 40)), "the note is shown as written");
  }
  assert.equal(mdPlain("a\nb <b>"), '<div class="md-plain">a\nb &lt;b&gt;</div>');
  assert.deepEqual(hrefs(mdPlain("go javascript:alert(1)", "javascript:alert(1)")), []);
  assert.deepEqual(hrefs(mdPlain("go /confirm/x", "/confirm/x")), []);
  assert.deepEqual(hrefs(mdPlain("Paste it here: https://h.example/setup/ab\nWhy: same https://h.example/setup/ab", "https://h.example/setup/ab")).length, 2);
  assert.deepEqual(hrefs(mdPlain("x", undefined)), []);
});

function mdEscape(s) {
  return s.replace(/[&<>"']/g, c => ({"&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"}[c]));
}

// probe runs fn and reports the work the markdown renderer did meanwhile, in units that do
// not depend on the machine: matches, the regular-expression matches it made (exec, and each
// match a global replace makes), and longest, the longest string a replace or repeat built.
function probe(fn) {
  const SP = String.prototype, RP = RegExp.prototype;
  const { replace, repeat } = SP, exec = RP.exec;
  let matches = 0, longest = 0;
  SP.replace = function (...a) { const r = replace.apply(this, a); longest = Math.max(longest, r.length); return r };
  SP.repeat = function (...a) { const r = repeat.apply(this, a); longest = Math.max(longest, r.length); return r };
  RP.exec = function (...a) { const r = exec.apply(this, a); if (r) matches++; return r };
  try {
    const html = fn();
    return { html, matches, longest };
  } finally {
    Object.assign(SP, { replace, repeat });
    RP.exec = exec;
  }
}

// A link's destination was decoded however long it was, so one 4 MB
// percent-encoded destination took hundreds of megabytes on every redraw. A destination past
// MD_HREF (8,192) characters is refused before it is read.
test("an overlong link destination is refused before it is decoded", () => {
  const link = n => `[a](https://e.com/${"%41".repeat(n)})`;
  assert.equal(hrefs(md(link(2700))).length, 1, "8,118 characters is a link");
  assert.deepEqual(hrefs(md(link(2800))), [], "8,418 characters is text");
  const big = probe(() => md(link(1.3e6)));
  assert.deepEqual(hrefs(big.html), []);
  assert.ok(big.matches < 100, `a 4 MB destination made ${big.matches} matches`);
});

// Once a message had drawn its MD_ELEMENTS, bold and italic still
// matched every marker in the rest of a line, only to leave each as written. Matching stops
// where the budget does, and the rest of the line is escaped and shown as written.
test("emphasis stops matching when the element budget is spent", () => {
  const { html, matches } = probe(() => md("x *a* " + "*a* ".repeat(1e6))); // x: not a rule to check
  const ems = (html.match(/<em>/g) || []).length;
  assert.ok(ems > 19000 && ems <= 20000, `${ems} <em>`);
  assert.ok(matches < 25000, `a line of a million *a* made ${matches} matches`);
  assert.match(html, / \*a\* \*a\*<\/p><\/div>$/, "the rest is shown as written");
  assert.equal(md("**a** _b_ __c__ *d*"), "<div class=\"md\"><p><strong>a</strong> <em>b</em> <strong>c</strong> <em>d</em></p></div>");
});

// A list item's indent was measured by expanding its tabs, four
// spaces each, so a line of a million tabs built strings four times its size. Tabs are
// counted, and an indent left over past MD_RUNS characters keeps its tabs.
test("a tab indent is counted, not expanded", () => {
  const T = "\t".repeat(1e6);
  for (const s of ["- a\n" + T + "b", "- a\n\n" + T + "b\n" + T + "c"]) {
    const { html, longest } = probe(() => md(s));
    assert.ok(longest <= s.length, `built a string of ${longest} for ${s.length} characters`);
    safeTags(html);
  }
  assert.equal(md("- a\n\tb\n\t- c"), "<div class=\"md\"><ul><li>a<br>b<ul><li>c</li></ul></li></ul></div>");
  assert.equal(md("- a\n  \t  b"), "<div class=\"md\"><ul><li>a<br>b</li></ul></div>");
});

// MD_HREF bounds one destination, but a message holds up to
// MD_LINKS of them and a page many messages, and refused ones spent nothing. A message reads
// at most MD_HREF_CHARS (262,144) characters of destinations, kept or refused, and a page
// after mdPage at most MD_PAGE_HREF_CHARS (1,048,576); past that, links show as written.
test("a message and a page read a bounded number of destination characters", () => {
  const link = `[a](https://e.com/${"%41".repeat(2690)}) `; // an 8,089-character destination
  const prompt = link.repeat(40); // 323,560 characters of destinations
  const one = probe(() => md(prompt));
  assert.equal(hrefs(one.html).length, 32, "a message reads 32 of them, 258,848 characters");
  dashboard.mdPage();
  try {
    const page = probe(() => Array.from({ length: 10 }, () => safeTags(md(prompt))));
    const kept = page.html.reduce((n, h) => n + hrefs(h).length, 0);
    assert.equal(kept, 129, "a page reads 32 + 32 + 32 + 32 + 1 of them, 1,043,481 characters");
    assert.ok(page.matches < 400000, `ten prompts made ${page.matches} matches`); // ~1.08M before
    assert.match(page.html[9], /^<div class="md"><p>\[a\]\(https:\/\/e\.com\/%41/, "the last prompt reads none");
  } finally {
    dashboard.mdPage(Infinity);
  }
  assert.equal(hrefs(md("[ok](https://e.com/a) ".repeat(1999))).length, 1999, "ordinary links are untouched");
});

test("Slack's links and mentions read as Slack shows them", () => {
  dashboard.mdSetNames({ U0EXAMPLE03: "Daniel Reyes", C0123ABCD: "#finance-close" });
  const html = safeTags(md("<@U0EXAMPLE03> details are in <https://github.com/o/r/issues/1#issuecomment-2|the #1 comment>, mail <mailto:eng@example.com|eng@example.com>, see <#C0123ABCD> and <#C999|ops>, <!here>, <@U999|ana> and <@U777>."));
  assert.match(html, /<span class="md-ment">@Daniel Reyes<\/span> details/);
  assert.match(html, /<a href="https:\/\/github.com\/o\/r\/issues\/1#issuecomment-2" target="_blank" rel="noopener noreferrer">the #1 comment<\/a>/);
  assert.match(html, /<a href="mailto:eng@example.com"[^>]*>eng@example.com<\/a>/);
  assert.match(html, /<span class="md-ment">#finance-close<\/span>/);
  assert.match(html, /<span class="md-ment">#ops<\/span>/);
  assert.match(html, /<span class="md-ment">@here<\/span>/);
  assert.match(html, /<span class="md-ment">@ana<\/span>/);
  assert.match(html, /<span class="md-ment">@U777<\/span>/);
  assert.doesNotMatch(html, /&lt;@|&lt;https|\|the/);
});

test("a name from the directory can't carry md's placeholders", () => {
  // md marks inline code with U+E000 and U+E001 while it reads spans; a name holding them must
  // not splice a code span into every mention of it.
  dashboard.mdSetNames({ U0BAD: "x\uE0000\uE001y" });
  const html = md("`" + "c".repeat(200) + "` " + "<@U0BAD> ".repeat(50));
  assert.ok(html.length < 10000, `${html.length} characters`);
  assert.match(html, /<span class="md-ment">@x\uFFFD0\uFFFDy<\/span>/);
});

test("Slack markup that could not be a link or mention shows as written", () => {
  for (const s of ["<javascript:alert(1)|x>", "<!DOCTYPE html>", "<@not a mention>", "<!-- x -->", "<#C1|<script>>"]) {
    const html = safeTags(md(s));
    assert.doesNotMatch(html, /href="javascript/i, s);
  }
  assert.match(md("<https://e.com|**bold** label>"), /<a [^>]*><strong>bold<\/strong> label<\/a>/);
  assert.match(md("`<@U0EXAMPLE03>`"), /<code>&lt;@U0EXAMPLE03&gt;<\/code>/);
});

function mulberry32(a) {
  return () => {
    a = (a + 0x6D2B79F5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function decodeUntilFixed(s) {
  let prev;
  do {
    prev = s;
    s = s.replace(/&amp;/gi, "&").replace(/&lt;/gi, "<").replace(/&gt;/gi, ">").replace(/&quot;/gi, '"').replace(/&#39;/g, "'")
      .replace(/&(colon|tab|newline);?/gi, (_, n) => ({ colon: ":", tab: "", newline: "" }[n.toLowerCase()]))
      .replace(/&#x([0-9a-f]+);?/gi, (_, h) => String.fromCodePoint(Math.min(parseInt(h, 16), 0x10ffff)))
      .replace(/&#([0-9]+);?/g, (_, d) => String.fromCodePoint(Math.min(parseInt(d, 10), 0x10ffff)))
      .replace(/%([0-9a-f]{2})/gi, (_, h) => String.fromCharCode(parseInt(h, 16)))
      .replace(/[\u0000-\u0020\u007f-\u009f]/g, "");
  } while (s !== prev);
  return s;
}

test("seeded adversarial soups keep safe tags, schemes, sentinels, and linear work", () => {
  const rawSeed = process.env.MD_FUZZ_SEED;
  const seed = (rawSeed && Number.isFinite(Number(rawSeed)) ? Number.parseInt(rawSeed, 10) : 0x5a6e0f1d) >>> 0;
  const rng = mulberry32(seed);
  dashboard.mdSetNames({ U0PROP: "Ada <script>\uE0000\uE001</script>", C0PROP: "#ops\uE000" });
  const toks = ["<", ">", "[", "](", "]", "(", ")", "`", "```", "*", "_", "|", "|-|", "# ", "> ", "- ", "1. ", "\n",
    "<script>alert(1)</script>", "<img src=x onerror=1>", "\uE000", "\uE001", "javascript:", "java&#115;cript:",
    "javascript%3A", "data:text/html,x", "vbscript:x", "file:///etc/passwd", "https://e.com/a?x=1", "/docs",
    "<@U0PROP>", "<#C0PROP>", "<https://e.com|ok>", "<javascript:alert(1)|x>", "\u0000", "\t", "word "];
  const soup = n => Array.from({ length: n }, () => toks[Math.floor(rng() * toks.length)]).join("");
  const safeLink = "https://tahoma.example/confirm/0f1e2d3c";

  for (let i = 0; i < 300; i++) {
    const s = soup(4 + Math.floor(rng() * 48));
    const html = safeTags(md(s));
    for (const h of hrefs(html)) assert.doesNotMatch(decodeUntilFixed(h), /^(javascript|vbscript|data|file):/i, h);
    if (!/[\uE000\uE001]/.test(s)) assert.ok(!/[\uE000\uE001]/.test(html), `seed=${seed} iter=${i} leaked sentinel`);
    else if (!html.includes('class="md-rest"')) assert.ok(!/[\uE000\uE001]/.test(html.replace(/<pre><code>[\s\S]*?<\/code><\/pre>/g, "")));
    assert.deepEqual(hrefs(safeTags(mdPlain(s, "javascript:alert(1)"))), []);
    for (const h of hrefs(safeTags(mdPlain(`${s}\n${safeLink}`, safeLink)))) assert.equal(h, safeLink);
  }

  let big = "";
  while (big.length < 32768) big += soup(16);
  const { html, matches, longest } = probe(() => safeTags(md(big)));
  assert.ok(matches <= 150000, `seed=${seed}: matches=${matches}`);
  assert.ok(longest <= 10 * big.length + 16384, `seed=${seed}: longest=${longest}`);
  if (!html.includes('class="md-rest"')) assert.ok(!/[\uE000\uE001]/.test(html.replace(/<pre><code>[\s\S]*?<\/code><\/pre>/g, "")));
});
