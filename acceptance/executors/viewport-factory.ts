import type {
  ExecutorContext,
  ExecutorOutcome,
  InteractionAction,
  InteractionExecutorFactory,
  RawOf,
} from '@sageox/attest';

// The session half of the `viewport` executor (executors/viewport.ts registers it). Attest's web
// executor has no action that sizes the page, and the dashboard's phone layout is a CSS width
// (style.css, max-width:760px), so "on a phone" needs the session's own browser page resized.
// This is that one call, made on the page the web executor drives, through the same browser
// queue, so no web action can interleave with it. It is bundled into every session: framework
// imports are type-only.

export type ViewportPayload = {
  width: number;
  height: number;
  /** Emulate a touch phone (mobile meta viewport, overlay scrollbars), not only a narrow window. */
  mobile: boolean;
  label: string | null;
};
/** `width` is what the page itself reports afterwards (window.innerWidth), null when unread. */
export type ViewportRaw = { applied: boolean; width: number | null };
export type ViewportAction = InteractionAction<'viewport', 'set', ViewportPayload, ViewportRaw>;

// The browser resource is brand-only in Attest's public types; these are the members used.
// `page.cdpSession` is the page's own DevTools session, the one the web executor's screencast
// and dialog recorder use (checked through 0.4.0 guest, stagehand-launch.ts).
interface CdpSession {
  send(method: string, params?: Record<string, unknown>): Promise<unknown>;
}
interface BrowserResource {
  readonly kind: 'browser';
  readonly dryRun: boolean;
  readonly page: unknown;
  readonly operations?: { run<T>(signal: AbortSignal, operation: () => Promise<T>): Promise<T> };
}

export type ViewportConfig = Record<string, never>;

export const createViewportExecutor: InteractionExecutorFactory<ViewportConfig, ViewportAction> = (
  _config,
  resources,
) => {
  const browser = resources.require('browser') as unknown as BrowserResource;
  return {
    id: 'viewport',
    async execute<A extends ViewportAction>(action: A, ctx: ExecutorContext): Promise<ExecutorOutcome<RawOf<A>>> {
      const { width, height, mobile, label } = action.payload;
      const subAction = { label: label ?? `Size the page ${width}x${height}${mobile ? ' (phone)' : ''}` };
      const failed = (message: string): ExecutorOutcome<RawOf<A>> => ({
        status: 'failed',
        raw: { applied: false, width: null } as RawOf<A>,
        diagnostics: [{ severity: 'error', code: 'tahoma.viewport.unavailable', message }],
        subAction: { ...subAction, failureMessage: message },
      });
      if (browser.dryRun) return failed('viewport.set needs a real browser; --dry-run has none');
      const cdp = (browser.page as { cdpSession?: CdpSession | null }).cdpSession;
      if (!cdp) {
        return failed(
          'the session browser exposes no DevTools session to resize its page; this Attest version may have moved it (executors/viewport-factory.ts)',
        );
      }
      const resize = async () => {
        await cdp.send('Emulation.setDeviceMetricsOverride', { width, height, deviceScaleFactor: 1, mobile });
        const read = (await cdp.send('Runtime.evaluate', { expression: 'window.innerWidth', returnByValue: true })) as {
          result?: { value?: unknown };
        };
        return typeof read.result?.value === 'number' ? read.result.value : null;
      };
      try {
        const seen = await (browser.operations ? browser.operations.run(ctx.signal, resize) : resize());
        return {
          status: 'completed',
          raw: { applied: seen === width, width: seen } as RawOf<A>,
          subAction,
        };
      } catch (error) {
        return failed(`resizing the page failed: ${error instanceof Error ? error.message : String(error)}`);
      }
    },
  };
};
