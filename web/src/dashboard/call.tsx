// A voice call with a coworker (voice.go). The microphone and the voice go between this
// browser and OpenAI over WebRTC; Tahoma creates the session and runs its tools.

import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { api, dur, errorMessage } from "./lib";
import { state } from "./state";
import type { VoiceAnswer, VoiceTurn } from "./types";
import { Icon } from "./ui";

interface CaptionLine {
  who: string;
  text: string;
  at: number;
}

// The call lives alongside the navigation so opening a conversation keeps
// the microphone, captions and current work together until hangup.
export function CallPanel({ id, name, ended, close }: {
  id: string;
  name: string;
  ended: () => void;
  close: () => void;
}) {
  const [status, setStatus] = useState("Calling " + name + "…");
  const [failure, setFailure] = useState<{ reason?: string }>();
  const [finished, setFinished] = useState(false);
  const [muted, setMuted] = useState(false);
  const [elapsed, setElapsed] = useState("");
  const [lines, setLines] = useState<CaptionLine[]>([]);
  const [turns, setTurns] = useState<VoiceTurn[]>([]);
  const captions = useRef<HTMLDivElement>(null);
  const mic = useRef<MediaStream | null>(null);
  const hangUp = useRef<() => void>(null);

  useLayoutEffect(() => {
    const box = captions.current!;
    box.scrollTop = box.scrollHeight;
  }, [lines]);

  useEffect(() => {
    const controller = new AbortController();
    const { signal } = controller;
    let pc: RTCPeerConnection | undefined;
    let audio: HTMLAudioElement | undefined;
    let events: RTCDataChannel | undefined;
    let session: string | undefined;
    let timer: ReturnType<typeof setInterval>;
    let closing: ReturnType<typeof setTimeout>;
    let dismiss: ReturnType<typeof setTimeout>;
    let polling = false;

    function release() {
      controller.abort();
      clearInterval(timer);
      clearTimeout(closing);
      hangUp.current = null;
      mic.current?.getTracks().forEach(track => track.stop());
      mic.current = null;
      pc?.close();
      if (audio) audio.srcObject = null;
    }

    function finish(message: string, reason?: string) {
      if (signal.aborted) return;
      release();
      ended();
      setStatus(message);
      setTurns([]);
      if (message === "Call ended.") {
        setFinished(true);
        dismiss = setTimeout(close, 3000);
      } else {
        setFailure({ reason });
      }
    }

    function caption(who: string, text: string) {
      const at = Date.now();
      setLines(previous => {
        const last = previous.at(-1);
        if (last?.who === who && at - last.at < 2500)
          return [...previous.slice(0, -1), { who, text: last.text + text, at }];
        return [...previous.slice(-2), { who, text, at }];
      });
    }

    async function pollTurns() {
      if (polling || document.hidden || state.leaving || !session) return;
      polling = true;
      try {
        const result = await api<{ turns: VoiceTurn[] }>("/api/voice/" + encodeURIComponent(session), undefined, signal);
        if (!signal.aborted) setTurns(result.turns);
      } catch {
        // A failed poll leaves the last known turns in view.
      } finally {
        polling = false;
      }
    }

    function receive(e: MessageEvent) {
      if (signal.aborted) return;
      const ev = JSON.parse(e.data) as { type: string; delta?: string };
      if (ev.type === "session.started") {
        const since = Date.now();
        setStatus("On a call with " + name);
        clearInterval(timer);
        timer = setInterval(() => {
          setElapsed(new Date(Date.now() - since).toISOString().slice(14, 19));
          void pollTurns();
        }, 1000);
      } else if (ev.type === "session.input_transcript.delta" && ev.delta) {
        caption("You", ev.delta);
      } else if (ev.type === "session.output_transcript.delta" && ev.delta) {
        caption(name, ev.delta);
      } else if (ev.type === "session.closed") {
        finish("Call ended.");
      }
    }

    async function connect() {
      try {
        const peer = new RTCPeerConnection();
        pc = peer;
        const input = await navigator.mediaDevices.getUserMedia({ audio: true });
        if (signal.aborted) {
          input.getTracks().forEach(track => track.stop()); // hung up while the browser asked
          return;
        }
        mic.current = input;
        input.getTracks().forEach(track => peer.addTrack(track, input));
        audio = new Audio();
        audio.autoplay = true;
        peer.ontrack = e => {
          if (audio && !signal.aborted) audio.srcObject = e.streams[0] || new MediaStream([e.track]);
        };
        events = peer.createDataChannel("oai-events");
        events.onmessage = receive;
        peer.onconnectionstatechange = () => {
          if (peer.connectionState === "failed") finish("The call dropped.");
        };
        await peer.setLocalDescription(await peer.createOffer());
        if (signal.aborted) return;
        await gathered(peer, signal);
        if (signal.aborted) return;
        const r = await api<VoiceAnswer>("/api/voice", { sdp: peer.localDescription?.sdp, coworker: id }, signal);
        if (signal.aborted) return;
        session = r.id;
        await peer.setRemoteDescription({ type: "answer", sdp: r.sdp });
      } catch (e) {
        if (signal.aborted) return;
        if (e instanceof Error && e.name === "NotAllowedError")
          finish("Couldn't use the microphone", await micRefused());
        else finish("Couldn't start the call", errorMessage(e));
      }
    }

    hangUp.current = () => {
      if (events?.readyState !== "open") return finish("Call ended.");
      hangUp.current = null;
      setStatus("Hanging up…");
      closing = setTimeout(() => finish("Call ended."), 3000);
      events.send(JSON.stringify({ type: "session.close" }));
    };
    void connect();
    return () => {
      if (!signal.aborted) release();
      clearTimeout(dismiss);
    };
  }, [id, name, ended, close]);

  function mute() {
    if (!mic.current) return;
    mic.current.getAudioTracks().forEach(track => { track.enabled = muted; });
    setMuted(!muted);
  }

  return createPortal(<div className="call" id="call" role="region" aria-label="Call">
    <div className="row"><b className="grow" id="callstatus">{status}</b><span className="sub" id="calltime">{elapsed}</span></div>
    <div className="captions" id="captions" aria-live="polite" ref={captions}>
      {failure?.reason || lines.map((l, i) => <div key={i}><b>{l.who}:</b> {l.text.trim()}</div>)}
    </div>
    <div className="turns" id="callturns">
      {turns.map((t, i) => <a key={t.Conversation + "-" + i} href={"/conv/" + t.Conversation} title="Open the conversation">
        {t.State === "running" ? <span className="spin" aria-hidden="true" /> : <span className="dot queued" />}
        <span className="grow">{t.Name} · {t.Doing}</span><span className="sub">{dur(t.Since)}</span>
      </a>)}
    </div>
    <div className="row" id="callbuttons" hidden={finished}>
      {failure ? <button onClick={close}><Icon name="x" />Close</button> : <>
        <button id="callmute" onClick={mute}><Icon name={muted ? "mic" : "mic-off"} />{muted ? "Unmute" : "Mute"}</button>
        <button className="danger" onClick={() => hangUp.current?.()}><Icon name="phone-off" />Hang up</button>
      </>}
    </div>
  </div>, document.body);
}

