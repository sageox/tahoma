import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createDemoStage } from "../data/demoStage";
import { handleStudioUnauthorized } from "../lib/auth";
import type { DemoScale, StageResponse } from "../types";

export interface UseStageDataResult {
  stage: StageResponse;
  mode: "live" | "demo";
  isShowingDemo: boolean;
  demoScale: DemoScale;
  liveReachable: boolean;
  loading: boolean;
  error: string | null;
  setMode: (mode: "live" | "demo") => void;
  setDemoScale: (scale: DemoScale) => void;
  refreshNow: () => void;
}

const POLL_MS = 2600;
const DEMO_TICK_MS = 4500;
// The address /api/stage gives when TAHOMA_STUDIO_ASSETS_URL is unset, and the one the Vite dev
// server serves the assets at (vite.config.ts).
const LOCAL_ASSETS_URL = "/studio-assets";

export function useStageData(): UseStageDataResult {
  const [mode, setModeState] = useState<"live" | "demo">(() => {
    try {
      const q = new URLSearchParams(window.location.search);
      if (q.get("demo") === "1") return "demo";
    } catch {
      // ignore
    }
    return "live";
  });

  const [demoScale, setDemoScale] = useState<DemoScale>(() => {
    try {
      const q = new URLSearchParams(window.location.search);
      if (q.get("scale") === "6") return 6;
    } catch {
      // ignore
    }
    return 24;
  });

  const [liveStage, setLiveStage] = useState<StageResponse | null>(null);
  // The assets' address, from /api/stage (a CDN in some deployments). Empty until it answers, so
  // the Studio requests nothing from a guess that 404s; switching to demo mode keeps it. If
  // /api/stage fails before ever answering (the Vite dev server alone), LOCAL_ASSETS_URL until an
  // answer replaces it.
  const [assetsUrl, setAssetsUrl] = useState("");
  const [demoTick, setDemoTick] = useState(0);
  const [liveReachable, setLiveReachable] = useState(true);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const autoFallbackDone = useRef(false);
  const inFlight = useRef(false);
  const authModeRef = useRef<string | undefined>(undefined);

  const fetchLive = useCallback(async () => {
    if (inFlight.current || document.hidden) return;
    inFlight.current = true;
    try {
      const res = await fetch("/api/stage", {
        headers: { Accept: "application/json" },
        credentials: "same-origin",
      });
      if (handleStudioUnauthorized(res, authModeRef.current)) {
        return;
      }
      if (!res.ok) {
        throw new Error(`HTTP ${res.status}`);
      }
      const contentType = res.headers.get("content-type") || "";
      if (!contentType.includes("json")) {
        throw new Error("Non-JSON response from /api/stage");
      }
      const data = (await res.json()) as StageResponse;
      if (!Array.isArray(data.coworkers)) {
        throw new Error("Invalid /api/stage payload");
      }
      authModeRef.current = data.auth;
      setLiveStage(data);
      setAssetsUrl(data.assets_url);
      setLiveReachable(true);
      setError(null);
      setLoading(false);
    } catch (err) {
      setLiveReachable(false);
      setError(err instanceof Error ? err.message : "Could not reach /api/stage");
      setLoading(false);
      setAssetsUrl((cur) => cur || LOCAL_ASSETS_URL);
      if (!autoFallbackDone.current) {
        autoFallbackDone.current = true;
        setModeState("demo");
      }
    } finally {
      inFlight.current = false;
    }
  }, []);

  // Live mode polls /api/stage. Demo mode calls it only until it has the assets' address: a page
  // opened with ?demo=1 starts without one.
  const polling = mode === "live" || !assetsUrl;
  useEffect(() => {
    if (!polling) return;
    fetchLive();
    const id = window.setInterval(fetchLive, POLL_MS);
    const onVis = () => {
      if (!document.hidden) fetchLive();
    };
    document.addEventListener("visibilitychange", onVis);
    return () => {
      window.clearInterval(id);
      document.removeEventListener("visibilitychange", onVis);
    };
  }, [polling, fetchLive]);

  useEffect(() => {
    if (mode !== "demo") return;
    const id = window.setInterval(() => {
      if (!document.hidden) setDemoTick((t) => t + 1);
    }, DEMO_TICK_MS);
    return () => window.clearInterval(id);
  }, [mode]);

  const setMode = useCallback(
    (next: "live" | "demo") => {
      setModeState(next);
      if (next === "live") {
        setLoading(true);
        void fetchLive();
      }
    },
    [fetchLive]
  );

  // Don't mount a whole demo team just to tear it down when the first live poll returns.
  const stage = useMemo<StageResponse>(() => {
    if (mode === "demo") return { ...createDemoStage(demoTick, demoScale), assets_url: assetsUrl };
    return liveStage ?? {
      coworkers: [], groups: [], handoffs: [], services: [], voice: false, assets_url: assetsUrl, me: {},
    };
  }, [mode, liveStage, demoTick, demoScale, assetsUrl]);

  return {
    stage,
    mode,
    isShowingDemo: mode === "demo" || liveStage === null,
    demoScale,
    liveReachable,
    loading: mode === "live" && loading && !liveStage,
    error,
    setMode,
    setDemoScale,
    refreshNow: () => {
      if (mode === "live") void fetchLive();
      else setDemoTick((t) => t + 1);
    },
  };
}
