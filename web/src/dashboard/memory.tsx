import { useEffect, useState } from "react";
import { apiText, clock, errorMessage, num, plural, useGet } from "./lib";
import { LoadMore, usePages } from "./records";
import type { MemoryFile, MemoryStorage } from "./types";

export default function Memory({ id, base, path }: { id: string; base: string; path: string }) {
  const [selection, setSelection] = useState({ path });
  const [content, setContent] = useState("Select a file.");
  const [search, setSearch] = useState({ q: "", delay: 0 });
  const [retry, setRetry] = useState(0);
  const { data: storage, error } = useGet<MemoryStorage>(base + "/memory-storage", retry);
  const estimated = storage ? storage.payload_bytes + storage.estimated_tar_overhead : 0;
  const page = usePages<MemoryFile>(base + "/files?q=" + encodeURIComponent(search.q), search.delay, "after");
  const empty = storage?.file_count === 0 && !selection.path && !search.q && page?.rows.length === 0;

  useEffect(() => {
    if (!selection.path) return;
    const controller = new AbortController();
    const { signal } = controller;
    apiText(base + "/file?path=" + encodeURIComponent(selection.path), signal)
      .then(text => { if (!signal.aborted) setContent(text); })
      .catch(e => { if (!signal.aborted) setContent(errorMessage(e)); });
    return () => controller.abort();
  }, [base, selection]);

  const fileLink = (f: MemoryFile) =>
    <a key={f.Path} href={`/c/${id}/memory/${encodeURIComponent(f.Path)}`} data-path={f.Path}
      className={f.Path === selection.path ? "on" : ""}
      onClick={e => {
        if (e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
        // Keep the existing filter, loaded pages and list position.
        e.preventDefault();
        // Re-selecting the same file retries the read without duplicating history.
        if (f.Path !== selection.path) history.pushState(null, "", e.currentTarget.href);
        setSelection({ path: f.Path });
      }}>
      <span>{f.Path}</span> <span className="sub">{num(f.Size)}&nbsp;B</span>
    </a>;

  return <>
    {storage?.over_limit && <div className="tile notice" role="alert">
      <b>Backup skipped. Memory exceeded the {num(storage.limit_bytes)}-byte limit.</b> The last saved copy may be stale.
      {" "}Move logs and build artifacts out of the live <code>memory/</code> folder. Keep important notes safe. Tahoma retries after the next turn.
    </div>}
    {error && <div className="tile notice" style={{ marginBottom: 14 }}>
      Saved memory usage unavailable. {error} <button onClick={() => setRetry(n => n + 1)}>Retry</button>
    </div>}
    {storage && <div className="tile row memory-storage">
      {storage.file_count ? <>
        <div>
          <b>Last saved copy</b>{storage.saved_at > 0 && <> · {clock(storage.saved_at)}</>} · {plural(storage.file_count, "file", "files")}
          <div>Estimated tar size <b>{num(estimated)}</b> of {num(storage.limit_bytes)} bytes{" "}
            {estimated > storage.limit_bytes && <span className="badge warn">Above limit</span>}
          </div>
          <progress aria-label="Estimated backup size" value={estimated} max={storage.limit_bytes} />
          <div className="sub">{num(storage.payload_bytes)} B payload + {num(storage.estimated_tar_overhead)} B estimated tar overhead</div>
        </div>
        <div className="largest">
          <b>Largest saved files</b>
          {storage.largest.map(fileLink)}
        </div>
        <div className="k">Live memory may differ. The estimate includes 512-byte headers for files and parent folders, plus block padding. Actual backups can be larger.</div>
      </> : <div>
        <b>No saved files</b> · {num(storage.limit_bytes)}-byte backup limit
        <div className="sub">The last backup was empty or no backup has succeeded yet. The live <code>memory/</code> folder may contain files.</div>
      </div>}
    </div>}
    {!empty && <div className="split"><div>
      <div className="filters">
        <input id="fq" placeholder="Filter by path…" value={search.q}
          onChange={e => setSearch({ q: e.target.value, delay: 250 })} />
      </div>
      <div className="files" id="files">
        {page && !page.rows.length && <div className="sub" style={{ padding: "6px 10px" }}>
          {search.q ? "No path matches." : "No saved files."}
        </div>}
        {page?.rows.map(fileLink)}
        <LoadMore page={page} />
      </div>
    </div><div className="viewer" id="file">{content || <span className="sub">Empty file.</span>}</div></div>}
  </>;
}
