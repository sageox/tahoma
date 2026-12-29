import React, { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ErrorBoundary } from "./components/ErrorBoundary";
import { StudioHUD } from "./components/StudioHUD";
import { computeStudioMomentum } from "./data/gamification";
import {
  assignCoworkersToSeats,
  FPV_ENTRY_POSE,
  getCallCameraVantage,
  getViewVantage,
  localToWorld,
  STUDIO_LANDMARKS,
} from "./data/seats";
import { useStageData } from "./hooks/useStageData";
import { useVoiceCall } from "./hooks/useVoiceCall";
import type { MaticPose } from "./scene/MaticRobot";
import { studioAudio } from "./scene/StudioAudio";
import { StudioScene } from "./scene/StudioScene";
import type {
  CameraGoal,
  CelebrationEvent,
  NavigationMode,
  PlayerPose,
  ProximityInteraction,
  StudioAtmosphere,
  StudioGameStats,
  ViewTargetId,
  ZoneId,
} from "./types";

const ATMOSPHERE_ORDER: StudioAtmosphere[] = ["morning", "golden", "night"];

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

  useEffect(() => {
    if (!isShowingDemo && activeCall?.isDemo) {
      cancelCall();
    }
  }, [isShowingDemo, activeCall?.isDemo, cancelCall]);

  const [selectedCoworkerId, setSelectedCoworkerId] = useState<string | null>(null);
  const [coffeeRunId, setCoffeeRunId] = useState<string | null>(null);
  const [activeView, setActiveView] = useState<ViewTargetId>("loft");
  const [navMode, setNavMode] = useState<NavigationMode>(() => {
    try {
      const q = new URLSearchParams(window.location.search);
      if (q.get("fpv") === "1") return "fpv";
    } catch {
      // ignore
    }
    return "explore";
  });
  const [atmosphere, setAtmosphere] = useState<StudioAtmosphere>(() => {
    try {
      const q = new URLSearchParams(window.location.search);
      const a = q.get("atmosphere");
      if (a === "morning" || a === "golden" || a === "night") return a;
    } catch {
      // ignore
    }
    return "morning";
  });
  const [pointerLocked, setPointerLocked] = useState(false);
  const [soundEnabled, setSoundEnabled] = useState(false);
  const [vinylPlaying, setVinylPlaying] = useState(false);
  const [carryingCoffee, setCarryingCoffee] = useState(false);
  const [minimapOpen, setMinimapOpen] = useState(() => navMode === "fpv");
  const [proximity, setProximity] = useState<ProximityInteraction | null>(null);
  const [fpvTeleport, setFpvTeleport] = useState<{
    x: number;
    z: number;
    yaw?: number;
    seq: number;
  } | null>(null);
  const [deliveredCoffee, setDeliveredCoffee] = useState<{
    coworkerId: string;
    seq: number;
  } | null>(null);
  const [bellRingSeq, setBellRingSeq] = useState(0);
  const [petSeq, setPetSeq] = useState(0);
  const [maticInteractSeq, setMaticInteractSeq] = useState(0);
  const [maticCleanupTarget, setMaticCleanupTarget] = useState<{
    x: number;
    z: number;
    seq: number;
  } | null>(null);
  const [celebrations, setCelebrations] = useState<CelebrationEvent[]>([]);
  const [gameStats, setGameStats] = useState<StudioGameStats>({
    unblocks: 0,
    coffeesServed: 0,
    petCount: 0,
    bellsRung: 0,
    completionsSeen: 0,
  });

  const [toast, setToast] = useState<string | null>(null);
  const toastTimerRef = useRef<number | null>(null);
  const focusedSeatIdRef = useRef<string | null>(null);
  const zoomRef = useRef<((distanceFactor: number) => void) | null>(null);
  const celebrationSeqRef = useRef(1);

  const playerPoseRef = useRef<PlayerPose>({
    x: FPV_ENTRY_POSE.position[0],
    z: FPV_ENTRY_POSE.position[2],
    yaw: FPV_ENTRY_POSE.yaw,
    speed: 0,
    zone: "loft",
  });
  const petPosRef = useRef<[number, number]>([-5.4, 4.9]);
  const maticPoseRef = useRef<MaticPose>({
    x: -4.85,
    z: 1.95,
    mode: "vacuuming",
    zoneLabel: "Loft oak floor",
  });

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

  // Sync rainy-night ambient rain with Web Audio engine
  useEffect(() => {
    studioAudio.setRainActive(atmosphere === "night");
  }, [atmosphere]);

  const spawnCelebration = useCallback((position: [number, number, number]) => {
    const id = celebrationSeqRef.current++;
    const ev: CelebrationEvent = { id, position, createdAt: Date.now() };
    setCelebrations((prev) => [...prev.slice(-4), ev]);
    // Dispatch Matic robot over to clean up the celebration confetti!
    setMaticCleanupTarget({ x: position[0], z: position[2], seq: id });
    window.setTimeout(() => {
      setCelebrations((prev) => prev.filter((item) => item.id !== id));
    }, 2800);
  }, []);

  const placements = useMemo(
    () => assignCoworkersToSeats(stage.coworkers),
    [stage.coworkers]
  );

  const momentum = useMemo(
    () => computeStudioMomentum(stage, gameStats),
    [stage, gameStats]
  );

  const selectedCoworker = useMemo(
    () => stage.coworkers.find((c) => c.id === selectedCoworkerId) ?? null,
    [stage.coworkers, selectedCoworkerId]
  );

  const handleToggleFpv = useCallback(
    (forceMode?: NavigationMode) => {
      setNavMode((cur) => {
        const next: NavigationMode = forceMode ?? (cur === "fpv" ? "explore" : "fpv");
        if (next === "fpv") {
          focusedSeatIdRef.current = null;
          setSelectedCoworkerId(null);
          setMinimapOpen(true);
          if (cur !== "fpv") {
            setFpvTeleport((prev) => ({
              x: FPV_ENTRY_POSE.position[0],
              z: FPV_ENTRY_POSE.position[2],
              yaw: FPV_ENTRY_POSE.yaw,
              seq: (prev?.seq ?? 0) + 1,
            }));
            showToast("First-Person Walk · Click to look, WASD to move, Shift to brisk-walk, E to interact");
          }
        } else {
          if (document.pointerLockElement) document.exitPointerLock?.();
        }
        return next;
      });
    },
    [showToast]
  );

  const handleToggleSound = useCallback(() => {
    setSoundEnabled((prev) => {
      const next = !prev;
      studioAudio.setEnabled(next);
      showToast(next ? "Studio spatial audio enabled." : "Studio audio muted.");
      return next;
    });
  }, [showToast]);

  const handleCycleAtmosphere = useCallback(() => {
    setAtmosphere((cur) => {
      const next = ATMOSPHERE_ORDER[(ATMOSPHERE_ORDER.indexOf(cur) + 1) % ATMOSPHERE_ORDER.length];
      const labels: Record<StudioAtmosphere, string> = {
        morning: "Morning Sun",
        golden: "Golden Hour",
        night: "Rainy Night",
      };
      showToast(`Atmosphere · ${labels[next]}`);
      return next;
    });
  }, [showToast]);

  const handleToggleVinyl = useCallback(() => {
    setVinylPlaying((prev) => {
      const next = !prev;
      if (next && !studioAudio.isEnabled()) {
        setSoundEnabled(true);
        studioAudio.setEnabled(true);
      }
      studioAudio.setVinylPlaying(next);
      showToast(next ? "Vinyl Console · Spinning warm studio lo-fi." : "Vinyl Console paused.");
      return next;
    });
  }, [showToast]);

  const handleBrewEspresso = useCallback(() => {
    studioAudio.playEspressoPour();
    if (navMode === "fpv") {
      setCarryingCoffee(true);
      showToast("Brewed a fresh espresso! Walk to any coworker's desk and press E to serve it.");
    } else {
      // In Explore mode, trigger the focused coworker (or first active coworker) to do a café run!
      const targetId = selectedCoworkerId ?? stage.coworkers[0]?.id ?? null;
      if (targetId && coffeeRunId === null) {
        setCoffeeRunId(targetId);
        const name = stage.coworkers.find((c) => c.id === targetId)?.name ?? "Coworker";
        showToast(`${name} is heading to the Café for a fresh espresso.`);
      } else {
        showToast("Switch to Walk In (F) to brew and carry espresso yourself!");
      }
    }
  }, [navMode, selectedCoworkerId, stage.coworkers, coffeeRunId, showToast]);

  const handleServeCarriedCoffee = useCallback(
    (coworkerId: string) => {
      const placement = placements.find((p) => p.coworker.id === coworkerId);
      if (!placement) return;
      setCarryingCoffee(false);
      setDeliveredCoffee((prev) => ({ coworkerId, seq: (prev?.seq ?? 0) + 1 }));
      setGameStats((s) => ({ ...s, coffeesServed: s.coffeesServed + 1 }));
      studioAudio.playCelebration();
      spawnCelebration([
        placement.seat.deskPos[0],
        1.55,
        placement.seat.deskPos[2],
      ]);
      showToast(`Delivered fresh espresso to ${placement.coworker.name}!`);
    },
    [placements, spawnCelebration, showToast]
  );

  const handleRingBell = useCallback(() => {
    setBellRingSeq((n) => n + 1);
    setGameStats((s) => ({ ...s, bellsRung: s.bellsRung + 1 }));
    studioAudio.playBell();
    spawnCelebration([
      STUDIO_LANDMARKS.shippingBell[0],
      1.45,
      STUDIO_LANDMARKS.shippingBell[2],
    ]);
    showToast("Ding! Shipping bell rung across Tahoma Studio.");
  }, [spawnCelebration, showToast]);

  const handlePet = useCallback(() => {
    setPetSeq((n) => n + 1);
    setGameStats((s) => ({ ...s, petCount: s.petCount + 1 }));
    studioAudio.playPetChirp();
    showToast("Mochi wags happily!");
  }, [showToast]);

  const handleInteractMatic = useCallback(() => {
    setMaticInteractSeq((n) => n + 1);
    studioAudio.playMaticChirp();
    showToast("Matic chirps and heads to clean the next studio wing!");
  }, [showToast]);

  const handleTurnCompleted = useCallback(
    (coworkerId: string, deskPos: [number, number, number]) => {
      const name = stage.coworkers.find((c) => c.id === coworkerId)?.name;
      setGameStats((s) => ({ ...s, completionsSeen: s.completionsSeen + 1 }));
      studioAudio.playCelebration();
      spawnCelebration([deskPos[0], 1.65, deskPos[2]]);
      if (name) showToast(`${name} wrapped up a turn cleanly!`);
    },
    [stage.coworkers, spawnCelebration, showToast]
  );

  const handleSelectCoworker = useCallback(
    (id: string) => {
      const placement = placements.find((p) => p.coworker.id === id);
      if (!placement) return;
      if (navMode === "fpv" && document.pointerLockElement) {
        document.exitPointerLock?.();
      }
      setNavMode("explore");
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
    [placements, navMode]
  );

  const handleFocusWhiteboard = useCallback(() => {
    if (document.pointerLockElement) document.exitPointerLock?.();
    setNavMode("explore");
    focusedSeatIdRef.current = null;
    setSelectedCoworkerId(null);
    setActiveView("loft");
    setCameraGoal((prev) => ({
      position: [-3.6, 1.48, 1.15],
      target: [-4.4, 1.38, -0.7],
      instant: false,
      seq: prev.seq + 1,
    }));
  }, []);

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
        if (document.pointerLockElement) document.exitPointerLock?.();
        setNavMode("explore");
        const { seat } = placement;
        focusedSeatIdRef.current = seat.id;
        setSelectedCoworkerId(id);
        setActiveView(seat.zone);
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
    if (document.pointerLockElement) document.exitPointerLock?.();
    setNavMode("explore");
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

  const handleCoffeeRunEnd = useCallback((id: string) => {
    setCoffeeRunId((cur) => (cur === id ? null : cur));
  }, []);

  const handleCoffeeBreak = useCallback((id: string) => {
    setCoffeeRunId((cur) => cur ?? id);
  }, []);

  const handleWalkReleaseFocus = useCallback(() => {
    focusedSeatIdRef.current = null;
    setSelectedCoworkerId(null);
    if (activeView === "overview") setActiveView("loft");
  }, [activeView]);

  const handleMinimapTeleport = useCallback(
    (x: number, z: number) => {
      focusedSeatIdRef.current = null;
      setSelectedCoworkerId(null);
      if (activeView === "overview") setActiveView("loft");
      setFpvTeleport((prev) => ({ x, z, seq: (prev?.seq ?? 0) + 1 }));
    },
    [activeView]
  );

  const handleZoneWalkChange = useCallback((zone: ZoneId) => {
    setActiveView((cur) => (cur === "overview" ? cur : zone));
  }, []);

  // Execute contextual proximity interaction ([E] or clicking the prompt pill!)
  const handleTriggerProximity = useCallback(
    (secondary = false) => {
      if (!proximity) return;
      if (proximity.kind === "coworker" && proximity.coworkerId) {
        const cw = stage.coworkers.find((c) => c.id === proximity.coworkerId);
        if (!cw) return;
        if (secondary) {
          handleCallCoworker(cw.id, cw.name);
        } else if (carryingCoffee) {
          handleServeCarriedCoffee(cw.id);
        } else {
          handleSelectCoworker(cw.id);
        }
        return;
      }
      if (proximity.kind === "espresso") handleBrewEspresso();
      else if (proximity.kind === "vinyl") handleToggleVinyl();
      else if (proximity.kind === "bell") handleRingBell();
      else if (proximity.kind === "pet") handlePet();
      else if (proximity.kind === "matic") handleInteractMatic();
      else if (proximity.kind === "whiteboard") handleFocusWhiteboard();
    },
    [
      proximity,
      stage.coworkers,
      carryingCoffee,
      handleCallCoworker,
      handleServeCarriedCoffee,
      handleSelectCoworker,
      handleBrewEspresso,
      handleToggleVinyl,
      handleRingBell,
      handlePet,
      handleInteractMatic,
      handleFocusWhiteboard,
    ]
  );

  const handleReplySent = useCallback(() => {
    if (selectedCoworker) {
      const wasWaiting =
        selectedCoworker.status_card?.light === "waiting" ||
        selectedCoworker.status_card?.light === "stuck" ||
        selectedCoworker.activity_kind === "waiting";
      if (wasWaiting) {
        const p = placements.find((x) => x.coworker.id === selectedCoworker.id);
        setGameStats((s) => ({ ...s, unblocks: s.unblocks + 1 }));
        studioAudio.playCelebration();
        if (p) spawnCelebration([p.seat.deskPos[0], 1.65, p.seat.deskPos[2]]);
      }
    }
    refreshNow();
  }, [selectedCoworker, placements, spawnCelebration, refreshNow]);

  // Refit overhead view on window resize
  useEffect(() => {
    if (activeView !== "overview") return;
    const refit = () => handleSelectView("overview");
    window.addEventListener("resize", refit);
    return () => window.removeEventListener("resize", refit);
  }, [activeView, handleSelectView]);

  // Global Studio hotkeys: F (FPV walk), M (minimap), E (interact), V (proximity call), Esc (unfocus/exit)
  useEffect(() => {
    const isTyping = (el: EventTarget | null) => {
      if (!(el instanceof HTMLElement)) return false;
      return el.matches("input, textarea") || el.isContentEditable;
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.repeat || e.metaKey || e.ctrlKey || e.altKey || isTyping(e.target)) return;
      const k = e.key.toLowerCase();
      if (k === "f") {
        e.preventDefault();
        handleToggleFpv();
      } else if (k === "m") {
        e.preventDefault();
        setMinimapOpen((o) => !o);
      } else if (k === "e" && proximity) {
        e.preventDefault();
        handleTriggerProximity(false);
      } else if (k === "v" && proximity?.kind === "coworker") {
        e.preventDefault();
        handleTriggerProximity(true);
      } else if (e.key === "Escape") {
        if (selectedCoworkerId) {
          focusedSeatIdRef.current = null;
          setSelectedCoworkerId(null);
        } else if (navMode === "fpv" && !pointerLocked) {
          setNavMode("explore");
        }
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [
    handleToggleFpv,
    proximity,
    handleTriggerProximity,
    selectedCoworkerId,
    navMode,
    pointerLocked,
  ]);

  return (
    <div className="studio-shell">
      <div className="studio-canvas-wrap">
        <ErrorBoundary>
          <StudioScene
            stage={stage}
            momentum={momentum}
            selectedCoworkerId={selectedCoworkerId}
            activeCallCoworkerId={activeCall && !activeCall.error ? activeCall.coworkerId : null}
            activeCallPhase={activeCall && !activeCall.error ? activeCall.phase : "idle"}
            activeCallSpeaking={Boolean(activeCall && !activeCall.error && activeCall.isSpeaking)}
            cameraGoal={cameraGoal}
            isOverview={activeView === "overview" && !selectedCoworkerId && navMode === "explore"}
            navMode={navMode}
            atmosphere={atmosphere}
            fpvTeleport={fpvTeleport}
            playerPoseRef={playerPoseRef}
            petPosRef={petPosRef}
            maticPoseRef={maticPoseRef}
            maticCleanupTarget={maticCleanupTarget}
            maticInteractSeq={maticInteractSeq}
            onInteractMatic={handleInteractMatic}
            coffeeRunId={coffeeRunId}
            onCoffeeRunEnd={handleCoffeeRunEnd}
            onCoffeeBreak={handleCoffeeBreak}
            deliveredCoffee={deliveredCoffee}
            carryingCoffee={carryingCoffee}
            vinylPlaying={vinylPlaying}
            bellRingSeq={bellRingSeq}
            petSeq={petSeq}
            celebrations={celebrations}
            onToggleVinyl={handleToggleVinyl}
            onBrewEspresso={handleBrewEspresso}
            onRingBell={handleRingBell}
            onPet={handlePet}
            onFocusWhiteboard={handleFocusWhiteboard}
            onTurnCompleted={handleTurnCompleted}
            onProximityChange={setProximity}
            onPointerLockChange={setPointerLocked}
            onZoneWalkChange={handleZoneWalkChange}
            onSelectCoworker={handleSelectCoworker}
            onWalkReleaseFocus={handleWalkReleaseFocus}
            zoomRef={zoomRef}
          />
        </ErrorBoundary>
      </div>

      <StudioHUD
        stage={stage}
        momentum={momentum}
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
        navMode={navMode}
        pointerLocked={pointerLocked}
        onToggleFpv={() => handleToggleFpv()}
        atmosphere={atmosphere}
        onCycleAtmosphere={handleCycleAtmosphere}
        soundEnabled={soundEnabled}
        onToggleSound={handleToggleSound}
        minimapOpen={minimapOpen}
        onToggleMinimap={() => setMinimapOpen((o) => !o)}
        carryingCoffee={carryingCoffee}
        proximity={proximity}
        onTriggerProximity={handleTriggerProximity}
        playerPoseRef={playerPoseRef}
        petPosRef={petPosRef}
        maticPoseRef={maticPoseRef}
        onTeleport={handleMinimapTeleport}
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
        onReplySent={handleReplySent}
      />

      {toast && (
        <div className="studio-toast" role="status" aria-live="polite">
          {toast}
        </div>
      )}
    </div>
  );
};
