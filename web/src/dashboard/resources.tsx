import { Fragment, useEffect, useState } from "react";
import { ago, api } from "./lib";
import { state } from "./state";
import type { ResourceHistoryResponse, ResourceSample, ResourceStats } from "./types";
import { Icon } from "./ui";

interface ResourceMetric {
  name: string;
  icon: string;
  read: (s: ResourceStats) => number;
  unit: string;
  format: (v: number) => string;
  capacity?: string;
  total?: number;
  limit?: number;
}

function resourceMetrics(s: ResourceStats): ResourceMetric[] {
  const GiB = 2 ** 30;
  const decimals = (v: number) => v.toFixed(1);
  return [
    {
      name: "Disk space",
      icon: "hard-drive",
      read: (st) => st.disk_free / GiB,
      unit: "GiB free",
      format: decimals,
      capacity: (s.disk_total / GiB).toFixed(1) + " GiB total",
      total: s.disk_total / GiB,
      limit: 2,
    },
    {
      name: "Memory",
      icon: "memory-stick",
      read: (st) => st.memory_free / GiB,
      unit: "GiB available",
      format: decimals,
      capacity: (s.memory_total / GiB).toFixed(1) + " GiB total",
      total: s.memory_total / GiB,
      limit: s.memory_total / GiB / 10,
    },
    {
      name: "Inodes",
      icon: "files",
      read: (st) => (st.inodes_total > 0 ? (100 * st.inodes_free) / st.inodes_total : NaN),
      unit: "% free",
      format: decimals,
      capacity: s.inodes_total > 0 ? s.inodes_total.toLocaleString() + " total" : "",
      total: 100,
      limit: 10,
    },
    {
      name: "Worktrees",
      icon: "git-branch",
      read: (st) => st.worktrees,
      unit: "checkouts",
      format: String,
    },
  ];
}

function resourceChart(history: ResourceSample[], end: number, metric: ResourceMetric) {
  const segments: Array<Array<{ x: number; value: number }>> = [];
  let previous: ResourceSample | null = null;
  for (const sample of history) {
    const value = metric.read(sample.stats);
    if (!Number.isFinite(value)) {
      previous = null;
      continue;
    }
    if (!previous || sample.at - previous.at > 110 || sample.sandbox !== previous.sandbox)
      segments.push([]);
    segments[segments.length - 1].push({ x: 1000 * (1 - (end - sample.at) / 86400), value });
    previous = sample;
  }
  const points = segments.flat();
  if (!points.length) return <div className="resource-gap">No measurements in the last 24 hours</div>;
  const min = points.reduce((n, p) => Math.min(n, p.value), Infinity);
  const max = points.reduce((n, p) => Math.max(n, p.value), -Infinity);
  const y = (v: number) => (min === max ? 24 : 44 - (40 * (v - min)) / (max - min));
  const range = min === max ? metric.format(min) : metric.format(min) + " – " + metric.format(max);
  return <div className="resource-plot">
    <svg viewBox="0 0 1000 48" preserveAspectRatio="none" role="img"
      aria-label={`${metric.name}, last 24 hours: ${range} ${metric.unit}. ${points.length} readings.`}>
      {segments.map((segment, i) => {
        const first = segment[0];
        const last = segment[segment.length - 1];
        if (segment.length === 1) return <circle key={i} cx={first.x.toFixed(2)} cy={y(first.value)} r="2.5" />;
        const line = segment.map(p => p.x.toFixed(2) + "," + y(p.value).toFixed(2)).join(" ");
        return <Fragment key={i}>
          <rect x={first.x.toFixed(2)} width={(last.x - first.x).toFixed(2)} height="48" />
          <polyline points={line} />
        </Fragment>;
      })}
    </svg>
    <div className="resource-scale"><span>{metric.format(max)}</span><span>{metric.format(min)}</span></div>
  </div>;
}

