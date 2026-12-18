import { useEffect, useRef, useState } from "react";
import { errorMessage } from "./lib";
import { nav } from "./nav";
import type { XtermTerminal } from "./types";

// Load xterm on the first terminal visit. Integrity hashes pin the CDN files.
let xtermPromise: Promise<unknown[]> | null = null;
const loadXterm = () =>
  (xtermPromise ??= Promise.all(
    [
      "xterm@6.0.0/css/xterm.css sha384-n2n7twoohnW+d3myBKaUgl7DSiwidw6MkQy9oesGzkPpMjejKRR3XlnD+5yCdtBD",
      "xterm@6.0.0/lib/xterm.js sha384-f/1U6Z9wM4D71a5eRXEZnyOTMOvjqxr2XLwh+Go1OvIl3L3tOcvUrzudnhbECwl4",
      "addon-fit@0.11.0/lib/addon-fit.js sha384-txoiwu4RR2GD3qySbaj+BbzibkLbSJRcfqGYMu6z1EqHil4A2dyBiBW5dlacG6OR",
    ].map(
      (f) =>
        new Promise((ok, fail) => {
          const [path, integrity] = f.split(" ");
          const href = "https://cdn.jsdelivr.net/npm/@xterm/" + path;
          const tag = path.endsWith(".css")
            ? Object.assign(document.createElement("link"), { rel: "stylesheet", href })
            : Object.assign(document.createElement("script"), { src: href });
          Object.assign(tag, {
            integrity,
            crossOrigin: "anonymous",
            onload: ok,
            onerror: () => {
              xtermPromise = null;
              fail(new Error(`Couldn't load ${href}`));
            },
          });
          document.head.append(tag);
        })
    )
  ));

export default function Terminal({ base, name }: { base: string; name: string }) {
  const host = useRef<HTMLDivElement>(null);
  const [closed, setClosed] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    const container = host.current!;
    let disposed = false;
    let term: XtermTerminal | undefined;
    let socket: WebSocket | undefined;
    let resized: ResizeObserver | undefined;
    let idle = false;

    function resume() {
      if (!idle || document.hidden || disposed) return;
      idle = false;
      void nav();
    }

    async function connect() {
      const mono = getComputedStyle(document.documentElement).getPropertyValue("--mono");
      await Promise.all([loadXterm(), document.fonts.load("13px " + mono)]);
      if (disposed) return;
      if (!window.Terminal || !window.FitAddon) throw new Error("xterm failed to initialize");
      term = new window.Terminal({ fontFamily: mono, fontSize: 13, fontWeightBold: 600, cursorBlink: true });
      const fit = new window.FitAddon.FitAddon();
      term.loadAddon(fit);
      term.open(container);
      fit.fit();
      const ws = new WebSocket(
        `${location.origin.replace(/^http/, "ws")}${base}/terminal?cols=${term.cols}&rows=${term.rows}`
      );
      socket = ws;
      ws.binaryType = "arraybuffer";
      ws.onmessage = e => term?.write(new Uint8Array(e.data));
      ws.onclose = e => {
        // A normal close already printed its reason. Hide the cursor until a new shell opens.
        term?.write((e.code === 1000 ? "" : "\r\n\x1b[2mDisconnected.\x1b[0m") + "\x1b[?25l");
        setClosed(true);
        idle = e.reason === "idle";
      };
      function send(message: unknown) {
        if (ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify(message));
      }
      term.onData(input => idle ? resume() : send({ input }));
      term.onResize(({ cols, rows }) => send({ cols, rows }));
      resized = new ResizeObserver(() => fit.fit());
      resized.observe(container);
      document.addEventListener("visibilitychange", resume);
      term.focus();
    }

    void connect().catch(e => { if (!disposed) setError(errorMessage(e)); });
    return () => {
      disposed = true;
      document.removeEventListener("visibilitychange", resume);
      resized?.disconnect();
      if (socket) {
        socket.onmessage = socket.onclose = null;
        socket.close();
      }
      term?.dispose();
    };
  }, [base]);

  if (error) return <div className="empty">{error}</div>;
  return <>
    <div className="sub">A shell in {name}'s sandbox, as the user its turns run as, with none of its secrets in the environment. Leaving this tab ends the shell; opening one shows in Activity.</div>
    <div className="term" id="term" ref={host} />
    {closed && <button style={{ marginTop: 10 }} onClick={() => void nav()}>Open a new shell</button>}
  </>;
}
