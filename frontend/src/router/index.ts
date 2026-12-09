import {
  createRouter,
  createWebHistory,
  isNavigationFailure,
  NavigationFailureType,
  type RouteLocationNormalized,
  type RouteRecordRaw,
} from "vue-router";

import { readSessionUntilKnown, sessionReadSettled, stopSessionRead } from "@/router/sessionRead";
import { useSession } from "@/stores/session";

const routes: RouteRecordRaw[] = [
  {
    path: "/login",
    name: "login",
    component: () => import("@/views/LoginView.vue"),
    meta: { public: true },
  },
  {
    path: "/forgot",
    name: "forgot-password",
    component: () => import("@/views/ForgotPasswordView.vue"),
    meta: { public: true },
  },
  {
    path: "/reset",
    name: "reset-password",
    component: () => import("@/views/ResetPasswordView.vue"),
    meta: { public: true },
  },
  {
    path: "/",
    name: "dashboard",
    component: () => import("@/views/DashboardView.vue"),
  },
  {
    // Services sits ABOVE Monitors in the nav as a PEER, never nested: a monitor may be in
    // the SLI of several services, or of none.
    path: "/services",
    name: "services",
    component: () => import("@/views/ServicesView.vue"),
  },
  {
    path: "/services/:id",
    name: "service",
    component: () => import("@/views/ServiceDetailView.vue"),
  },
  {
    path: "/services/:id/declaration",
    name: "service-declaration",
    component: () => import("@/views/ServiceDeclarationView.vue"),
  },
  {
    // FR-024 (D-0207): the override history is per SERVICE — an override is an operator's act on
    // one service's gate — so it lives under the service, read-only; revocation is on the card.
    path: "/services/:id/gate/overrides",
    name: "service-gate-overrides",
    component: () => import("@/views/GateOverridesView.vue"),
  },
  {
    // FR-025 (D-0210 item 5, D6/D10): the change timeline is per SERVICE and goes with it — a
    // change is the service's fact, not a ledger that outlives its subject. Read-only; the record
    // is the pipeline's (`cerbix change record`). `?kind=`/`?source=` pre-filter.
    path: "/services/:id/changes",
    name: "service-changes",
    component: () => import("@/views/ServiceChangesView.vue"),
  },
  {
    // FR-025 (D-0210 item 3, D8): the before/after of ONE change, addressed by its identity
    // `?source&external_id` and a `horizon` — there is no by-identity group route, so the
    // comparison is the only per-group read and lives under the service, read-only.
    path: "/services/:id/changes/compare",
    name: "service-change-compare",
    component: () => import("@/views/ChangeCompareView.vue"),
  },
  {
    // FR-024 (D-0207, D10): the decision ledger is PROJECT-scoped, never service-nested — a
    // decision outlives its service, and a route under the service would answer 404 at exactly
    // the moment the evidence is wanted. `?service=<id>` pre-filters.
    path: "/gate/decisions",
    name: "gate-decisions",
    component: () => import("@/views/GateDecisionsView.vue"),
  },
  {
    path: "/gate/decisions/:id",
    name: "gate-decision",
    component: () => import("@/views/GateDecisionView.vue"),
  },
  {
    path: "/monitors",
    name: "monitors",
    component: () => import("@/views/MonitorsView.vue"),
  },
  {
    path: "/monitors/new",
    name: "monitor-new",
    component: () => import("@/views/NewMonitorView.vue"),
  },
  {
    path: "/monitors/:id",
    name: "monitor",
    component: () => import("@/views/MonitorDetailView.vue"),
  },
  {
    path: "/monitors/:id/edit",
    name: "monitor-edit",
    component: () => import("@/views/NewMonitorView.vue"),
  },
  {
    path: "/sla",
    name: "sla",
    component: () => import("@/views/SlaView.vue"),
  },
  {
    // Members moved into Settings → Organization; keep old bookmarks working.
    path: "/members",
    redirect: { path: "/settings", query: { tab: "members" } },
  },
  {
    path: "/settings",
    name: "settings",
    component: () => import("@/views/SettingsView.vue"),
  },
  {
    path: "/admin/outbox",
    name: "admin-outbox",
    component: () => import("@/views/AdminOutboxView.vue"),
    meta: { globalAdmin: true },
  },
  {
    path: "/incidents",
    name: "incidents",
    component: () => import("@/views/IncidentsView.vue"),
  },
  {
    path: "/escalation",
    name: "escalation",
    component: () => import("@/views/EscalationView.vue"),
  },
  {
    path: "/incidents/new",
    name: "incident-new",
    component: () => import("@/views/NewIncidentView.vue"),
  },
  {
    path: "/incidents/:id",
    name: "incident",
    component: () => import("@/views/IncidentDetailView.vue"),
  },
  {
    // FR-041a D21 (mock §5): the short link in a phone message. NOT public — the guard below sends
    // a visitor to `/login?redirect=/i/<ref>` (5c) and the login page names nothing about it. The
    // view resolves the reference, switches the workspace and REPLACES the URL with the incident's.
    path: "/i/:ref",
    name: "incident-ref",
    component: () => import("@/views/IncidentRefView.vue"),
  },
  {
    path: "/status",
    name: "status",
    component: () => import("@/views/StatusPagesView.vue"),
  },
  {
    path: "/status/:slug",
    name: "public-status",
    component: () => import("@/views/PublicStatusView.vue"),
    meta: { public: true },
  },
  {
    // iter-0203: the month-paged incident history of a status page (func-status-pages-incidents.md §13.5).
    path: "/status/:slug/history",
    name: "public-status-history",
    component: () => import("@/views/PublicStatusHistoryView.vue"),
    meta: { public: true },
  },
  { path: "/:pathMatch(.*)*", redirect: "/" },
];

