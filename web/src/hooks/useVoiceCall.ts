import { useCallback, useEffect, useRef, useState } from "react";
import { handleStudioUnauthorized } from "../lib/auth";

export type VoiceCallPhase = "ringing" | "connected" | "hanging_up";

export interface CallCaption {
  who: string;
  text: string;
  at: number;
}

export interface ActiveVoiceCall {
  coworkerId: string;
  coworkerName: string;
  phase: VoiceCallPhase;
  status: string;
  elapsedSec: number;
  muted: boolean;
  /** True while the coworker is actively speaking (drives animated talking & phone voice rings). */
  isSpeaking: boolean;
  isDemo?: boolean;
  captions: CallCaption[];
  error?: string;
}

interface CallRuntime {
  pc?: RTCPeerConnection;
  mic?: MediaStream;
  audio?: HTMLAudioElement;
  events?: RTCDataChannel;
  session?: string;
  since?: number;
  timer?: number;
  speakingTimer?: number;
  demoTimers: number[];
  coworkerId: string;
  coworkerName: string;
  isDemo: boolean;
}

function waitIceGathered(pc: RTCPeerConnection): Promise<void> {
  return new Promise((resolve, reject) => {
    const timer = window.setTimeout(
      () => reject(new Error("Couldn't find a network path for the call.")),
      10000
    );
    const check = () => {
      if (pc.iceGatheringState === "complete") {
        window.clearTimeout(timer);
        pc.removeEventListener("icegatheringstatechange", check);
        resolve();
      }
    };
    pc.addEventListener("icegatheringstatechange", check);
    check();
  });
}