// micRefused says how to let the browser use the microphone, which it refuses without asking
// once the site is blocked, or once the phone or computer denies the browser itself the
// microphone: iOS asks only once per app, so an iPhone or iPad is told where that switch is.
// A dismissed prompt is refused too.
async function micRefused(): Promise<string> {
  const ua = navigator.userAgent;
  // iPad Safari says it is a Mac; a Mac has no touch screen.
  if (/iPhone|iPad/.test(ua) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1)) {
    const app = /CriOS|Chrome\//.test(ua)
      ? "Chrome"
      : /FxiOS|Firefox\//.test(ua)
        ? "Firefox"
        : /EdgiOS|Edg\//.test(ua)
          ? "Edge"
          : "Safari";
    return `iOS asks only once whether ${app} may use the microphone. Turn it on in Settings → ${app} → Microphone (if it's on, allow it for this site in ${app}), then reload and press Call again.`;
  }
  const where = /Android/.test(ua) ? "the phone's settings" : "the computer's privacy settings";
  const permState = await navigator.permissions
    ?.query({ name: "microphone" as PermissionName })
    .then(
      (p) => p.state,
      () => ""
    );
  if (permState === "denied")
    return `The microphone is blocked for ${location.host}. Allow it in the browser's settings for this site, then press Call again.`;
  if (permState === "granted")
    return `This site may use the microphone, but the browser isn't allowed to. Turn it on for this browser in ${where}, then reload and press Call again.`;
  return `Press Call again and allow the microphone. If the browser doesn't ask, allow it for ${location.host} in the browser's settings, and for the browser in ${where}.`;
}

// gathered waits for the browser's network addresses, which the offer carries.
function gathered(pc: RTCPeerConnection, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    const timeout = setTimeout(() => reject(new Error("Couldn't find a network path for the call.")), 10000);
    function check() {
      if (pc.iceGatheringState !== "complete" && !signal.aborted) return;
      clearTimeout(timeout);
      pc.removeEventListener("icegatheringstatechange", check);
      signal.removeEventListener("abort", check);
      resolve();
    }
    pc.addEventListener("icegatheringstatechange", check);
    signal.addEventListener("abort", check);
    check();
  });
}