export const router = createRouter({
  history: createWebHistory(),
  routes,
});

// The navigation that started last (its `to`, which vue-router hands to every guard and to afterEach
// and onError as the same object). Only its end settles the session wait: an older navigation that
// ends after it — cancelled, or let go when its wait stopped — says nothing about the newest one.
let latest: RouteLocationNormalized | null = null;

// Resolve the session once, then gate routes.
router.beforeEach(async (to) => {
  latest = to;
  const session = useSession();
  if (to.meta.public) {
    // iter-0232 round 3, item 6: a public route never shows the "server is unavailable" card, and a
    // protected navigation it replaces no longer waits — the reads made for it stop.
    stopSessionRead();
    if (!session.loaded) {
      // A public page does not wait for the session: one read, and a failed one leaves the visitor
      // not signed in as far as this page is concerned.
      try {
        await session.fetchMe();
      } catch {
        /* treated as not signed in */
      }
    }
    // Public routes are open to anyone; only the login page bounces authed users.
    return session.isAuthed && to.name === "login" ? { name: "dashboard" } : true;
  }
  // A wait stopped before the session was known belongs to a navigation already replaced.
  if (!session.loaded && !(await readSessionUntilKnown(session))) return false;
  if (!session.isAuthed) {
    return { name: "login", query: { redirect: to.fullPath } };
  }
  // Global-admin-only routes bounce non-admins to the dashboard.
  if (to.meta.globalAdmin && !session.isGlobalAdmin) {
    return { name: "dashboard" };
  }
  return true;
});

// iter-0232 round 2, item 6: the "server is unavailable" card goes once the navigation that waited for
// the session has ended — on the page it opened, or on the login page after a 401. Round 3, item 6:
// the newest navigation's end, whatever it was, and a duplicate navigation (one that stays on the page
// shown, replacing any wait without running a guard) settle it; so does an error such as a route chunk
// that fails to load, which ends a navigation without afterEach.
router.afterEach((to, _from, failure) => {
  if (to === latest || isNavigationFailure(failure, NavigationFailureType.duplicated)) sessionReadSettled();
});
router.onError((error, to) => {
  if (to === latest) sessionReadSettled();
  // A listener replaces vue-router's own report of the error: keep it.
  console.error(error);
});
