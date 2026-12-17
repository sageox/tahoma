import { initTooltip } from "./analytics";
import { hangUp, muteCall } from "./call";
import {
  answerApproval,
  askCalls,
  cancelRun,
  conversation,
  loadChange,
  pairAsks,
  saveSecret,
} from "./conversation";
import { highlightCode, parseFrontmatter } from "./highlight";
import { logo } from "./lib";
import { md, mdHref, mdPage, mdPlain, mdSetNames } from "./markdown";
import { initNav } from "./nav";
import { skillDraft } from "./skills";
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
    muteCall,
    hangUp,
    cancelRun,
    answerApproval,
    saveSecret,
    loadChange,
  });

  initTooltip();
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
  serviceName,
  setupRisk,
  skillDraft,
};
