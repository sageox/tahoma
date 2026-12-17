import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ErrorBoundary } from "./components/ErrorBoundary";
import { StudioHUD } from "./components/StudioHUD";
import {
  assignCoworkersToSeats,
  getCallCameraVantage,
  getViewVantage,
  localToWorld,
} from "./data/seats";
import { useStageData } from "./hooks/useStageData";
import { useVoiceCall } from "./hooks/useVoiceCall";
import { StudioScene } from "./scene/StudioScene";
import type { CameraGoal, ViewTargetId } from "./types";

export const App: React.FC = () => {
  const {
    stage,
    mode,
    isShowingDemo,
    demoScale,
    liveReachable,
    setMode,
    setDemoScale,
    refreshNow,
  } = useStageData();
  const { activeCall, startCall, startDemoCall, toggleMute, hangUp, cancelCall, dismissError } =
    useVoiceCall();

  // Immediately clear any scripted Demo preview call when switching to Live mode (or when live data arrives)
  useEffect(() => {
    if (!isShowingDemo && activeCall?.isDemo) {
      cancelCall();
    }
  }, [isShowingDemo, activeCall?.isDemo, cancelCall]);

  const [selectedCoworkerId, setSelectedCoworkerId] = useState<string | null>(null);
  const [coffeeRunId, setCoffeeRunId] = useState<string | null>(null);
  const [activeView, setActiveView] = useState<ViewTargetId>("loft");
  const [toast, setToast] = useState<string | null>(null);
  const toastTimerRef = useRef<number | null>(null);
  const focusedSeatIdRef = useRef<string | null>(null);
  const zoomRef = useRef<((distanceFactor: number) => void) | null>(null);

  const initialVantage = useMemo(() => getViewVantage("loft"), []);
  const [cameraGoal, setCameraGoal] = useState<CameraGoal>({
    position: initialVantage.position,
    target: initialVantage.target,
    instant: true,
    seq: 1,
  });

  const showToast = useCallback((msg: string) => {
    setToast(msg);
    if (toastTimerRef.current) window.clearTimeout(toastTimerRef.current);
    toastTimerRef.current = window.setTimeout(() => setToast(null), 3800);
  }, []);

  useEffect(() => {
    return () => {
      if (toastTimerRef.current) window.clearTimeout(toastTimerRef.current);
    };
  }, []);

  const placements = useMemo(
    () => assignCoworkersToSeats(stage.coworkers),
    [stage.coworkers]
  );

  const selectedCoworker = useMemo(
    () => stage.coworkers.find((c) => c.id === selectedCoworkerId) ?? null,
    [stage.coworkers, selectedCoworkerId]
  );

  const handleSelectCoworker = useCallback(
    (id: string) => {
      const placement = placements.find((p) => p.coworker.id === id);
      if (!placement) return;
      const { seat } = placement;
      focusedSeatIdRef.current = seat.id;
      setSelectedCoworkerId(id);
      setActiveView(seat.zone);
      const camPos = localToWorld(seat.deskPos, seat.yaw, seat.focusCameraLocal);
      const camTarget = localToWorld(seat.deskPos, seat.yaw, seat.focusTargetLocal);
      setCameraGoal((prev) => ({
        position: camPos,
        target: camTarget,
        instant: false,
        seq: prev.seq + 1,
      }));
    },
    [placements]
  );

  // Keep over-the-shoulder focus aligned if live refreshes move the focused coworker to a new seat
  useEffect(() => {
    if (!selectedCoworkerId) {
      focusedSeatIdRef.current = null;
      return;
    }
    const placement = placements.find((p) => p.coworker.id === selectedCoworkerId);
    if (!placement) {
      focusedSeatIdRef.current = null;
      setSelectedCoworkerId(null);
      return;
    }
    const { seat } = placement;
    if (focusedSeatIdRef.current && focusedSeatIdRef.current !== seat.id) {
      focusedSeatIdRef.current = seat.id;
      setActiveView(seat.zone);
      const camPos = localToWorld(seat.deskPos, seat.yaw, seat.focusCameraLocal);
      const camTarget = localToWorld(seat.deskPos, seat.yaw, seat.focusTargetLocal);
      setCameraGoal((prev) => ({
        position: camPos,
        target: camTarget,
        instant: false,
        seq: prev.seq + 1,
      }));
    } else {
      focusedSeatIdRef.current = seat.id;
    }
  }, [selectedCoworkerId, placements]);

  const handleCallCoworker = useCallback(
    (id: string, name: string) => {
      const placement = placements.find((p) => p.coworker.id === id);
      if (placement) {
        const { seat } = placement;
        focusedSeatIdRef.current = seat.id;
        setSelectedCoworkerId(id);
        setActiveView(seat.zone);
        // Smooth 3/4 side-front call vantage framing face, ringing desk phone, pickup & typing hand!
        const vantage = getCallCameraVantage(seat);
        setCameraGoal((prev) => ({
          position: vantage.position,
          target: vantage.target,
          instant: false,
          seq: prev.seq + 1,
        }));
      }

      if (isShowingDemo) {
        startDemoCall(id, name, placement?.coworker.doing);
        return;
      }
      if (!stage.voice) {
        showToast("Configure OPENAI_API_KEY in Tahoma to place live WebRTC voice calls.");
        return;
      }
      void startCall(id, name);
    },
    [placements, isShowingDemo, stage.voice, startCall, startDemoCall, showToast]
  );

  const handleSelectView = useCallback((view: ViewTargetId) => {
    focusedSeatIdRef.current = null;
    setSelectedCoworkerId(null);
    setActiveView(view);
    const v = getViewVantage(view, window.innerWidth / window.innerHeight);
    setCameraGoal((prev) => ({
      position: v.position,
      target: v.target,
      instant: false,
      seq: prev.seq + 1,
    }));
  }, []);

  const handleClearSelection = useCallback(() => {
    const viewToReturn: ViewTargetId = activeView === "overview" ? "loft" : activeView;
    focusedSeatIdRef.current = null;
    setSelectedCoworkerId(null);
    const v = getViewVantage(viewToReturn);
    setCameraGoal((prev) => ({
      position: v.position,
      target: v.target,
      instant: false,
      seq: prev.seq + 1,
    }));
  }, [activeView]);

  // Stable: CoworkerAvatar also calls it from an unmount cleanup keyed on it
  const handleCoffeeRunEnd = useCallback((id: string) => {
    setCoffeeRunId((cur) => (cur === id ? null : cur));
  }, []);

  // Stable: StudioScene's break timer is keyed on it
  const handleCoffeeBreak = useCallback((id: string) => {
    setCoffeeRunId((cur) => cur ?? id);
  }, []);

  const handleWalkReleaseFocus = useCallback(() => {
    focusedSeatIdRef.current = null;
    setSelectedCoworkerId(null);
    if (activeView === "overview") setActiveView("loft");
  }, [activeView]);

  // Refit the overhead view on rotation without disturbing desk or walking views.
  useEffect(() => {
    if (activeView !== "overview") return;
    const refit = () => handleSelectView("overview");
    window.addEventListener("resize", refit);
    return () => window.removeEventListener("resize", refit);
  }, [activeView, handleSelectView]);

  // Escape releases focused coworker view cleanly
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape" && selectedCoworkerId) {
        focusedSeatIdRef.current = null;
        setSelectedCoworkerId(null);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [selectedCoworkerId]);

  return (
    <div className="studio-shell">
      <div className="studio-canvas-wrap">
        <ErrorBoundary>
          <StudioScene
            stage={stage}
            selectedCoworkerId={selectedCoworkerId}
            activeCallCoworkerId={activeCall && !activeCall.error ? activeCall.coworkerId : null}
            activeCallPhase={activeCall && !activeCall.error ? activeCall.phase : "idle"}
            activeCallSpeaking={Boolean(activeCall && !activeCall.error && activeCall.isSpeaking)}
            cameraGoal={cameraGoal}
            isOverview={activeView === "overview" && !selectedCoworkerId}
            coffeeRunId={coffeeRunId}
            onCoffeeRunEnd={handleCoffeeRunEnd}
            onCoffeeBreak={handleCoffeeBreak}
            onSelectCoworker={handleSelectCoworker}
            onWalkReleaseFocus={handleWalkReleaseFocus}
            zoomRef={zoomRef}
          />
        </ErrorBoundary>
      </div>

      <StudioHUD
        stage={stage}
        mode={mode}
        isShowingDemo={isShowingDemo}
        demoScale={demoScale}
        liveReachable={liveReachable}
        onModeChange={setMode}
        onDemoScaleChange={(scale) => {
          focusedSeatIdRef.current = null;
          setSelectedCoworkerId(null);
          setDemoScale(scale);
        }}
        activeView={activeView}
        onSelectView={handleSelectView}
        selectedCoworker={selectedCoworker}
        onSelectCoworker={handleSelectCoworker}
        onClearSelection={handleClearSelection}
        onZoom={(distanceFactor) => zoomRef.current?.(distanceFactor)}
        activeCall={activeCall}
        onStartCall={handleCallCoworker}
        coffeeRunId={coffeeRunId}
        onCoffeeRun={setCoffeeRunId}
        onToggleMute={toggleMute}
        onHangUp={hangUp}
        onDismissCallError={dismissError}
        onToast={showToast}
        onReplySent={refreshNow}
      />

      {toast && (
        <div className="studio-toast" role="status" aria-live="polite">
          {toast}
        </div>
      )}
    </div>
  );
};
