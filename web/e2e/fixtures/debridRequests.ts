import type { MockRoute } from "./routes";
import { movieFiles, seriesFiles } from "./debrid";
import type { DebridPolicies } from "../../src/lib/debridApi";

// Debrid (TorBox) requests, Phase 3: each quality profile's policy, and keeping a title
// local. Only called while TorBox is on or paused (debrid-requests.spec.ts turns it on).

/** No profile has a saved policy: every one is Prefer cached, the default. */
export const policies: DebridPolicies = { policies: {}, default: "prefer" };

export function routes(): MockRoute[] {
  return [
    { method: "GET", path: "/api/v1/debrid/policies", body: policies },
    {
      method: "PUT", path: "/api/v1/debrid/policies",
      respond: ({ body }) => {
        const b = body as { profile: string; policy: DebridPolicies["default"] };
        return { policies: { [b.profile]: b.policy }, default: "prefer" } satisfies DebridPolicies;
      },
    },
    { method: "PUT", path: /^\/api\/v1\/debrid\/movies\/\d+\/keep-local$/, respond: ({ body }) => ({ ...movieFiles, keep_local: (body as { keep_local: boolean }).keep_local }) },
    { method: "PUT", path: /^\/api\/v1\/debrid\/series\/\d+\/keep-local$/, respond: ({ body }) => ({ ...seriesFiles, keep_local: (body as { keep_local: boolean }).keep_local }) },
  ];
}