function Summary({ latest: sample, history, end }: ResourceHistoryResponse) {
  if (!sample) return <p className="resource-empty">Waiting for a reading from a turn or terminal.</p>;
  const s = sample.stats;
  // A sample taken before the probe counted kept checkouts puts them with the unchecked ones.
  const rest = Math.max(0, s.worktrees - s.busy - s.clean_idle - (s.kept || 0));
  const groups: Array<[string, number, string, string?]> = [
    ["busy", s.busy, "In use or queued"],
    ["idle", s.clean_idle, "Clean and idle"],
    ...(s.kept === undefined
      ? ([["other", rest, "Other"]] as Array<[string, number, string, string?]>)
      : ([
          [
            "kept",
            s.kept,
            "Unsaved work",
            "Changed or untracked files, commits no remote has, a git operation in progress, a lock, or not Tahoma's checkout",
          ],
          ["other", rest, "Not checked", "git failed or took too long, or the scan ran out of time"],
        ] as Array<[string, number, string, string?]>)),
  ];
  return <>
    <div className="resource-history-head">
      <div><b>Last 24 hours</b> <small className="resource-caption">Measured {ago(sample.at)}</small></div>
      <span><i />No measurements</span>
    </div>
    {resourceMetrics(s).map(m => {
      const value = m.read(s);
      const low = m.limit != null && value < m.limit;
      return <div key={m.name} className={"resource-metric" + (low ? " low" : "")}>
        <div>
          <div className="resource-label"><Icon name={m.icon} className={"resource-icon " + m.icon} />{m.name}
            {low && <span className="badge warn">Low</span>}
          </div>
          <div className="resource-value">{Number.isFinite(value) ? m.format(value) : "–"}<small>{m.unit}</small></div>
          {!!m.total && Number.isFinite(value) &&
            <div className="resource-meter" role="meter" aria-label={m.name}
              aria-valuemin={0} aria-valuemax={m.total} aria-valuenow={value} aria-valuetext={`${m.format(value)} ${m.unit}`}
              title={`Warning below ${m.format(m.limit ?? 0)} ${m.unit}`}>
              <i style={{ width: Math.min(100, (100 * value) / m.total) + "%" }} />
              <b style={{ left: Math.min(100, (100 * (m.limit ?? 0)) / m.total) + "%" }} />
            </div>}
          {m.capacity && <div className="resource-caption">{m.capacity}</div>}
        </div>
        {resourceChart(history, end, m)}
      </div>;
    })}
    <div className="resource-axis" aria-hidden="true"><span>24h ago</span><span>18h</span><span>12h</span><span>6h</span><span>Now</span></div>
    <div className="resource-worktrees">
      <div className="resource-label">Current worktrees<span className="resource-caption">
        Clean ones go when their scheduled turn ends, or when idle below 2 GiB free{s.partial ? " · Partial scan" : ""}
      </span></div>
      <div className="worktree-meter" aria-hidden="true">{groups.map(([key, count]) =>
        count > 0 && <i key={key} className={key} style={{ flex: count }} />)}</div>
      <div className="worktree-legend">{groups.map(([key, count, label, why]) =>
        <span key={key} title={why}><i className={key} /><b>{count}</b> {label}</span>)}</div>
    </div>
  </>;
}

export function Resources({ id, detail, moving }: { id: string; detail: boolean; moving: boolean }) {
  const [sample, setSample] = useState<ResourceSample | null>(null);
  const [data, setData] = useState<ResourceHistoryResponse | null>();

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    const url = "/api/coworkers/" + encodeURIComponent(id) + "/resources";
    let samples: ResourceSample[] = [];
    let lastRead = 0;
    let busy = false;
    async function refresh() {
      if (busy || state.leaving) return;
      busy = true;
      try {
        if (!detail) {
          const current = await api<ResourceSample | null>(url, undefined, signal);
          if (!signal.aborted) setSample(current);
          return;
        }
        // Re-read two minutes in case concurrent probes finished out of order.
        const since = lastRead - 120;
        const { latest, history, end } = await api<ResourceHistoryResponse>(
          url + "?history=24h&since=" + since, undefined, signal
        );
        if (signal.aborted) return;
        samples = samples.filter(p => p.at >= end - 86400 && p.at < since).concat(history);
        lastRead = end;
        setData({ latest, history: samples, end });
      } catch {
        if (detail && !signal.aborted) setData(null);
      } finally {
        busy = false;
      }
    }
    void refresh();
    const timer = moving ? undefined : setInterval(() => { if (!document.hidden) void refresh(); }, 30000);
    return () => {
      clearInterval(timer);
      controller.abort();
    };
  }, [id, detail, moving]);

  if (detail) return <section id="resources" aria-label="Sandbox resources">
    {data ? <Summary {...data} /> : <p className="resource-empty">
      {data === null ? "Resource readings are unavailable." : "Loading readings…"}
    </p>}
  </section>;

  const low = sample && resourceMetrics(sample.stats).filter(m => m.limit != null && m.read(sample.stats) < m.limit);
  return <div id="resource-warning" role="status">
    {sample && !!low?.length && <p className="resource-alert">
      <Icon name="triangle-alert" />
      <strong>{low.map(m => "Low " + m.name.toLowerCase() + " · " + m.format(m.read(sample.stats)) + " " + m.unit).join(" / ")}</strong>
      <span>Measured {ago(sample.at)}</span><a href={`/c/${id}/ops/resources`}>View resources →</a>
    </p>}
  </div>;
}
