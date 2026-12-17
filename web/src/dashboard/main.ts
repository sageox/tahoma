import { initTooltip } from "./analytics";
import { hangUp, muteCall, startCall } from "./call";
import {
  answerApproval,
  askCalls,
  cancelRun,
  conversation,
  loadChange,
  pairAsks,
  saveSecret,
} from "./conversation";
import {
  askRoot,
  createApp,
  deleteCoworker,
  markTailnetDeviceGone,
  newCoworker,
  pause,
  renameCoworker,
  replaceSandbox,
  restartSandbox,
  revise,
  revokeGrant,
  rollback,
  sched,
  setSecret,
  startChat,
} from "./coworker";
import { fold, groupDialog, initGroupDrag, moveToGroup } from "./groups";
import { highlightCode, parseFrontmatter } from "./highlight";
import { initLib, logo } from "./lib";
import { md, mdHref, mdPage, mdPlain, mdSetNames } from "./markdown";
import { go, initNav, nav, setNavigation } from "./nav";
import { reviewFlag } from "./runs";
import { setRecording } from "./settings";
import { relatedSkills, skillDraft, skillPicker } from "./skills";
import { pickTheme } from "./theme";
import {
  choiceRisk,
  configNote,
  connectionWords,
  createConfirm,
  cronWords,
  formKeyProblem,
  imageRisk,
  importAfter,
  importedImageWarns,
  nameHTML,
  nextRunWords,
  plainName,
  plainTitle,
  readTahomaJSON,
  serviceName,
  setupRisk,
} from "./words";

function boot(): void {
  Object.assign(window, {
    setNavigation,
    groupDialog,
    newCoworker,
    pickTheme,
    go,
    nav,
    fold,
    moveToGroup,
    startCall,
    muteCall,
    hangUp,
    setRecording,
    reviewFlag,
    cancelRun,
    answerApproval,
    saveSecret,
    loadChange,
    renameCoworker,
    pause,
    deleteCoworker,
    startChat,
    revise,
    rollback,
    sched,
    revokeGrant,
    setSecret,
    createApp,
    askRoot,
    markTailnetDeviceGone,
    replaceSandbox,
    restartSandbox,
  });

  initLib();
  initTooltip();
  initGroupDrag();
  initNav();
}

// Guard boot so Node-based unit tests can import pure exports from the compiled ESM bundle
// without triggering DOM or router side effects.
if (typeof document !== "undefined" && typeof window !== "undefined") {
  boot();
}

export {
  askCalls,
  choiceRisk,
  configNote,
  connectionWords,
  conversation,
  createConfirm,
  cronWords,
  formKeyProblem,
  highlightCode,
  imageRisk,
  importAfter,
  importedImageWarns,
  logo,
  md,
  mdHref,
  mdPage,
  mdPlain,
  mdSetNames,
  nameHTML,
  nextRunWords,
  pairAsks,
  parseFrontmatter,
  plainName,
  plainTitle,
  readTahomaJSON,
  relatedSkills,
  serviceName,
  setupRisk,
  skillDraft,
  skillPicker,
};
