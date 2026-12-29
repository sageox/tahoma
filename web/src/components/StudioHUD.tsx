import React, { useEffect, useMemo, useRef, useState } from "react";
import {
  AlertCircle,
  ArrowLeft,
  ChevronDown,
  ChevronUp,
  CloudMoon,
  Coffee,
  ExternalLink,
  Flame,
  Footprints,
  Map as MapIcon,
  MessageSquare,
  Mic,
  MicOff,
  Minus,
  Phone,
  PhoneOff,
  Plus,
  Search,
  Send,
  Sun,
  Sunset,
  Trophy,
  Users,
  Volume2,
  VolumeX,
  X,
} from "lucide-react";
import { computeCoworkerProgression, type StudioMomentum } from "../data/gamification";
import { assignCoworkersToSeats, ZONES } from "../data/seats";
import type { ActiveVoiceCall } from "../hooks/useVoiceCall";
import { handleStudioUnauthorized } from "../lib/auth";
import type {
  DemoScale,
  NavigationMode,
  PlayerPose,
  ProximityInteraction,
  StageCoworker,
  StageResponse,
  StudioAtmosphere,
  ViewTargetId,
  ZoneId,
} from "../types";
import type { MaticPose } from "../scene/MaticRobot";
import { StudioMinimap } from "./StudioMinimap";

export interface StudioHUDProps {
  stage: StageResponse;
  momentum: StudioMomentum;
  mode: "live" | "demo";
  isShowingDemo: boolean;
  demoScale: DemoScale;
  liveReachable: boolean;
  onModeChange: (mode: "live" | "demo") => void;
  onDemoScaleChange: (scale: DemoScale) => void;
  activeView: ViewTargetId;
  onSelectView: (view: ViewTargetId) => void;
  navMode: NavigationMode;
  pointerLocked: boolean;
  onToggleFpv: () => void;
  atmosphere: StudioAtmosphere;
  onCycleAtmosphere: () => void;
  soundEnabled: boolean;
  onToggleSound: () => void;
  minimapOpen: boolean;
  onToggleMinimap: () => void;
  carryingCoffee: boolean;
  proximity: ProximityInteraction | null;
  onTriggerProximity: (secondary?: boolean) => void;
  playerPoseRef: React.MutableRefObject<PlayerPose>;
  petPosRef: React.MutableRefObject<[number, number]>;
  maticPoseRef: React.MutableRefObject<MaticPose>;
  onTeleport: (x: number, z: number) => void;
  selectedCoworker: StageCoworker | null;
  onSelectCoworker: (id: string) => void;
  onClearSelection: () => void;
  onZoom: (distanceFactor: number) => void;
  activeCall: ActiveVoiceCall | null;
  onStartCall: (id: string, name: string) => void;
  /** Coworker on a coffee run; one at a time. */
  coffeeRunId: string | null;
  onCoffeeRun: (id: string) => void;
  onToggleMute: () => void;
  onHangUp: () => void;
  onDismissCallError: () => void;
  onToast: (msg: string) => void;
  onReplySent: () => void;
}

type RosterFilter = "all" | "active" | "needs";

const ZONE_ORDER: ViewTargetId[] = ["loft", "cafe", "conservatory", "ops", "overview"];

// Each zoom button press moves the camera this many times closer to, or farther from, its target.
const ZOOM_STEP = 1.5;

function isComposing(event: KeyboardEvent): boolean {
  // Some input methods report 229 even after the browser clears isComposing.
  return event.isComposing || event.keyCode === 229;
}

function dotClass(cw: StageCoworker): string {
  if (cw.state === "paused") return "paused";
  if (cw.status_card?.light === "stuck") return "stuck";
  if (cw.status_card?.light === "waiting" || cw.activity_kind === "waiting") return "waiting";
  if (cw.state === "running") return "running";
  if (cw.state === "queued") return "queued";
  return "idle";
}

function needsPerson(cw: StageCoworker): boolean {
  return (
    cw.status_card?.light === "waiting" ||
    cw.status_card?.light === "stuck" ||
    cw.activity_kind === "waiting"
  );
}

