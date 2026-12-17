// D3 interaction network, lazy-loaded only on Analytics so other dashboard pages never download D3.
import * as d3 from "d3";
import { useEffect, useRef, useState } from "react";
import { state } from "./state";
import type { AnalyticsResponse, CoworkerSummary } from "./types";

type NodeKind = "agent" | "service";
type EdgeKind = "peer" | "call" | "shared";

interface NetNode extends d3.SimulationNodeDatum {
  kind: NodeKind;
  name: string;
  picture?: string;
  links: NetLink[];
}

interface NetLink extends d3.SimulationLinkDatum<NetNode> {
  kind: EdgeKind;
  source: NetNode;
  target: NetNode;
  n: number;
}

const num = (n?: number | null): string => (n || 0).toLocaleString();
const plural = (n: number, one: string, many: string): string =>
  num(n) + " " + (n === 1 ? one : many);

function graph(data: AnalyticsResponse, coworkers: CoworkerSummary[]) {
  const profiles = new Map(coworkers.map((c) => [c.ID, c]));
  const nodes = new Map<string, NetNode>();

  function node(kind: NodeKind, id: string): NetNode {
    const key = kind + "/" + id;
    let existing = nodes.get(key);
    if (!existing) {
      const profile = kind === "agent" ? profiles.get(id) : undefined;
      existing = { kind, name: profile?.Name || id, picture: profile?.Picture, links: [] };
      nodes.set(key, existing);
    }
    return existing;
  }

  const links: NetLink[] = [];
  function link(kind: EdgeKind, source: NetNode, target: NetNode, n: number): void {
    const edge: NetLink = { kind, source, target, n };
    links.push(edge);
    source.links.push(edge);
    if (source !== target) target.links.push(edge);
  }

  for (const r of data.pairs) link("peer", node("agent", r.asker), node("agent", r.asked), r.n);
  for (const r of data.services)
    link("call", node("agent", r.coworker), node("service", r.service), r.n);
  for (const r of data.usedTogether)
    link("shared", node("service", r.first), node("service", r.second), r.n);

  return { points: [...nodes.values()], links };
}

const kinds: Record<EdgeKind, string> = {
  call: "Service call",
  peer: "Coworker turn",
  shared: "Used together",
};
const count = (e: NetLink) =>
  e.kind === "call" ? plural(e.n, "call", "calls") : plural(e.n, "turn", "turns");

interface Controls {
  zoom: (scale: number) => void;
  fit: () => void;
}

export default function Network({ data }: { data: AnalyticsResponse }) {
  const [{ points, links }] = useState(() => graph(data, state.coworkers));
  const [node, setNode] = useState<NetNode | null>();
  const canvas = useRef<SVGSVGElement>(null);
  const controls = useRef<Controls | null>(null);
  useEffect(() => {
    const svg = canvas.current;
    if (!svg) return;
    const controller = new AbortController();
    void drawNetwork(svg, points, links, controller.signal, setNode).then(c => {
      if (c && !controller.signal.aborted) controls.current = c;
    });
    return () => {
      controller.abort();
      controls.current = null;
      // Escape can close the map before D3 gets the mouseup that ends a pan or drag.
      const view = d3.select(window);
      if (view.on("mousemove.drag mousemove.zoom")) {
        view.on("mousemove.drag mouseup.drag mousemove.zoom mouseup.zoom", null);
        d3.dragEnable(window);
      }
      d3.select(svg).on(".zoom", null).on("click", null);
      svg.replaceChildren();
    };
  }, [points, links]);

  if (!links.length) return <div className="empty">No recorded interactions in this window.</div>;
  const agents = points.filter(n => n.kind === "agent").length;
  return <>
    <div className="map-head">
      <span>{plural(agents, "coworker", "coworkers")} · {plural(points.length - agents, "service", "services")}</span>
      <div className="map-key">{Object.entries(kinds).map(([k, v]) =>
        <span key={k}><i className={"map-" + k} />{v}</span>
      )}</div>
    </div>
    <div className="map-stage">
      <svg ref={canvas} className="map-canvas" aria-label="Interaction network. Focus a node to explore its connections." />
      <div className="map-controls">
        <button aria-label="Zoom out" onClick={() => controls.current?.zoom(1 / 1.35)}>−</button>
        <button aria-label="Zoom in" onClick={() => controls.current?.zoom(1.35)}>+</button>
        <button onClick={() => controls.current?.fit()}>Fit</button>
      </div>
    </div>
    <div className="map-readout" aria-live="polite">
      {node === undefined ? "Arranging the network…" : !node
        ? "Hover or tap a node to explore. Drag to rearrange, scroll or pinch to zoom."
        : <>
          <strong>{node.name}</strong>
          {node.links.map((e, i) => {
            const other = e.source === node ? e.target : e.source;
            const verb = e.kind === "shared" ? "Used with"
              : e.kind === "peer" ? (e.source === node ? "Asked" : "Asked by")
              : e.source === node ? "Called" : "Called by";
            return <span key={i}>{verb} {other.name} · {count(e)}</span>;
          })}
        </>}
    </div>
    <details><summary>All {plural(links.length, "relationship", "relationships")}</summary>
      <table><thead><tr><th>From</th><th>To</th><th>Relationship</th><th>Activity</th></tr></thead><tbody>
        {links.map((e, i) => <tr key={i}>
          <td>{e.source.name}</td><td>{e.target.name}</td><td>{kinds[e.kind]}</td><td>{count(e)}</td>
        </tr>)}
      </tbody></table>
    </details>
  </>;
}

