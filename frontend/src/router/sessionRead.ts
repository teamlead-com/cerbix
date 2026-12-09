import { reactive } from "vue";

import type { useSession } from "@/stores/session";

// iter-0232 (D-0297) item 11: a read of the session that failed (`fetchMe` leaves `loaded` false) is
// not a sign-out. A protected page waits while the session is read again — after 0.5 s, 1 s, 2 s, 4 s,
// then every 5 s — and opens once it is known; it is never bounced to the login page for a failure of
// the server. Every navigation waiting meanwhile shares the one loop.
//
// Round 2, item 6 (the owner's decision; docs/design/mock-session-read-failed.html): once a read has
// failed, the page is no longer blank. `sessionReadState.failed` puts the "server is unavailable" card
// in the empty <RouterView>'s place (App.vue); the loop goes on behind it; "Retry now" wakes the
// waiting loop for one read at once, and `retrying` holds the button busy until that read answers.
//
// Round 3, item 6: the card belongs to the loop, and the loop to the protected navigation that waits
// for it. Only a running loop whose last read failed raises the card, so "Retry now" always has a
// read to start or one in flight to wait for. A public navigation stops the loop (`stopSessionRead`):
// nobody waits for it any more, and a public route never shows the card. When the session becomes
// known, the card goes at once and `opening` keeps the page area empty — never the page shown before
// — until the navigation that waited ends (`sessionReadSettled`, from router.afterEach and
// router.onError, so a route whose chunk fails to load does not hold it either).

const SESSION_RETRY_MS = [500, 1_000, 2_000, 4_000, 5_000];

export const sessionReadState = reactive({ failed: false, retrying: false, opening: false });

interface ReadLoop {
  promise: Promise<boolean>;
  stopped: boolean;
  reading: boolean;
  wake: (() => void) | null;
}

let loop: ReadLoop | null = null;

/**
 * Reads the session until it is known; answers true then, and false when the loop was stopped first
 * (the navigation that waited has been replaced). Every caller meanwhile shares the one loop.
 */
export function readSessionUntilKnown(session: ReturnType<typeof useSession>): Promise<boolean> {
  if (loop !== null) return loop.promise;
  const me: ReadLoop = { promise: Promise.resolve(false), stopped: false, reading: false, wake: null };
  loop = me;
  me.promise = (async () => {
    try {
      for (let attempt = 0; ; attempt++) {
        me.reading = true;
        try {
          await session.fetchMe();
        } catch {
          /* a failed read, as any other: read again */
        } finally {
          me.reading = false;
        }
        if (me.stopped) return false;
        if (session.loaded) {
          if (sessionReadState.failed) sessionReadState.opening = true;
          sessionReadState.failed = false;
          sessionReadState.retrying = false;
          return true;
        }
        sessionReadState.failed = true;
        sessionReadState.retrying = false;
        await new Promise<void>((resolve) => {
          const timer = setTimeout(done, SESSION_RETRY_MS[Math.min(attempt, SESSION_RETRY_MS.length - 1)]);
          function done() {
            clearTimeout(timer);
            me.wake = null;
            resolve();
          }
          me.wake = done;
        });
        if (me.stopped) return false;
      }
    } finally {
      me.wake = null;
      me.reading = false;
      if (loop === me) loop = null;
    }
  })();
  return me.promise;
}

/** "Retry now": a read at once — or, when one is already in flight, that one. No second request. */
export function retrySessionReadNow(): void {
  if (!sessionReadState.failed || sessionReadState.retrying || loop === null) return;
  sessionReadState.retrying = true;
  if (!loop.reading) loop.wake?.();
}

/**
 * Nobody waits for the session any more: the loop stops (a read in flight is let go and changes
 * nothing) and the card goes. Its waiters answer false.
 */
export function stopSessionRead(): void {
  const me = loop;
  loop = null;
  if (me !== null) {
    me.stopped = true;
    me.wake?.();
  }
  sessionReadState.failed = false;
  sessionReadState.retrying = false;
}

/** The navigation that waited — or the one that replaced it — has ended: nothing of the wait stays. */
export function sessionReadSettled(): void {
  stopSessionRead();
  sessionReadState.opening = false;
}