function formatDuration(sec: number): string {
  const m = Math.floor(sec / 60);
  const s = sec % 60;
  return `${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
}

export const StudioHUD: React.FC<StudioHUDProps> = ({
  stage,
  momentum,
  mode,
  isShowingDemo,
  demoScale,
  liveReachable,
  onModeChange,
  onDemoScaleChange,
  activeView,
  onSelectView,
  navMode,
  pointerLocked,
  onToggleFpv,
  atmosphere,
  onCycleAtmosphere,
  soundEnabled,
  onToggleSound,
  minimapOpen,
  onToggleMinimap,
  carryingCoffee,
  proximity,
  onTriggerProximity,
  playerPoseRef,
  petPosRef,
  maticPoseRef,
  onTeleport,
  selectedCoworker,
  onSelectCoworker,
  onClearSelection,
  onZoom,
  activeCall,
  onStartCall,
  coffeeRunId,
  onCoffeeRun,
  onToggleMute,
  onHangUp,
  onDismissCallError,
  onToast,
  onReplySent,
}) => {
  const rosterButton = useRef<HTMLButtonElement>(null);
  const rosterSearch = useRef<HTMLInputElement>(null);
  const [rosterOpen, setRosterOpen] = useState(false);
  const [trophyOpen, setTrophyOpen] = useState(false);
  const [rosterQuery, setRosterQuery] = useState("");
  const [rosterFilter, setRosterFilter] = useState<RosterFilter>("all");
  const [replyOpen, setReplyOpen] = useState(false);
  const [replyText, setReplyText] = useState("");
  const [sending, setSending] = useState(false);
  const [needsCursor, setNeedsCursor] = useState(0);

  const selectedProg = useMemo(
    () => (selectedCoworker ? computeCoworkerProgression(selectedCoworker) : null),
    [selectedCoworker]
  );

  useEffect(() => {
    const openSearch = (event: KeyboardEvent) => {
      if (event.key !== "/" || event.metaKey || event.ctrlKey || event.altKey || isComposing(event)) return;
      const target = event.target;
      if (target instanceof HTMLElement && (target.matches("input, textarea") || target.isContentEditable)) return;
      event.preventDefault();
      setRosterOpen(true);
      requestAnimationFrame(() => rosterSearch.current?.select());
    };
    window.addEventListener("keydown", openSearch);
    return () => window.removeEventListener("keydown", openSearch);
  }, []);

  const placements = useMemo(
    () => assignCoworkersToSeats(stage.coworkers),
    [stage.coworkers]
  );

  const zoneByCoworkerId = useMemo(() => {
    const m = new Map<string, ZoneId>();
    for (const p of placements) m.set(p.coworker.id, p.seat.zone);
    return m;
  }, [placements]);

  const activeCount = useMemo(
    () => stage.coworkers.filter((c) => c.state === "running").length,
    [stage.coworkers]
  );

  const needingPerson = useMemo(
    () => stage.coworkers.filter(needsPerson),
    [stage.coworkers]
  );

  const groupedCoworkers = useMemo(() => {
    const groupNames = new Map<number, string>();
    for (const g of stage.groups || []) groupNames.set(g.id, g.name);

    const q = rosterQuery.trim().toLowerCase();
    const buckets = new Map<string, StageCoworker[]>();

    for (const cw of stage.coworkers) {
      if (rosterFilter === "active" && cw.state !== "running") continue;
      if (rosterFilter === "needs" && !needsPerson(cw)) continue;

      const groupLabel = groupNames.get(cw.group) || "Coworkers";
      const zone = zoneByCoworkerId.get(cw.id);
      const zoneLabel = zone ? ZONES[zone].label : "";

      if (q) {
        const hay = [
          cw.name,
          groupLabel,
          cw.doing,
          cw.activity,
          cw.status_card?.headline || "",
          zoneLabel,
        ]
          .join(" ")
          .toLowerCase();
        if (!hay.includes(q)) continue;
      }

      const list = buckets.get(groupLabel) || [];
      list.push(cw);
      buckets.set(groupLabel, list);
    }

    return Array.from(buckets.entries());
  }, [stage.coworkers, stage.groups, rosterQuery, rosterFilter, zoneByCoworkerId]);

  const focusCoworker = (id: string) => {
    setReplyOpen(false);
    setRosterOpen(false);
    onSelectCoworker(id);
  };

  const handleJumpNeeds = () => {
    if (needingPerson.length === 0) return;
    const target = needingPerson[needsCursor % needingPerson.length];
    setNeedsCursor((c) => c + 1);
    focusCoworker(target.id);
  };

  const cardConvId = selectedCoworker?.status_card?.conversation_id ?? 0;
  const replyConvId =
    cardConvId > 0 ? cardConvId : (selectedCoworker?.conversation_id ?? 0);
  const replyInSlack = Boolean(
    cardConvId > 0 && selectedCoworker?.status_card?.in_slack
  );

  const handleSendReply = async () => {
    if (!selectedCoworker || !replyText.trim() || sending) return;
    const text = replyText.trim();
    setSending(true);
    try {
      if (isShowingDemo) {
        setReplyText("");
        setReplyOpen(false);
        onToast(
          mode === "demo"
            ? `Demo preview — message queued for ${selectedCoworker.name}.`
            : "Waiting for live Tahoma connection — try again once connected."
        );
        return;
      }

      const payload =
        replyConvId > 0
          ? {
              conversation: replyConvId,
              text,
              slack: replyInSlack,
            }
          : { coworker: selectedCoworker.id, text };

      const res = await fetch("/api/chat", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        credentials: "same-origin",
        body: JSON.stringify(payload),
      });
      if (handleStudioUnauthorized(res, stage.auth)) {
        return;
      }
      if (!res.ok) {
        const msg = await res.text();
        throw new Error(msg || `HTTP ${res.status}`);
      }
      const data = (await res.json()) as { posted?: boolean };
      setReplyText("");
      setReplyOpen(false);
      onReplySent();
      onToast(
        data.posted
          ? `Sent to ${selectedCoworker.name} and posted in Slack.`
          : `Sent to ${selectedCoworker.name}.`
      );
    } catch (err) {
      onToast(
        `Couldn't send: ${err instanceof Error ? err.message : "request failed"}`
      );
    } finally {
      setSending(false);
    }
  };

  const isCallingSelected = Boolean(
    selectedCoworker && activeCall && !activeCall.error && activeCall.coworkerId === selectedCoworker.id
  );

  const threadHref = selectedCoworker
    ? replyConvId > 0
      ? `/conv/${replyConvId}`
      : `/c/${encodeURIComponent(selectedCoworker.id)}`
    : "/";

  const stageVersion = !isShowingDemo ? stage.tag || stage.version || stage.commit || "" : "";
  const stageVersionTitle = stage.tag
    ? stage.commit && stage.commit !== "unknown" && stage.commit !== stage.tag
      ? `Tahoma ${stage.tag} (${stage.commit})`
      : `Tahoma ${stage.tag}`
    : stage.commit
      ? `Tahoma commit ${stage.commit}`
      : stageVersion
        ? `Tahoma ${stageVersion}`
        : "";

  return (
    <div className="hud-layer">
      {/* ==================== TOP BAR ==================== */}
      <div className="hud-top">
        {/* Top-Left: Dashboard link, serif brand, active count, Live/Demo + 6/24 scale toggle */}
        <div className="hud-top-left">
          <a className="glass-pill glass-link brand-pill" href="/" aria-label="Tahoma Studio · Back to dashboard" title="Back to dashboard">
            <ArrowLeft size={16} />
            <img src="/logo.png" width="32" height="32" alt="" />
            <span className="brand-wordmark">
              Tah<span>oma</span> Studio
            </span>
            <span className="count-chip">
              <b>{activeCount}</b> active · {stage.coworkers.length}
            </span>
            {stageVersion && (
              <span className="version-chip" title={stageVersionTitle}>
                {stageVersion}
              </span>
            )}
          </a>

          <div className="seg-group" role="group" aria-label="Studio data mode">
            <button
              type="button"
              className={`seg-btn compact ${mode === "live" ? "active" : ""}`}
              aria-pressed={mode === "live"}
              onClick={() => onModeChange("live")}
              title={
                liveReachable
                  ? "Connected to live Tahoma coworkers"
                  : "Try reconnecting to /api/stage"
              }
            >
              Live
            </button>
            <button
              type="button"
              className={`seg-btn compact ${mode === "demo" ? "active" : ""}`}
              aria-pressed={mode === "demo"}
              onClick={() => onModeChange("demo")}
              title="Preview bustling studio with demo coworkers and live handoffs"
            >
              Demo
            </button>
          </div>

          {mode === "demo" && (
            <div className="seg-group" role="group" aria-label="Demo team size">
              {([6, 24] as const).map((sz) => (
                <button
                  key={sz}
                  type="button"
                  className={`seg-btn compact ${demoScale === sz ? "active" : ""}`}
                  aria-pressed={demoScale === sz}
                  onClick={() => onDemoScaleChange(sz)}
                  title={`Preview ${sz} coworkers in studio`}
                >
                  {sz}
                </button>
              ))}
            </div>
          )}
        </div>

        {/* Top-Center: Zone navigation pills + pulsing "Needs a person" button */}
        <div className="hud-top-center">
          <div className="seg-group" role="navigation" aria-label="Studio zones">
            {ZONE_ORDER.map((viewId) => {
              const label = viewId === "overview" ? "Overview" : ZONES[viewId].label;
              const isZoneActive = activeView === viewId && !selectedCoworker && navMode === "explore";
              return (
                <button
                  key={viewId}
                  aria-pressed={isZoneActive}
                  type="button"
                  className={`seg-btn ${isZoneActive ? "active" : ""}`}
                  onClick={() => {
                    setReplyOpen(false);
                    onSelectView(viewId);
                  }}
                >
                  {label}
                </button>
              );
            })}
          </div>

          <button
            type="button"
            className={`fpv-pill ${navMode === "fpv" ? "active" : ""}`}
            aria-pressed={navMode === "fpv"}
            onClick={onToggleFpv}
            title="Walk around the studio in First-Person mode (F)"
          >
            <Footprints size={14} />
            {navMode === "fpv" ? "Exit Walk" : "Walk In"}
          </button>

          <div className="seg-group" role="group" aria-label="Studio ambiance and map">
            <button
              type="button"
              className="seg-btn compact"
              onClick={onCycleAtmosphere}
              title={`Atmosphere: ${atmosphere === "morning" ? "Morning Sun" : atmosphere === "golden" ? "Golden Hour" : "Rainy Night"} (click to switch)`}
            >
              {atmosphere === "morning" ? (
                <Sun size={13} />
              ) : atmosphere === "golden" ? (
                <Sunset size={13} />
              ) : (
                <CloudMoon size={13} />
              )}
              {atmosphere === "morning" ? "Morning" : atmosphere === "golden" ? "Golden" : "Night"}
            </button>
            <button
              type="button"
              className={`seg-btn compact ${soundEnabled ? "active" : ""}`}
              aria-pressed={soundEnabled}
              aria-label={soundEnabled ? "Mute studio audio" : "Enable spatial studio audio"}
              title={soundEnabled ? "Mute spatial audio" : "Enable spatial studio audio"}
              onClick={onToggleSound}
            >
              {soundEnabled ? <Volume2 size={13} /> : <VolumeX size={13} />}
            </button>
            <button
              type="button"
              className={`seg-btn compact ${minimapOpen ? "active" : ""}`}
              aria-pressed={minimapOpen}
              aria-label="Toggle studio mini-map"
              title="Toggle studio mini-map (M)"
              onClick={onToggleMinimap}
            >
              <MapIcon size={13} />
            </button>
          </div>

          {needingPerson.length > 0 && (
            <button
              type="button"
              className="needs-pill"
              onClick={handleJumpNeeds}
              title="Walk over to a coworker waiting for a person"
            >
              <AlertCircle size={14} />
              Needs a person ({needingPerson.length})
            </button>
          )}
        </div>

        {/* Top-Right: Studio Momentum Trophies + Collapsible Searchable Coworker Roster */}
        <div
          className="hud-top-right"
          onKeyDown={(e) => {
            if (e.key === "Escape" && (rosterOpen || trophyOpen)) {
              e.stopPropagation();
              if (isComposing(e.nativeEvent)) return;
              setRosterOpen(false);
              setTrophyOpen(false);
              rosterButton.current?.focus();
            }
          }}
        >
          <button
            type="button"
            className={`glass-pill trophy-btn ${trophyOpen ? "active" : ""}`}
            aria-expanded={trophyOpen}
            title={`Studio Momentum: ${momentum.label} (${momentum.score} pts) · ${momentum.unlockedCount}/${momentum.milestones.length} milestones`}
            onClick={() => {
              setTrophyOpen((o) => !o);
              setRosterOpen(false);
            }}
          >
            <Trophy size={13} className="trophy-icon" />
            <span>{momentum.score}</span>
            <span className="trophy-frac">
              {momentum.unlockedCount}/{momentum.milestones.length}
            </span>
          </button>

          {trophyOpen && (
            <div className="trophy-panel" role="region" aria-label="Studio momentum and milestones">
              <div className="trophy-head">
                <div>
                  <div className="trophy-title">{momentum.label}</div>
                  <div className="trophy-sub">
                    {momentum.totalRuns24h} runs · ${momentum.totalCost24h.toFixed(2)} (24h)
                  </div>
                </div>
                <span className="trophy-score-pill">{momentum.score} pts</span>
              </div>
              <div className="trophy-bar">
                <div className="trophy-bar-fill" style={{ width: `${momentum.score}%` }} />
              </div>
              <div className="trophy-list">
                {momentum.milestones.map((m) => (
                  <div key={m.id} className={`trophy-row ${m.unlocked ? "unlocked" : ""}`}>
                    <span className="trophy-dot" style={{ background: m.unlocked ? m.accent : "#5b6570" }} />
                    <div className="trophy-meta">
                      <div className="trophy-name">{m.title}</div>
                      <div className="trophy-detail">{m.detail}</div>
                    </div>
                    <span className="trophy-check">{m.unlocked ? "Unlocked" : "Locked"}</span>
                  </div>
                ))}
              </div>
            </div>
          )}

          <button
            ref={rosterButton}
            type="button"
            className="glass-pill roster-btn"
            aria-expanded={rosterOpen}
            aria-keyshortcuts="/"
            onClick={() => {
              setRosterOpen((o) => !o);
              setTrophyOpen(false);
            }}
          >
            <Users size={14} />
            Coworkers ({stage.coworkers.length})
            {rosterOpen ? <ChevronUp size={14} /> : <ChevronDown size={14} />}
          </button>

          {rosterOpen && (
            <div className="roster-panel" role="region" aria-label="Studio coworkers">
              {/* Sticky Search + Quick Filter Bar for 20-30 agents */}
              <div className="roster-controls">
                <div className="roster-search-wrap">
                  <Search size={13} className="roster-search-icon" />
                  <input
                    type="text"
                    className="roster-search-input"
                    placeholder="Search name, group, task…"
                    value={rosterQuery}
                    onChange={(e) => setRosterQuery(e.target.value)}
                    ref={rosterSearch}
                    aria-label="Filter coworkers"
                    onKeyDown={(e) => {
                      if (e.key !== "Enter" || isComposing(e.nativeEvent)) return;
                      const first = groupedCoworkers[0]?.[1][0];
                      if (!first) return;
                      e.preventDefault();
                      focusCoworker(first.id);
                      rosterButton.current?.focus();
                    }}
                  />
                  {rosterQuery && (
                    <button
                      type="button"
                      className="roster-search-clear"
                      aria-label="Clear search"
                      onClick={() => setRosterQuery("")}
                    >
                      <X size={12} />
                    </button>
                  )}
                </div>

                <div className="roster-filter-row" role="group" aria-label="Filter by state">
                  <button
                    type="button"
                    className={`roster-chip ${rosterFilter === "all" ? "active" : ""}`}
                    onClick={() => setRosterFilter("all")}
                  >
                    All ({stage.coworkers.length})
                  </button>
                  <button
                    type="button"
                    className={`roster-chip ${rosterFilter === "active" ? "active" : ""}`}
                    onClick={() => setRosterFilter("active")}
                  >
                    Active ({activeCount})
                  </button>
                  <button
                    type="button"
                    className={`roster-chip warn ${rosterFilter === "needs" ? "active" : ""}`}
                    onClick={() => setRosterFilter("needs")}
                  >
                    Needs person ({needingPerson.length})
                  </button>
                </div>
              </div>

              <div className="roster-list">
                {groupedCoworkers.length === 0 ? (
                  <div className="roster-empty">No coworkers match this filter.</div>
                ) : (
                  groupedCoworkers.map(([groupLabel, list]) => (
                    <div key={groupLabel}>
                      <div className="roster-group-title">
                        <span>{groupLabel}</span>
                        <span className="roster-group-count">{list.length}</span>
                      </div>
                      {list.map((cw) => {
                        const zone = zoneByCoworkerId.get(cw.id);
                        const isSel = selectedCoworker?.id === cw.id;
                        const isCallingThis =
                          Boolean(activeCall && !activeCall.error && activeCall.coworkerId === cw.id);
                        const canCall = isShowingDemo || stage.voice;
                        return (
                          <div key={cw.id} className={`roster-row ${isSel ? "selected" : ""}`}>
                            <button
                              type="button"
                              className="roster-item"
                              onClick={() => focusCoworker(cw.id)}
                            >
                              <span className={`status-dot ${dotClass(cw)}`} />
                              <div className="roster-meta">
                                <div className="roster-name-row">
                                  <span className="roster-name">{cw.name}</span>
                                  {zone && (
                                    <span className="roster-zone">{ZONES[zone].label}</span>
                                  )}
                                </div>
                                <div className="roster-doing">
                                  {isCallingThis
                                    ? activeCall?.phase === "ringing"
                                      ? "Ringing…"
                                      : "On call"
                                    : cw.status_card?.headline || cw.doing || cw.state}
                                </div>
                              </div>
                            </button>
                            {canCall && (
                              <button
                                type="button"
                                className={`roster-call-btn ${isCallingThis ? "active" : ""}`}
                                title={isCallingThis ? `Hang up with ${cw.name}` : `Call ${cw.name}`}
                                aria-label={isCallingThis ? `Hang up with ${cw.name}` : `Call ${cw.name}`}
                                onClick={() => {
                                  setReplyOpen(false);
                                  setRosterOpen(false);
                                  if (isCallingThis) {
                                    onHangUp();
                                  } else {
                                    onStartCall(cw.id, cw.name);
                                  }
                                }}
                              >
                                {isCallingThis ? <PhoneOff size={13} /> : <Phone size={13} />}
                              </button>
                            )}
                          </div>
                        );
                      })}
                    </div>
                  ))
                )}
              </div>
            </div>
          )}
        </div>
      </div>

      {/* ==================== FPV RETICLE & CONTEXTUAL PROXIMITY PROMPT ==================== */}
      {navMode === "fpv" && (
        <div
          className={`fpv-crosshair ${pointerLocked ? "locked" : ""} ${proximity ? "near" : ""}`}
          aria-hidden="true"
        />
      )}

      {carryingCoffee && navMode === "fpv" && (
        <div className="carry-chip" role="status">
          <Coffee size={14} />
          Carrying fresh espresso · walk up to any desk &amp; press <b>E</b> to serve
        </div>
      )}

      {proximity && !selectedCoworker && (
        <div className={`proximity-card ${proximity.urgent ? "urgent" : ""}`} role="region" aria-label="Nearby interaction">
          <div className="proximity-meta">
            <div className="proximity-title">{proximity.title}</div>
            <div className="proximity-sub">{proximity.subtitle}</div>
          </div>
          <div className="proximity-actions">
            <button
              type="button"
              className="proximity-btn primary"
              onClick={() => onTriggerProximity(false)}
            >
              <kbd>E</kbd>
              {proximity.primaryLabel}
            </button>
            {proximity.secondaryLabel && (stage.voice || isShowingDemo) && (
              <button
                type="button"
                className="proximity-btn"
                onClick={() => onTriggerProximity(true)}
              >
                <kbd>V</kbd>
                {proximity.secondaryLabel}
              </button>
            )}
          </div>
        </div>
      )}

      {/* ==================== BOTTOM BAR ==================== */}
      <div className="hud-bottom">
        <div className="hud-bottom-left-col">
          {minimapOpen && (
            <StudioMinimap
              stage={stage}
              selectedCoworkerId={selectedCoworker?.id ?? null}
              playerPoseRef={playerPoseRef}
              petPosRef={petPosRef}
              maticPoseRef={maticPoseRef}
              onTeleport={onTeleport}
            />
          )}
          <div className="hud-bottom-left">
            {navMode === "explore" && (
              <div className="seg-group" role="group" aria-label="Zoom">
                <button
                  type="button"
                  className="seg-btn"
                  aria-label="Zoom out"
                  title="Zoom out"
                  onClick={() => onZoom(ZOOM_STEP)}
                >
                  <Minus size={14} />
                </button>
                <button
                  type="button"
                  className="seg-btn"
                  aria-label="Zoom in"
                  title="Zoom in"
                  onClick={() => onZoom(1 / ZOOM_STEP)}
                >
                  <Plus size={14} />
                </button>
              </div>
            )}
            <div className="controls-hint">
              {navMode === "fpv"
                ? pointerLocked
                  ? "Mouse to look · WASD walk · Shift brisk · E interact · Esc unlock"
                  : "Click canvas for mouse-look (or drag) · WASD walk · E interact · F exit"
                : "Click to walk · Drag to look · WASD move · F walk-in FPV · / search"}
            </div>
          </div>
        </div>

        <div className="focus-dock">
          {/* Active WebRTC Voice Call Card */}
          {activeCall && (
            <div className="inline-card" role="region" aria-label="Voice call">
              <div className="inline-card-head">
                <div className="inline-card-title">
                  <span
                    className={`status-dot ${activeCall.error ? "stuck" : "running"}`}
                  />
                  <span>{activeCall.status}</span>
                </div>
                {!activeCall.error && (
                  <span className="call-time">
                    {formatDuration(activeCall.elapsedSec)}
                  </span>
                )}
              </div>

              {activeCall.error ? (
                <div className="inline-card-context needs">{activeCall.error}</div>
              ) : (
                <div className="call-captions" aria-live="polite">
                  {activeCall.captions.length === 0 ? (
                    <span style={{ opacity: 0.65 }}>
                      Listening… speak naturally to talk with {activeCall.coworkerName}.
                    </span>
                  ) : (
                    activeCall.captions.map((c, idx) => (
                      <div key={idx}>
                        <b>{c.who}:</b> {c.text.trim()}
                      </div>
                    ))
                  )}
                </div>
              )}

              <div className="inline-card-foot">
                <span className="reply-meta">
                  {activeCall.isDemo
                    ? activeCall.phase === "ringing"
                      ? "Preview call · Ringing…"
                      : activeCall.isSpeaking
                        ? "Preview call · Speaking"
                        : "Preview call · Connected"
                    : activeCall.isSpeaking
                      ? "WebRTC voice · Speaking"
                      : "WebRTC voice"}
                </span>
                <div style={{ display: "flex", gap: 6 }}>
                  {activeCall.error ? (
                    <button
                      type="button"
                      className="pill-action"
                      onClick={onDismissCallError}
                    >
                      Close
                    </button>
                  ) : (
                    <>
                      <button
                        type="button"
                        className="pill-action"
                        onClick={onToggleMute}
                      >
                        {activeCall.muted ? <Mic size={13} /> : <MicOff size={13} />}
                        {activeCall.muted ? "Unmute" : "Mute"}
                      </button>
                      <button
                        type="button"
                        className="pill-action danger"
                        onClick={onHangUp}
                      >
                        <PhoneOff size={13} />
                        Hang up
                      </button>
                    </>
                  )}
                </div>
              </div>
            </div>
          )}

          {/* Inline Reply Composer when expanded */}
          {selectedCoworker && replyOpen && (
            <div className="inline-card" role="region" aria-label="Reply to coworker">
              <div className="inline-card-head">
                <div className="inline-card-title">
                  <span className={`status-dot ${dotClass(selectedCoworker)}`} />
                  Reply to {selectedCoworker.name}
                </div>
                <button
                  type="button"
                  className="pill-action icon-only"
                  aria-label="Close reply box"
                  onClick={() => setReplyOpen(false)}
                >
                  <X size={14} />
                </button>
              </div>

              {(selectedCoworker.status_card?.needs ||
                selectedCoworker.status_card?.headline) && (
                <div
                  className={`inline-card-context ${
                    selectedCoworker.status_card?.needs ? "needs" : ""
                  }`}
                >
                  {selectedCoworker.status_card?.needs
                    ? `Needs: ${selectedCoworker.status_card.needs}`
                    : selectedCoworker.status_card?.headline}
                </div>
              )}

              <textarea
                className="reply-textarea"
                placeholder={`Write a message to ${selectedCoworker.name}…`}
                value={replyText}
                onChange={(e) => setReplyText(e.target.value)}
                onKeyDown={(e) => {
                  if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
                    e.preventDefault();
                    void handleSendReply();
                  }
                }}
                autoFocus
              />

              <div className="inline-card-foot">
                <span className="reply-meta">
                  {replyInSlack
                    ? `Posts to ${selectedCoworker.status_card?.slack_where || "Slack"} · ⌘↵`
                    : "⌘↵ to send"}
                </span>
                <button
                  type="button"
                  className="pill-action primary"
                  disabled={sending || !replyText.trim()}
                  onClick={() => void handleSendReply()}
                >
                  <Send size={13} />
                  {sending ? "Sending…" : "Send"}
                </button>
              </div>
            </div>
          )}

          {/* Bottom-Right Focused Coworker Pill */}
          {selectedCoworker && (
            <div className="focus-pill" role="region" aria-label="Focused coworker">
              <span className={`status-dot ${dotClass(selectedCoworker)}`} />
              <span className="focus-name">{selectedCoworker.name}</span>
              {selectedProg && (
                <span className={`tier-chip ${selectedProg.onFire ? "fire" : ""}`} title={`${selectedProg.xp} XP · ${selectedCoworker.runs_24h} runs today`}>
                  {selectedProg.onFire && <Flame size={11} />}
                  Lv.{selectedProg.level} {selectedProg.tierLabel}
                </span>
              )}
              <span className="focus-sep">·</span>
              <span className="focus-doing">
                {selectedCoworker.doing || selectedCoworker.state}
              </span>

              <button
                type="button"
                className={`pill-action ${replyOpen ? "primary" : ""}`}
                onClick={() => setReplyOpen((o) => !o)}
              >
                <MessageSquare size={13} />
                Reply
              </button>

              {(stage.voice || isShowingDemo) && (
                <button
                  type="button"
                  className={`pill-action ${isCallingSelected ? "danger" : "call-cta"}`}
                  onClick={() => {
                    if (isCallingSelected) {
                      onHangUp();
                      return;
                    }
                    void onStartCall(selectedCoworker.id, selectedCoworker.name);
                  }}
                >
                  {isCallingSelected ? <PhoneOff size={13} /> : <Phone size={13} />}
                  {isCallingSelected ? "Hang up" : "Call"}
                </button>
              )}

              <button
                type="button"
                className="pill-action"
                disabled={coffeeRunId !== null || isCallingSelected}
                title={
                  coffeeRunId !== null && coffeeRunId !== selectedCoworker.id
                    ? `${stage.coworkers.find((c) => c.id === coffeeRunId)?.name ?? "Someone"} is at the coffee machine`
                    : `${selectedCoworker.name} walks to the café for a coffee`
                }
                onClick={() => onCoffeeRun(selectedCoworker.id)}
              >
                <Coffee size={13} />
                {coffeeRunId === selectedCoworker.id ? "Getting coffee…" : "Coffee"}
              </button>

              <a
                className="pill-action"
                href={threadHref}
                onClick={(e) => {
                  if (isShowingDemo) {
                    e.preventDefault();
                    onToast(
                      mode === "demo"
                        ? "Switch to Live mode to open real conversation threads."
                        : "Waiting for live Tahoma connection."
                    );
                  }
                }}
              >
                Thread
                <ExternalLink size={12} />
              </a>

              <button
                type="button"
                className="pill-action icon-only"
                title="Step back (Esc)"
                aria-label="Unfocus coworker"
                onClick={() => {
                  setReplyOpen(false);
                  onClearSelection();
                }}
              >
                <X size={14} />
              </button>
            </div>
          )}
        </div>
      </div>
    </div>
  );
};