// D3 owns only the SVG contents. The layout yields between batches of ticks
// so closing the dialog can stop it even on a large graph.
async function drawNetwork(
  svgNode: SVGSVGElement,
  points: NetNode[],
  links: NetLink[],
  signal: AbortSignal,
  readout: (n: NetNode | null) => void
): Promise<Controls | undefined> {
  const svg = d3.select<SVGSVGElement, unknown>(svgNode);
  const layer = svg.append("g");
  const width = svgNode.clientWidth || 600;
  const height = svgNode.clientHeight || 400;

  const zoom = d3
    .zoom<SVGSVGElement, unknown>()
    .on("zoom", (e: d3.D3ZoomEvent<SVGSVGElement, unknown>) =>
      layer.attr("transform", e.transform.toString())
    );
  svg.call(zoom).on("dblclick.zoom", null);

  const max = d3.max(links, (e) => e.n) || 1;
  const defs = svg.append("defs");
  for (const kind of ["peer", "call"] as const) {
    defs
      .append("marker")
      .attr("id", "map-arrow-" + kind)
      .attr("viewBox", "0 0 10 10")
      .attr("refX", 9)
      .attr("refY", 5)
      .attr("markerWidth", 8)
      .attr("markerHeight", 8)
      .attr("markerUnits", "userSpaceOnUse")
      .attr("orient", "auto")
      .append("path")
      .attr("class", "map-arrow map-" + kind)
      .attr("d", "M0,0 L10,5 L0,10 Z");
  }

  const paths = layer
    .append("g")
    .selectAll<SVGPathElement, NetLink>("path")
    .data(links)
    .join("path")
    .attr("class", (e) => "map-edge map-" + e.kind)
    .attr("stroke-width", (e) => 1.2 + 3 * Math.sqrt(e.n / max))
    .attr("marker-end", (e) => (e.kind === "shared" ? null : `url(#map-arrow-${e.kind})`));

  const group = layer
    .selectAll<SVGGElement, NetNode>("g.map-node")
    .data(points)
    .join("g")
    .attr("class", (n) => "map-node " + n.kind)
    .attr("tabindex", 0)
    .attr("role", "button")
    .attr("aria-label", (n) => n.name + ", " + plural(n.links.length, "relationship", "relationships"));

  group
    .filter((n) => n.kind === "agent")
    .append("circle")
    .attr("r", 25);
  group
    .filter((n) => n.kind === "service")
    .append("rect")
    .attr("x", -19)
    .attr("y", -19)
    .attr("width", 38)
    .attr("height", 38)
    .attr("rx", 9)
    .attr("transform", "rotate(45)");
  group
    .append("text")
    .attr("class", "map-initial")
    .attr("dy", ".35em")
    .text((n) => Array.from(n.name)[0]?.toUpperCase() || "");
  // HTML images preserve the same no-referrer policy as the sidebar. The initial
  // beneath stays visible for a missing or expired profile picture.
  group
    .filter((n) => Boolean(n.picture))
    .append("foreignObject")
    .attr("x", -21)
    .attr("y", -21)
    .attr("width", 42)
    .attr("height", 42)
    .append("xhtml:img")
    .attr("alt", "")
    .attr("referrerpolicy", "no-referrer")
    .on("error", function () {
      (this as HTMLElement).remove();
    })
    .attr("src", (n) => n.picture || "");
  group
    .append("text")
    .attr("class", "map-label")
    .attr("y", 43)
    .text((n) => (n.name.length > 22 ? n.name.slice(0, 20) + "…" : n.name));

  // Settle once so the map holds still while someone is reading it. Dragging a
  // node then moves just that node and the ends of its incident links.
  const sim = d3
    .forceSimulation<NetNode>(points)
    .force("links", d3.forceLink<NetNode, NetLink>(links).distance(133).strength(0.32))
    .force("charge", d3.forceManyBody().strength(-410))
    .force("x", d3.forceX().strength(0.045))
    .force("y", d3.forceY().strength(0.075))
    .force("space", d3.forceCollide(50))
    .stop();

  let frame = performance.now();
  for (let i = 0; i < 150; i++) {
    sim.tick();
    if (performance.now() - frame > 12) {
      await new Promise((resolve) => setTimeout(resolve, 0));
      if (signal.aborted) return;
      frame = performance.now();
    }
  }

  // Give wider screens room between portraits while retaining the force layout's clusters.
  const [left = 0, right = 0] = d3.extent(points, (n) => n.x ?? 0);
  const [top = 0, bottom = 0] = d3.extent(points, (n) => n.y ?? 0);
  const spread = Math.min(2, Math.max(1, ((width / height) * (bottom - top)) / (right - left || 1)));
  for (const n of points) n.x = (n.x ?? 0) * spread;

  function draw(): void {
    group.attr("transform", (n) => `translate(${n.x ?? 0},${n.y ?? 0})`);
    paths.attr("d", ({ source: a, target: b, kind }) => {
      const ax = a.x ?? 0;
      const ay = a.y ?? 0;
      const bx = b.x ?? 0;
      const by = b.y ?? 0;
      if (a === b) return `M${ax - 19},${ay - 17} c-39,-58 77,-58 39,0`;
      const dx = bx - ax;
      const dy = by - ay;
      const len = Math.hypot(dx, dy) || 1;
      const bend = kind === "peer" ? 0.17 : 0;
      const cx = (ax + bx) / 2 - dy * bend;
      const cy = (ay + by) / 2 + dx * bend;
      const end = Math.hypot(bx - cx, by - cy) || 1;
      return `M${ax + (dx / len) * 25},${ay + (dy / len) * 25} Q${cx},${cy} ${bx - ((bx - cx) / end) * 27},${by - ((by - cy) / end) * 27}`;
    });
  }

  function fit(): void {
    const w = svgNode.clientWidth || width;
    const h = svgNode.clientHeight || height;
    svg.attr("viewBox", `0 0 ${w} ${h}`);
    const b = layer.node()!.getBBox();
    const k = Math.min(1.45, (w - 32) / (b.width + 20), (h - 84) / (b.height + 20));
    svg.call(
      zoom.transform,
      d3.zoomIdentity.translate(w / 2, h / 2 - 18).scale(k).translate(-b.x - b.width / 2, -b.y - b.height / 2)
    );
    zoom.scaleExtent([Math.min(k / 2, 0.2), 5]);
  }

  draw();
  fit();
  group.call(
    d3
      .drag<SVGGElement, NetNode>()
      .clickDistance(4)
      .on("drag", (e: d3.D3DragEvent<SVGGElement, NetNode, NetNode>, n) => {
        n.x = e.x;
        n.y = e.y;
        draw();
      })
  );

  let pinned: NetNode | null = null;
  function inspect(n: NetNode | null): void {
    const near = new Set<NetNode | null>([n]);
    for (const e of n?.links || []) {
      near.add(e.source);
      near.add(e.target);
    }
    group.classed("dim", (d) => !!n && !near.has(d)).classed("active", (d) => d === n);
    paths
      .classed("dim", (e) => !!n && n !== e.source && n !== e.target)
      .classed("active", (e) => !!n && (n === e.source || n === e.target));
    if (!signal.aborted) readout(n);
  }

  function pin(n: NetNode): void {
    pinned = pinned === n ? null : n;
    inspect(pinned);
  }

  group
    .on("pointerenter focus", (_e, n) => inspect(n))
    .on("pointerleave blur", () => inspect(pinned))
    .on("click", (e: MouseEvent, n) => {
      e.stopPropagation();
      pin(n);
    })
    .on("keydown", (e: KeyboardEvent, n) => {
      if (e.key === "Enter" || e.key === " ") {
        e.preventDefault();
        pin(n);
      }
      if (e.key === "Escape") {
        pinned = null;
        inspect(null);
      }
    });
  svg.on("click", () => {
    pinned = null;
    inspect(null);
  });
  inspect(null);
  return { fit, zoom: scale => svg.call(zoom.scaleBy, scale) };
}
