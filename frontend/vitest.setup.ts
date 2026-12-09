// Runs before every spec file (vite.config.ts, `test.setupFiles`).
import { enableAutoUnmount } from "@vue/test-utils";
import { afterEach } from "vitest";

// Every component a test mounts is unmounted when that test ends (iter-0232 round 5, open defect 11).
// A wrapper left mounted keeps its watchers and its timers: the Dashboard's 2 s onboarding poll, left
// by one test of DashboardOnboarding.spec.ts, fired in a later test on a loaded machine, called that
// test's `ws.init` and its freshly reset `api.GET` — a verdict that depended on the machine's speed.
// Unmounting runs the component's own `onBeforeUnmount`, which stops its timers.
//
// A test that unmounted its wrapper itself leaves Vue nothing to do here but say "Cannot unmount an
// app that is not mounted."; that one sentence, and only while this cleanup runs, is not printed.
enableAutoUnmount((cleanup) =>
  afterEach(() => {
    const warn = console.warn;
    console.warn = (...args: unknown[]) => {
      if (typeof args[0] === "string" && args[0].includes("Cannot unmount an app that is not mounted")) return;
      warn(...args);
    };
    try {
      cleanup();
    } finally {
      console.warn = warn;
    }
  }),
);
