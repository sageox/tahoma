import { defineExecutor } from '@sageox/attest';
import type {
  DialogArmAction,
  DialogArmPayload,
  DialogConfig,
  DialogConsumeAction,
  DialogConsumePayload,
} from './dialog-factory.js';

// Host half of the `dialog` executor: what attest.server.ts registers.
const defaults: DialogConfig = {};

export const dialogExecutor = defineExecutor({
  id: 'dialog',
  defaults,
  evidence: {},
  actions: {
    arm: (payload: DialogArmPayload): DialogArmAction => ({ executor: 'dialog', kind: 'arm', payload }),
    consume: (payload: DialogConsumePayload): DialogConsumeAction => ({ executor: 'dialog', kind: 'consume', payload }),
  },
  runtime: { module: './executors/dialog-factory.js', exportName: 'createDialogExecutor' },
});
