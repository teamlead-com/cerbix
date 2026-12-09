<script setup lang="ts">
// Root shell. Individual views own their own layout for now.
import { onMounted } from "vue";
import { useRoute } from "vue-router";
import SessionUnavailable from "@/components/SessionUnavailable.vue";
import { sessionReadState } from "@/router/sessionRead";
import { useBranding } from "@/stores/branding";

// Instance branding (product name, accent color, announcement) is public and
// applied once at startup so it themes the login page too.
onMounted(() => useBranding().load());

// Keyed by PATH, so navigating between two of the same kind remounts the view.
//
// Vue Router reuses a component when only the params change, and the detail views read
// `route.params.id` once and load on mount — so a search hit for another monitor changed the URL and
// left the previous one on screen, with its mutations still pointing at it. The views also watch
// their identity now; the key is the layer that does not depend on each view remembering to.
//
// PATH and not `fullPath`: several views keep state in the query string (`?tab=`), and remounting on
// a query change would throw that away for no reason.
const route = useRoute();

// iter-0232 round 2, item 6: while a protected page waits for a session whose read has failed, the
// "server is unavailable" card stands where the page will be (docs/design/mock-session-read-failed.html).
// Round 3, item 6: once the session is known the card goes, and nothing is drawn (`opening`) until the
// navigation that waited ends — never a frame of the page shown before it.
</script>

<template>
  <SessionUnavailable v-if="sessionReadState.failed" />
  <RouterView v-else-if="!sessionReadState.opening" :key="route.path" />
</template>