export function useVoiceCall() {
  const [activeCall, setActiveCall] = useState<ActiveVoiceCall | null>(null);
  const runtimeRef = useRef<CallRuntime | null>(null);

  const teardown = useCallback((finalError?: string, target?: CallRuntime) => {
    const rt = target ?? runtimeRef.current;
    const isCurrent = target ? runtimeRef.current === target : true;
    if (rt) {
      if (rt.timer) window.clearInterval(rt.timer);
      if (rt.speakingTimer) window.clearTimeout(rt.speakingTimer);
      rt.demoTimers.forEach((id) => window.clearTimeout(id));
      rt.demoTimers = [];
      rt.mic?.getTracks().forEach((t) => t.stop());
      rt.pc?.close();
      if (rt.audio) rt.audio.srcObject = null;
      if (isCurrent) runtimeRef.current = null;
    }
    if (!isCurrent) return;
    if (finalError) {
      setActiveCall((prev) =>
        prev
          ? {
              ...prev,
              phase: "hanging_up",
              isSpeaking: false,
              status: "Call failed",
              error: finalError,
            }
          : null
      );
    } else {
      setActiveCall(null);
    }
  }, []);

  useEffect(() => {
    return () => {
      teardown();
    };
  }, [teardown]);

  const markSpeaking = useCallback((rt: CallRuntime, durationMs = 1700) => {
    if (runtimeRef.current !== rt) return;
    if (rt.speakingTimer) window.clearTimeout(rt.speakingTimer);
    setActiveCall((prev) => (prev && !prev.isSpeaking ? { ...prev, isSpeaking: true } : prev));
    rt.speakingTimer = window.setTimeout(() => {
      if (runtimeRef.current !== rt) return;
      setActiveCall((prev) => (prev && prev.isSpeaking ? { ...prev, isSpeaking: false } : prev));
    }, durationMs);
  }, []);

  const appendCaption = useCallback((who: string, delta: string) => {
    setActiveCall((prev) => {
      if (!prev) return prev;
      const now = Date.now();
      const next = [...prev.captions];
      const last = next[next.length - 1];
      if (last && last.who === who && now - last.at < 2500) {
        next[next.length - 1] = { ...last, text: last.text + delta, at: now };
      } else {
        next.push({ who, text: delta, at: now });
      }
      return { ...prev, captions: next.slice(-3) };
    });
  }, []);

  const startDemoCall = useCallback(
    (coworkerId: string, coworkerName: string, doing?: string) => {
      if (runtimeRef.current) {
        teardown();
      }

      const rt: CallRuntime = {
        coworkerId,
        coworkerName,
        isDemo: true,
        demoTimers: [],
      };
      runtimeRef.current = rt;

      setActiveCall({
        coworkerId,
        coworkerName,
        phase: "ringing",
        status: `Ringing ${coworkerName}…`,
        elapsedSec: 0,
        muted: false,
        isSpeaking: false,
        isDemo: true,
        captions: [],
      });

      const schedule = (ms: number, fn: () => void) => {
        const id = window.setTimeout(() => {
          if (runtimeRef.current !== rt) return;
          fn();
        }, ms);
        rt.demoTimers.push(id);
      };

      const taskSnippet = doing && doing.trim() ? doing.trim().toLowerCase() : "my current task";

      // 1.5s realistic ring on desk -> picks up phone to ear!
      schedule(1500, () => {
        rt.since = Date.now();
        setActiveCall((prev) =>
          prev
            ? {
                ...prev,
                phase: "connected",
                status: `On a call with ${coworkerName}`,
                isSpeaking: true,
              }
            : prev
        );
        rt.timer = window.setInterval(() => {
          if (!rt.since || runtimeRef.current !== rt) return;
          const sec = Math.floor((Date.now() - rt.since) / 1000);
          setActiveCall((prev) => (prev ? { ...prev, elapsedSec: sec } : prev));
        }, 1000);

        appendCaption(
          coworkerName,
          `Hey! Picking up while I'm ${taskSnippet} — what can I help with?`
        );
        markSpeaking(rt, 3600);
      });

      // Natural second speaking turn after listening pause
      schedule(7600, () => {
        appendCaption(
          coworkerName,
          "Sounds good — keeping one hand on the keyboard to fold that in right now."
        );
        markSpeaking(rt, 3800);
      });

      schedule(14500, () => {
        appendCaption(
          coworkerName,
          "I'll drop the updated diff in the thread as soon as tests finish."
        );
        markSpeaking(rt, 3400);
      });
    },
    [appendCaption, markSpeaking, teardown]
  );

  const startCall = useCallback(
    async (coworkerId: string, coworkerName: string) => {
      if (runtimeRef.current) {
        teardown();
      }

      const pc = new RTCPeerConnection();
      const rt: CallRuntime = {
        pc,
        coworkerId,
        coworkerName,
        isDemo: false,
        demoTimers: [],
      };
      runtimeRef.current = rt;

      setActiveCall({
        coworkerId,
        coworkerName,
        phase: "ringing",
        status: `Calling ${coworkerName}…`,
        elapsedSec: 0,
        muted: false,
        isSpeaking: false,
        isDemo: false,
        captions: [],
      });

      try {
        const mic = await navigator.mediaDevices.getUserMedia({ audio: true });
        if (runtimeRef.current !== rt) {
          mic.getTracks().forEach((t) => t.stop());
          teardown(undefined, rt);
          return;
        }
        rt.mic = mic;
        mic.getTracks().forEach((t) => pc.addTrack(t, mic));

        const audio = new Audio();
        audio.autoplay = true;
        rt.audio = audio;
        pc.ontrack = (e) => {
          audio.srcObject = e.streams[0] || new MediaStream([e.track]);
        };

        const events = pc.createDataChannel("oai-events");
        rt.events = events;
        events.onmessage = (e) => {
          if (runtimeRef.current !== rt) return;
          try {
            const ev = JSON.parse(e.data) as { type?: string; delta?: string };
            if (ev.type === "session.started") {
              rt.since = Date.now();
              setActiveCall((prev) =>
                prev
                  ? {
                      ...prev,
                      phase: "connected",
                      status: `On a call with ${coworkerName}`,
                    }
                  : prev
              );
              rt.timer = window.setInterval(() => {
                if (!rt.since || runtimeRef.current !== rt) return;
                const sec = Math.floor((Date.now() - rt.since) / 1000);
                setActiveCall((prev) => (prev ? { ...prev, elapsedSec: sec } : prev));
              }, 1000);
            } else if (ev.type === "session.input_transcript.delta" && ev.delta) {
              if (rt.speakingTimer) window.clearTimeout(rt.speakingTimer);
              setActiveCall((prev) => (prev && prev.isSpeaking ? { ...prev, isSpeaking: false } : prev));
              appendCaption("You", ev.delta);
            } else if (ev.type === "session.output_transcript.delta" && ev.delta) {
              markSpeaking(rt, 1600);
              appendCaption(coworkerName, ev.delta);
            } else if (ev.type === "session.closed") {
              teardown(undefined, rt);
            }
          } catch {
            // ignore non-JSON events
          }
        };

        pc.onconnectionstatechange = () => {
          if (pc.connectionState === "failed" && runtimeRef.current === rt) {
            teardown("The voice connection dropped.", rt);
          }
        };

        await pc.setLocalDescription(await pc.createOffer());
        await waitIceGathered(pc);
        if (runtimeRef.current !== rt) {
          teardown(undefined, rt);
          return;
        }

        const res = await fetch("/api/voice", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          credentials: "same-origin",
          body: JSON.stringify({
            sdp: pc.localDescription?.sdp,
            coworker: coworkerId,
          }),
        });
        if (runtimeRef.current !== rt) {
          teardown(undefined, rt);
          return;
        }
        if (handleStudioUnauthorized(res)) {
          teardown(undefined, rt);
          return;
        }
        if (!res.ok) {
          const msg = await res.text();
          throw new Error(msg || `Voice API returned ${res.status}`);
        }
        const answer = (await res.json()) as { id: string; sdp: string };
        if (runtimeRef.current !== rt) {
          teardown(undefined, rt);
          return;
        }
        rt.session = answer.id;
        await pc.setRemoteDescription({ type: "answer", sdp: answer.sdp });
      } catch (err) {
        if (runtimeRef.current !== rt) {
          teardown(undefined, rt);
          return;
        }
        const msg =
          err instanceof Error && err.name === "NotAllowedError"
            ? "Microphone permission was denied. Allow mic access in your browser to talk."
            : err instanceof Error
              ? err.message
              : "Could not start voice call.";
        teardown(msg, rt);
      }
    },
    [appendCaption, markSpeaking, teardown]
  );

  const toggleMute = useCallback(() => {
    const rt = runtimeRef.current;
    if (!rt || (!rt.mic && !rt.isDemo)) return;
    setActiveCall((prev) => {
      if (!prev) return prev;
      const muted = !prev.muted;
      rt.mic?.getAudioTracks().forEach((t) => {
        t.enabled = !muted;
      });
      return { ...prev, muted };
    });
  }, []);

  const hangUp = useCallback(() => {
    const rt = runtimeRef.current;
    if (!rt) {
      setActiveCall(null);
      return;
    }
    if (rt.speakingTimer) window.clearTimeout(rt.speakingTimer);
    rt.demoTimers.forEach((id) => window.clearTimeout(id));
    rt.demoTimers = [];
    if (rt.events?.readyState === "open") {
      try {
        rt.events.send(JSON.stringify({ type: "session.close" }));
      } catch {
        // ignore
      }
    }
    setActiveCall((prev) =>
      prev
        ? { ...prev, phase: "hanging_up", isSpeaking: false, status: "Hanging up…" }
        : prev
    );
    window.setTimeout(() => {
      if (runtimeRef.current === rt) teardown(undefined, rt);
    }, 950);
  }, [teardown]);

  const cancelCall = useCallback(() => {
    teardown();
  }, [teardown]);

  return {
    activeCall,
    startCall,
    startDemoCall,
    toggleMute,
    hangUp,
    cancelCall,
    dismissError: () => setActiveCall(null),
  };
}
