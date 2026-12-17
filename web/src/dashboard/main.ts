import { askCalls, pairAsks } from "./handoffs";
import { highlightCode, parseFrontmatter } from "./highlight";
import { logo } from "./lib";
import { md, mdHref, mdPage, mdPlain, mdSetNames } from "./markdown";
import { conversation, initNav } from "./nav";
export { inspectSkill } from "./skill-import";
import { relatedSkills, skillChange, skillDraft, takeSkillProposal } from "./skills";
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

// Guard boot so Node-based unit tests can import pure exports from the compiled ESM bundle
// without triggering DOM or router side effects.
if (typeof document !== "undefined" && typeof window !== "undefined") {
  initNav();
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
  relatedSkills,
  skillChange,
  skillDraft,
  takeSkillProposal,
};
