import { defineExecutor } from '@sageox/attest';
import type { ViewportAction, ViewportConfig, ViewportPayload } from './viewport-factory.js';

// Host half of the `viewport` executor: what attest.server.ts registers. It never travels into a
// session; the factory module it names does (viewport-factory.ts says why the executor exists).
const defaults: ViewportConfig = {};

export const viewportExecutor = defineExecutor({
  id: 'viewport',
  defaults,
  evidence: {},
  actions: {
    set: (payload: ViewportPayload): ViewportAction => ({ executor: 'viewport', kind: 'set', payload }),
  },
  runtime: { module: './executors/viewport-factory.js', exportName: 'createViewportExecutor' },
});
