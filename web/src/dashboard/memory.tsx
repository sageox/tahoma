import { useEffect, useLayoutEffect, useState } from "react";
import { apiText, errorMessage, loadVisible } from "./lib";
import { usePages } from "./records";
import type { MemoryFile } from "./types";

export default function Memory({ id, base, path }: { id: string; base: string; path: string }) {
  const [open, setOpen] = useState(path);
  const [content, setContent] = useState("Select a file.");
  const [search, setSearch] = useState({ q: "", delay: 0 });
  const page = usePages<MemoryFile>(base + "/files?q=" + encodeURIComponent(search.q), search.delay, "after");

  useLayoutEffect(() => { if (page?.more) loadVisible(); }, [page?.more]);
  useEffect(() => {
    if (!open) return;
    const controller = new AbortController();
    const { signal } = controller;
    apiText(base + "/file?path=" + encodeURIComponent(open), signal)
      .then(text => { if (!signal.aborted) setContent(text); })
      .catch(e => { if (!signal.aborted) setContent(errorMessage(e)); });
    return () => controller.abort();
  }, [base, open]);

  return <>
    <div className="split"><div>
      <div className="filters">
        <input id="fq" placeholder="Filter by path…" value={search.q}
          onChange={e => setSearch({ q: e.target.value, delay: 250 })} />
      </div>
      <div className="files" id="files">
        {page && !page.rows.length && <div className="sub" style={{ padding: "6px 10px" }}>
          {search.q ? "No path matches." : <>No memory yet. Coworkers keep markdown notes in <code>$TAHOMA_HOME/memory</code>; they appear here after a turn.</>}
        </div>}
        {page?.rows.map(f =>
          <a key={f.Path} href={`/c/${id}/memory/${encodeURIComponent(f.Path)}`} data-path={f.Path}
            className={f.Path === open ? "on" : ""}
            onClick={e => {
              if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
              // Keep the existing filter, loaded pages and list position.
              e.preventDefault();
              history.pushState(null, "", e.currentTarget.href);
              setOpen(f.Path);
            }}>
            {f.Path} <span className="sub">{f.Size}B</span>
          </a>)}
        {page?.more && <button className="more" disabled={page.busy} onClick={page.more}>Load more</button>}
      </div>
    </div><div className="viewer" id="file">{content}</div></div>
    <div className="sub" style={{ marginTop: 8 }}>
      Copied from the coworker's <code>memory/</code> git repo after each turn, so it survives the sandbox.
    </div>
  </>;
}
