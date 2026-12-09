<script setup lang="ts">
// iter-0232 round 2, item 6 (the owner's decision; docs/design/mock-session-read-failed.html): what a
// protected page shows, in place of a blank page, once a read of the session has failed and while it is
// read again. The sign-in card's grammar — brand row, heading, one muted sentence, one full-width
// button — without its uptime strip, which would read as health under "unavailable". Shown only by
// App.vue, only while `sessionReadState.failed`.
import BrandMark from "@/components/BrandMark.vue";
import { retrySessionReadNow, sessionReadState } from "@/router/sessionRead";
import { useBranding } from "@/stores/branding";

const branding = useBranding();
</script>

<template>
  <main class="grid min-h-screen place-items-center p-6" data-testid="session-unavailable">
    <div class="w-full max-w-[400px] overflow-hidden rounded border border-border bg-surface shadow-card">
      <div class="px-7 pb-6 pt-7">
        <div class="mb-6 flex items-center gap-[10px]">
          <BrandMark :tile="30" :glyph="17" />
          <span class="font-mono text-[17px] font-semibold tracking-tight">{{ branding.productName }}</span>
        </div>

        <div role="alert">
          <h1 class="mb-1 text-lg font-semibold tracking-tight">The server is unavailable</h1>
          <p class="mb-5 text-[13px] text-ink-3">
            Your session could not be read. This page keeps trying and opens as soon as the server answers.
          </p>
        </div>

        <button
          type="button"
          :disabled="sessionReadState.retrying"
          :aria-busy="sessionReadState.retrying ? 'true' : undefined"
          class="flex h-10 w-full items-center justify-center gap-2 rounded-sm bg-accent text-sm font-semibold text-accent-ink hover:bg-accent-2 disabled:opacity-60"
          @click="retrySessionReadNow"
        >
          {{ sessionReadState.retrying ? "Retrying…" : "Retry now" }}
        </button>
      </div>
    </div>
  </main>
</template>
