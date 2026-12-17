/// <reference lib="es2024.promise" />

import { AsyncLocalStorage } from 'node:async_hooks';
import type { RequestId } from '@modelcontextprotocol/sdk/types.js';

export interface RateSnapshot {
  limit: number;
  remaining: number;
  resetAtMs: number;
  retryAfterMs?: number;
}

type FinishAdmission = (snapshot?: RateSnapshot) => void;

export class HttpRateFeedback {
  snapshot?: RateSnapshot;
  retryAfterMs?: number;
  private pending = 0;
  private resolve?: () => void;

  track(): FinishAdmission {
    this.pending++;
    let finished = false;
    return (snapshot) => {
      if (snapshot) {
        // A batch has one HTTP response. Report the latest check and keep
        // Retry-After from the latest refusal, if any.
        this.snapshot = snapshot;
        if (snapshot.retryAfterMs !== undefined) this.retryAfterMs = snapshot.retryAfterMs;
      }
      if (finished) return;
      finished = true;
      if (--this.pending === 0) this.release();
    };
  }
  ready(): Promise<void> | undefined {
    if (this.pending === 0) return;
    const { promise, resolve } = Promise.withResolvers<void>();
    this.resolve = resolve;
    return promise;
  }

  release(): void {
    this.resolve?.();
    this.resolve = undefined;
  }
}

export const httpRateContext = new AsyncLocalStorage<{
  feedback: HttpRateFeedback;
  admission?: { id: RequestId; finish: FinishAdmission };
}>();
