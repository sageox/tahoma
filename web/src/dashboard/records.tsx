import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from "react";
import { api, errorMessage, labelRecords, loadVisible, toast } from "./lib";
import type { PagedResponse } from "./types";
import { plainName } from "./words";

export function Actor({ actor = "" }: { actor?: string }) {
  const name = plainName(actor);
  return name === actor ? name : <span title={actor}>{name}</span>;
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
          const result = await api<PagedResponse<T>>(url + "&" + cursorKey + "=" + encodeURIComponent(cursor), undefined, signal);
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
    if (page?.more) loadVisible();
  }, [page?.rows, page?.more]);
  return (
    <div id={id} ref={container}>
      {page && !page.rows.length && <div className="empty">{empty}</div>}
      {!!page?.rows.length && (
        <div className="table-scroll" role="region" aria-label={label} tabIndex={0}>
          <table><tbody>{children}</tbody></table>
        </div>
      )}
      {page?.more && <button className="more" disabled={page.busy} onClick={page.more}>Load more</button>}
    </div>
  );
}
