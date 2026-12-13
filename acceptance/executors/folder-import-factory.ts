import { randomUUID } from 'node:crypto';
import { mkdirSync, rmSync, writeFileSync } from 'node:fs';
import { dirname, resolve, sep } from 'node:path';
import type {
  ExecutorContext,
  ExecutorOutcome,
  InteractionAction,
  InteractionExecutorFactory,
  RawOf,
} from '@sageox/attest';

// The session half of the `folder-import` executor (executors/folder-import.ts registers it).
// Attest's built-in `web.setInputFiles` rejects `<input type="file" webkitdirectory>` and takes a
// single fixture file, so importing a coworker folder in New coworker needs CDP DOM.setFileInputFiles
// pointed at a staged directory inside the session. It is bundled into every session: framework
// imports are type-only.

export type FolderImportSelectPayload = {
  selector: string;
  folderName: string;
  files: Record<string, string>;
  label: string | null;
};
export type FolderImportSelectRaw = {
  selected: boolean;
  fileCount: number;
};
export type FolderImportAction = InteractionAction<'folder-import', 'select', FolderImportSelectPayload, FolderImportSelectRaw>;

interface CdpSession {
  send(method: string, params?: Record<string, unknown>): Promise<unknown>;
}
interface BrowserResource {
  readonly kind: 'browser';
  readonly dryRun: boolean;
  readonly page: unknown;
  readonly operations?: { run<T>(signal: AbortSignal, operation: () => Promise<T>): Promise<T> };
}

export type FolderImportConfig = Record<string, never>;

export const createFolderImportExecutor: InteractionExecutorFactory<FolderImportConfig, FolderImportAction> = (
  _config,
  resources,
) => {
  const browser = resources.require('browser') as unknown as BrowserResource;
  const staged: string[] = [];
  return {
    id: 'folder-import',
    async execute<A extends FolderImportAction>(action: A, ctx: ExecutorContext): Promise<ExecutorOutcome<RawOf<A>>> {
      const { selector, folderName, files, label } = action.payload;
      const subAction = { label: label ?? `Select folder ${folderName} on ${selector}` };
      const failed = (message: string): ExecutorOutcome<RawOf<A>> => ({
        status: 'failed',
        raw: { selected: false, fileCount: 0 } as RawOf<A>,
        diagnostics: [{ severity: 'error', code: 'tahoma.folder-import.unavailable', message }],
        subAction: { ...subAction, failureMessage: message },
      });

      if (browser.dryRun) return failed('folder-import.select needs a real browser; --dry-run has none');
      const cdp = (browser.page as { cdpSession?: CdpSession | null } | undefined)?.cdpSession;
      if (!cdp) {
        return failed('the session browser exposes no DevTools session to select a directory (executors/folder-import-factory.ts)');
      }
      if (!folderName || folderName === '.' || folderName === '..' || folderName.includes('/') || folderName.includes('\\')) {
        return failed(`invalid folderName "${folderName}"`);
      }

      const select = async () => {
        const root = resolve('/tmp', `attest-import-${randomUUID()}`);
        staged.push(root);
        const dirPath = resolve(root, folderName);
        mkdirSync(dirPath, { recursive: true });
        const entries = Object.entries(files);
        for (const [rel, content] of entries) {
          const target = resolve(dirPath, rel);
          if (!target.startsWith(dirPath + sep)) {
            throw new Error(`unsafe file path "${rel}" outside folder`);
          }
          mkdirSync(dirname(target), { recursive: true });
          writeFileSync(target, content, 'utf8');
        }
        const doc = (await cdp.send('DOM.getDocument')) as { root?: { nodeId?: number } };
        const rootNodeId = doc.root?.nodeId;
        if (!rootNodeId) throw new Error('DOM.getDocument returned no root nodeId');
        const found = (await cdp.send('DOM.querySelector', { nodeId: rootNodeId, selector })) as { nodeId?: number };
        if (!found.nodeId) throw new Error(`DOM.querySelector found no element matching "${selector}"`);
        await cdp.send('DOM.setFileInputFiles', { nodeId: found.nodeId, files: [dirPath] });
        return { selected: true, fileCount: entries.length };
      };

      try {
        const raw = await (browser.operations ? browser.operations.run(ctx.signal, select) : select());
        return { status: 'completed', raw: raw as RawOf<A>, subAction };
      } catch (error) {
        return failed(`selecting folder failed: ${error instanceof Error ? error.message : String(error)}`);
      }
    },
    dispose() {
      for (const dir of staged.splice(0)) rmSync(dir, { recursive: true, force: true });
    },
  };
};
