import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { api, errorMessage, labelRecords, toast } from "./lib";
import type { PagedResponse } from "./types";

export function Pager({ label, index, total, previous, next, busy }: {
  label: string; index: number; total?: number; previous: () => void; next?: () => void; busy?: boolean;
}) {
  if (index === 1 && !next) return null;
  return <div className="row pager" role="group" aria-label={label + " pages"}>
    <button type="button" disabled={busy || index === 1} onClick={previous}>Previous</button>
    <span className="sub" role="status">Page {index}{total && ` of ${total}`}</span>
    <button type="button" disabled={busy || !next} onClick={next}>Next</button>
  </div>;
}

// For lists we already have in full, filter before paging. A refresh or
// deletion can remove the last page while someone is reading it.
export function listPage<T>(items: T[], requested: number, size = 10) {
  const perPage = Math.max(1, Math.floor(size));
  const total = Math.max(1, Math.ceil(items.length / perPage));
  const index = Math.max(1, Math.min(requested, total));
  return { index, total, rows: items.slice((index - 1) * perPage, index * perPage) };
}

export function usePagination<T>(items: T[], label: string, filter = "", size = 10) {
  const [page, setPage] = useState({ index: 1, filter });
  const { index, total, rows } = listPage(items, page.filter === filter ? page.index : 1, size);
  if (index !== page.index || filter !== page.filter) setPage({ index, filter });
  const controls = <Pager label={label} index={index} total={total}
    previous={() => setPage({ index: index - 1, filter })}
    next={index < total ? () => setPage({ index: index + 1, filter }) : undefined} />;
  return { rows, controls, index };
}

// Each filter owns its cursor and requests. A refresh rereads the same number
// of pages from the top so that newly inserted rows don't leave gaps.
export function usePages<T>(url: string, delay = 0, cursorKey = "before") {
  const [page, setPage] = useState<{ rows: T[]; busy?: boolean; more?: () => void; refresh: () => Promise<void> }>();
  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    let rows: T[] = [];
    let next = "";
    let pages = 0;
    let busy = false;

    const disableMore = () => setPage(p => p?.more && !p.busy ? { ...p, busy: true } : p);

    async function load(refresh = false) {
      if (busy || signal.aborted) return;
      busy = true;
      disableMore();
      const batch: T[] = [];
      let cursor = refresh ? "" : next;
      let count = 0;
      try {
        do {
          const result = await api<PagedResponse<T>>(url + (url.includes("?") ? "&" : "?") + cursorKey + "=" + encodeURIComponent(cursor), undefined, signal);
          if (signal.aborted) return;
          batch.push(...(result.rows || []));
          cursor = result.next;
          count++;
        } while (refresh && count < pages && cursor);
        rows = refresh ? batch : rows.concat(batch);
        next = cursor;
        pages = refresh ? count : pages + 1;
        setPage({ rows, more: next ? () => load() : undefined, refresh: () => load(true) });
      } catch (e) {
        if (!signal.aborted) {
          if (!pages) setPage(undefined);
          else setPage(p => p?.busy ? { ...p, busy: false } : p);
          if (!refresh) toast(errorMessage(e));
        }
      } finally {
        busy = false;
      }
    }

    disableMore();
    const timer = setTimeout(() => void load(), delay);
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [url, delay, cursorKey]);
  return page;
}

// Reading to the end of the list also loads the next page. Recheck after
// each successful append, but let the reader retry a failed page manually.
export function LoadMore({ page }: { page?: { busy?: boolean; more?: () => void } }) {
  const ref = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    const button = ref.current;
    if (!button) return;
    function loadVisible() {
      if (button && button.getBoundingClientRect().top < innerHeight) button.click();
    }
    loadVisible();
    addEventListener("scroll", loadVisible, { passive: true });
    return () => removeEventListener("scroll", loadVisible);
  }, [page?.more]);
  return page?.more && <button ref={ref} className="more" disabled={page.busy} onClick={page.more}>Load more</button>;
}

export function Records({ id, label, empty, page, children }: {
  id: string;
  label: string;
  empty: string;
  page?: { rows: unknown[]; busy?: boolean; more?: () => void };
  children: ReactNode;
}) {
  const container = useRef<HTMLDivElement>(null);
  useLayoutEffect(() => {
    labelRecords(container.current!);
  }, [page?.rows]);
  return (
    <div id={id} ref={container}>
      {page && !page.rows.length && <div className="empty">{empty}</div>}
      {!!page?.rows.length && (
        <div className="table-scroll" role="region" aria-label={label} tabIndex={0}>
          <table><tbody>{children}</tbody></table>
        </div>
      )}
      <LoadMore page={page} />
    </div>
  );
}
