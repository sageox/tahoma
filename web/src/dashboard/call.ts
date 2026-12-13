// A voice call with a coworker (voice.go). The microphone and the voice go between this
// browser and OpenAI over WebRTC; Tahoma creates the session and runs its tools.

import { $, api, dur, el, errorMessage, esc, icon, toast } from "./lib";
import { state } from "./state";
import type { VoiceAnswer, VoiceTurn } from "./types";

interface CaptionLine {
  who: string;
  text: string;
  at: number;
}

interface ActiveCall {
  pc: RTCPeerConnection;
  id: string;
  name: string;
  session?: string;
  mic?: MediaStream;
  audio?: HTMLAudioElement;
  events?: RTCDataChannel;
  since?: number;
  timer?: ReturnType<typeof setInterval>;
  lines: CaptionLine[];
  turns: VoiceTurn[];
  drawn?: string;
  polling?: boolean;
  muted?: boolean;
}

interface CallEventPayload {
  type?: string;
  delta?: string;
}

let call: ActiveCall | null = null;
let closing: ReturnType<typeof setTimeout> | undefined;

export async function startCall(id: string, name: string): Promise<void> {
  if (call) {
    toast(`You're on a call with ${call.name}. Hang up first.`);
    return;
  }
  const c: ActiveCall = { pc: new RTCPeerConnection(), id, name, lines: [], turns: [] };
  call = c;
  showCall("Calling " + name + "…");
  try {
    c.mic = await navigator.mediaDevices.getUserMedia({ audio: true });
    if (call !== c) {
      c.mic.getTracks().forEach((t) => t.stop()); // hung up while the browser asked
      return;
    }
    c.mic.getTracks().forEach((t) => c.pc.addTrack(t, c.mic!));
    c.audio = new Audio();
    c.audio.autoplay = true;
    c.pc.ontrack = (e) => {
      if (c.audio) c.audio.srcObject = e.streams[0] || new MediaStream([e.track]);
    };
    // OpenAI's events: the session's start and end, and the transcripts the captions show.
    c.events = c.pc.createDataChannel("oai-events");
    c.events.onmessage = (e) => callEvent(c, JSON.parse(String(e.data)) as CallEventPayload);
    c.pc.onconnectionstatechange = () => {
      if (c.pc.connectionState === "failed") endCall(c, "The call dropped.");
    };
    await c.pc.setLocalDescription(await c.pc.createOffer());
    await gathered(c.pc);
    const r = await api<VoiceAnswer>("/api/voice", {
      sdp: c.pc.localDescription?.sdp,
      coworker: c.id,
    });
    c.session = r.id;
    if (call === c) await c.pc.setRemoteDescription({ type: "answer", sdp: r.sdp });
  } catch (e) {
    if (e instanceof Error && e.name === "NotAllowedError") {
      endCall(c, "Couldn't use the microphone", await micRefused());
    } else {
      endCall(c, "Couldn't start the call", errorMessage(e));
    }
  }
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
function gathered(pc: RTCPeerConnection): Promise<void> {
  return new Promise((resolve, reject) => {
    const t = setTimeout(
      () => reject(new Error("Couldn't find a network path for the call.")),
      10000
    );
    const check = () => {
      if (pc.iceGatheringState === "complete") {
        clearTimeout(t);
        pc.removeEventListener("icegatheringstatechange", check);
        resolve();
      }
    };
    pc.addEventListener("icegatheringstatechange", check);
    check();
  });
}

function callEvent(c: ActiveCall, ev: CallEventPayload): void {
  if (call !== c) return;
  if (ev.type === "session.started") {
    c.since = Date.now();
    c.timer = setInterval(() => {
      const timeEl = $("#calltime");
      if (timeEl && c.since) {
        timeEl.textContent = new Date(Date.now() - c.since).toISOString().slice(14, 19);
      }
      showTurns(c);
      void pollTurns(c);
    }, 1000);
    const statusEl = $("#callstatus");
    if (statusEl) statusEl.textContent = "On a call with " + c.name;
  } else if (ev.type === "session.input_transcript.delta" && ev.delta) {
    caption(c, "You", ev.delta);
  } else if (ev.type === "session.output_transcript.delta" && ev.delta) {
    caption(c, c.name, ev.delta);
  } else if (ev.type === "session.closed") {
    endCall(c, "Call ended.");
  }
}

// caption adds a transcript fragment to the last line while the same side is speaking, or
// starts a line. The last three lines show.
function caption(c: ActiveCall, who: string, text: string): void {
  const last = c.lines[c.lines.length - 1];
  if (last?.who === who && Date.now() - last.at < 2500) {
    last.text += text;
    last.at = Date.now();
  } else {
    c.lines.push({ who, text, at: Date.now() });
  }
  c.lines = c.lines.slice(-3);
  const capEl = $<HTMLElement>("#captions");
  if (!capEl) return;
  capEl.innerHTML = c.lines
    .map((l) => `<div><b>${esc(l.who)}:</b> ${esc(l.text.trim())}</div>`)
    .join("");
  capEl.scrollTop = capEl.scrollHeight; // the newest line in view
}

// pollTurns reads the work the call asked for again (apiCallTurns in voice.go), one request at
// a time, and not while the tab is hidden or the browser is leaving the page (nav.ts).
async function pollTurns(c: ActiveCall): Promise<void> {
  if (c.polling || document.hidden || state.leaving || !c.session) return;
  c.polling = true;
  try {
    c.turns = (await api<{ turns: VoiceTurn[] }>("/api/voice/" + encodeURIComponent(c.session))).turns;
  } catch {
    // ignore transient poll failure
  } finally {
    c.polling = false;
  }
  showTurns(c);
}

// showTurns shows a line for each turn the call asked for that is waiting or running: its
// coworker, what it is doing and for how long, linked to its conversation. A line is redrawn
// only when what it says changes, so its spinner keeps turning; its time changes every second.
function showTurns(c: ActiveCall): void {
  if (call !== c) return;
  const turnsEl = $<HTMLElement>("#callturns");
  if (!turnsEl) return;
  const html = c.turns
    .map(
      (t) =>
        `<a href="/conv/${t.Conversation}" title="Open the conversation">${
          t.State === "running"
            ? `<span class="spin" aria-hidden="true"></span>`
            : `<span class="dot queued"></span>`
        }<span class="grow">${esc(t.Name)} · ${esc(t.Doing)}</span><span class="sub"></span></a>`
    )
    .join("");
  if (html !== c.drawn) turnsEl.innerHTML = c.drawn = html;
  turnsEl.querySelectorAll(".sub").forEach((s, i) => {
    s.textContent = dur(c.turns[i]?.Since);
  });
}

function showCall(status: string): void {
  if (closing !== undefined) clearTimeout(closing); // the panel is now this call's
  let panel = $<HTMLElement>("#call");
  if (!panel) {
    panel = Object.assign(el("div", "call"), { id: "call" });
    panel.setAttribute("role", "region");
    panel.setAttribute("aria-label", "Call");
    document.body.append(panel);
  }
  panel.innerHTML = `<div class="row"><b class="grow" id="callstatus">${esc(status)}</b><span class="sub" id="calltime"></span></div>
    <div class="captions" id="captions" aria-live="polite"></div>
    <div class="turns" id="callturns"></div>
    <div class="row" id="callbuttons"><button id="callmute" onclick="muteCall()">${icon("mic-off")}Mute</button><button class="danger" onclick="hangUp()">${icon("phone-off")}Hang up</button></div>`;
}

export function muteCall(): void {
  if (!call?.mic) return;
  call.muted = !call.muted;
  call.mic.getAudioTracks().forEach((t) => {
    t.enabled = !call!.muted;
  });
  const muteBtn = $("#callmute");
  if (muteBtn) muteBtn.innerHTML = call.muted ? icon("mic") + "Unmute" : icon("mic-off") + "Mute";
}

// hangUp asks OpenAI to close the session, and closes the connection once it has, or
// after 3 s.
export function hangUp(): void {
  const c = call;
  if (!c) return;
  if (c.events?.readyState === "open") c.events.send(JSON.stringify({ type: "session.close" }));
  const statusEl = $("#callstatus");
  if (statusEl) statusEl.textContent = "Hanging up…";
  setTimeout(() => endCall(c, "Call ended."), 3000);
}

// endCall ends the call and says how. The panel goes away a moment after a call that ended;
// when a call fails, the reason stays until the person closes it.
function endCall(c: ActiveCall, message: string, reason?: string): void {
  if (call !== c) return;
  call = null;
  if (c.timer !== undefined) clearInterval(c.timer);
  c.mic?.getTracks().forEach((t) => t.stop());
  c.pc.close();
  if (c.audio) c.audio.srcObject = null;
  const statusEl = $("#callstatus");
  if (statusEl) statusEl.textContent = message;
  const turnsEl = $("#callturns");
  if (turnsEl) turnsEl.innerHTML = ""; // nothing updates them now
  const btns = $<HTMLElement>("#callbuttons");
  if (message === "Call ended.") {
    if (btns) btns.hidden = true;
    closing = setTimeout(() => $("#call")?.remove(), 3000);
    return;
  }
  const caps = $("#captions");
  if (reason && caps) caps.textContent = reason;
  if (btns) btns.innerHTML = `<button onclick="this.closest('#call').remove()">${icon("x")}Close</button>`;
}
