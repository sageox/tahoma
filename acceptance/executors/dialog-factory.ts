import type { ExecutorContext, ExecutorOutcome, InteractionAction, InteractionExecutorFactory, RawOf } from '@sageox/attest';

// The session half of the `dialog` executor (executors/dialog.ts registers it). Attest's built-in
// `recordDialogs` closes every confirm as "no", whereas scenarios need to control confirm()
// acceptance or dismissal per interaction and read its prompt message. Do NOT pair with
// `recordDialogs: true` on goto. It is bundled into every session: framework imports are type-only.

export type DialogArmPayload = { accept: boolean; label: string | null };
export type DialogConsumePayload = { label: string | null };
export type DialogArmRaw = { armed: boolean };
export type DialogConsumeRaw = { opened: boolean; type: string | null; message: string | null };
export type DialogArmAction = InteractionAction<'dialog', 'arm', DialogArmPayload, DialogArmRaw>;
export type DialogConsumeAction = InteractionAction<'dialog', 'consume', DialogConsumePayload, DialogConsumeRaw>;
export type DialogAction = DialogArmAction | DialogConsumeAction;

interface DialogOpeningParams {
  type?: unknown;
  message?: unknown;
}
interface CdpSession {
  send(method: string, params?: Record<string, unknown>): Promise<unknown>;
  on(event: string, handler: (params: DialogOpeningParams) => void): void;
  off?(event: string, handler: (params: DialogOpeningParams) => void): void;
}
interface BrowserResource {
  readonly kind: 'browser';
  readonly dryRun: boolean;
  readonly page: unknown;
  readonly operations?: { run<T>(signal: AbortSignal, operation: () => Promise<T>): Promise<T> };
}

export type DialogConfig = Record<string, never>;

const emptyRaw: DialogConsumeRaw = { opened: false, type: null, message: null };

export const createDialogExecutor: InteractionExecutorFactory<DialogConfig, DialogAction> = (_config, resources) => {
  const browser = resources.require('browser') as unknown as BrowserResource;
  let activeHandler: ((params: DialogOpeningParams) => void) | null = null;
  let captured: DialogConsumeRaw = { ...emptyRaw };

  const cdpSession = (): CdpSession | null =>
    ((browser.page as { cdpSession?: CdpSession | null } | undefined)?.cdpSession) ?? null;

  const clearListener = (cdp: CdpSession) => {
    if (activeHandler) {
      cdp.off?.('Page.javascriptDialogOpening', activeHandler);
      activeHandler = null;
    }
  };

  return {
    id: 'dialog',
    async execute<A extends DialogAction>(action: A, ctx: ExecutorContext): Promise<ExecutorOutcome<RawOf<A>>> {
      const label =
        action.payload.label ??
        (action.kind === 'arm'
          ? `Arm dialog handler (${action.payload.accept ? 'accept' : 'dismiss'})`
          : 'Consume captured dialog');
      const subAction = { label };
      const failRaw = (action.kind === 'arm' ? { armed: false } : { ...emptyRaw }) as RawOf<A>;
      const failed = (message: string): ExecutorOutcome<RawOf<A>> => ({
        status: 'failed',
        raw: failRaw,
        diagnostics: [{ severity: 'error', code: 'tahoma.dialog.unavailable', message }],
        subAction: { ...subAction, failureMessage: message },
      });

      if (browser.dryRun) return failed(`dialog.${action.kind} needs a real browser; --dry-run has none`);
      const cdp = cdpSession();
      if (!cdp) return failed('the session browser exposes no DevTools session for dialog control (executors/dialog-factory.ts)');

      const run = async (): Promise<RawOf<A>> => {
        if (action.kind === 'arm') {
          clearListener(cdp);
          captured = { ...emptyRaw };
          const accept = action.payload.accept;
          const handler = (params: DialogOpeningParams) => {
            if (activeHandler !== handler) return;
            clearListener(cdp);
            captured = {
              opened: true,
              type: typeof params.type === 'string' ? params.type : null,
              message: typeof params.message === 'string' ? params.message : null,
            };
            void cdp.send('Page.handleJavaScriptDialog', { accept }).catch(() => undefined);
          };
          activeHandler = handler;
          cdp.on('Page.javascriptDialogOpening', handler);
          try {
            await cdp.send('Page.enable');
          } catch (error) {
            clearListener(cdp);
            throw error;
          }
          return { armed: true } as RawOf<A>;
        }
        clearListener(cdp);
        const result = { ...captured };
        captured = { ...emptyRaw };
        return result as RawOf<A>;
      };

      try {
        const raw = await (browser.operations ? browser.operations.run(ctx.signal, run) : run());
        return { status: 'completed', raw, subAction };
      } catch (error) {
        return failed(`dialog.${action.kind} failed: ${error instanceof Error ? error.message : String(error)}`);
      }
    },
    dispose() {
      const cdp = cdpSession();
      if (cdp) clearListener(cdp);
    },
  };
};
