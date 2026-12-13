import { defineExecutor } from '@sageox/attest';
import type { FolderImportAction, FolderImportConfig, FolderImportSelectPayload } from './folder-import-factory.js';

// Host half of the `folder-import` executor: what attest.server.ts registers.
const defaults: FolderImportConfig = {};

export const folderImportExecutor = defineExecutor({
  id: 'folder-import',
  defaults,
  evidence: {},
  actions: {
    select: (payload: FolderImportSelectPayload): FolderImportAction => ({ executor: 'folder-import', kind: 'select', payload }),
  },
  runtime: { module: './executors/folder-import-factory.js', exportName: 'createFolderImportExecutor' },
});
