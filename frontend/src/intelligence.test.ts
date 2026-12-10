import { describe, expect, it, vi } from "vitest";
import { createDiscoveryClient } from "@openrails/user-intelligence-ui/discovery";
import {
  buildAccessFilter,
  discoveryLinkState,
  runDiscoverySearchWithFallback,
  type DiscoveryPostCard,
} from "./intelligence";

function makeFakeQueryToken(expSeconds: number, suffix: string): string {
  const payload = btoa(JSON.stringify({ scope: "tenant-1", exp: expSeconds }))
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/g, "");
  return `uiqt_${payload}.${suffix}`;
}

const sampleCard: DiscoveryPostCard = {
  id: "post_1",
  kind: "post",
  code: "G4VRQ3ZQ5",
  path: "/en/p/G4VRQ3ZQ5/five-knife-skills",
  title: "Five knife skills everyone needs",
  excerpt: "Julienne, brunoise, chiffonade, tourne and the rock chop.",
  language: "en",
  access: { level: "public" },
  channel: {
    id: "chan_1",
    slug: "chefmarco",
    name: "Chef Marco",
    path: "/en/c/H7KMN2PQ8/chef-marco",
  },
};

describe("user-intelligence discovery client and fallback", () => {
  it("caches signed query tokens and re-mints after invalidateToken()", async () => {
    const exp = Math.floor(Date.now() / 1000) + 600;
    const getToken = vi
      .fn<() => Promise<string>>()
      .mockResolvedValueOnce(makeFakeQueryToken(exp, "sig1"))
      .mockResolvedValueOnce(makeFakeQueryToken(exp, "sig2"));

    const calls: { url: string; auth: string | null }[] = [];
    const mockFetch: typeof fetch = vi.fn(async (input, init) => {
      const headers = new Headers(init?.headers);
      calls.push({ url: String(input), auth: headers.get("Authorization") });
      return new Response(
        JSON.stringify({
          request_id: "req_123",
          model: "baseline",
          generated_at: "2026-12-10T10:00:00Z",
          items: [
            {
              system: "contentkit",
              type: "post",
              id: sampleCard.id,
              score: 0.95,
              card: sampleCard,
            },
          ],
        }),
        { status: 200, headers: { "Content-Type": "application/json" } },
      );
    });

    const client = createDiscoveryClient({
      baseUrl: "/api/v1/intelligence",
      pathPrefix: "",
      getToken,
      fetch: mockFetch,
    });

    const first = await client.search<DiscoveryPostCard>({ query: "knife" });
    const second = await client.recommend<DiscoveryPostCard>({ limit: 4 });
    expect(first.items[0]?.card?.title).toBe(sampleCard.title);
    expect(second.items[0]?.id).toBe(sampleCard.id);
    expect(getToken).toHaveBeenCalledTimes(1);
    expect(calls[0]).toEqual({ url: "/api/v1/intelligence/search", auth: expect.stringContaining("Bearer uiqt_") });
    expect(calls[1]?.auth).toBe(calls[0]?.auth);

    client.invalidateToken();
    await client.recommend<DiscoveryPostCard>({ limit: 4 });
    expect(getToken).toHaveBeenCalledTimes(2);
    expect(calls[2]?.auth).not.toBe(calls[0]?.auth);
  });

  it("returns direct discovery cards when search succeeds with hits", async () => {
    const client = {
      search: vi.fn(async () => ({
        request_id: "req_abc",
        model: "baseline",
        generated_at: "2026-12-10T10:00:00Z",
        items: [{ system: "contentkit", type: "post", id: sampleCard.id, score: 1, card: sampleCard }],
      })),
    };

    const outcome = await runDiscoverySearchWithFallback(client, "knife", "public");
    expect(outcome.mode).toBe("discovery");
    if (outcome.mode === "discovery") {
      expect(outcome.hits).toHaveLength(1);
      expect(outcome.hits[0]?.card?.id).toBe(sampleCard.id);
      expect(outcome.result.request_id).toBe("req_abc");
    }
    expect(client.search).toHaveBeenCalledWith(
      expect.objectContaining({
        query: "knife",
        surface: "search",
        filter: { facet_eq: { key: "access_level", value: "public" } },
      }),
      { signal: undefined },
    );
  });

  it("falls back transparently to ContentKit when discovery errors or is empty before sync", async () => {
    const failingClient = {
      search: vi.fn(async () => {
        throw new Error("503 service unavailable");
      }),
    };
    const errorOutcome = await runDiscoverySearchWithFallback(failingClient, "knife", "all");
    expect(errorOutcome).toEqual({ mode: "fallback", reason: "error" });

    const emptyClient = {
      search: vi.fn(async () => ({
        request_id: "req_empty",
        model: "baseline",
        generated_at: "2026-12-10T10:00:00Z",
        items: [],
      })),
    };
    const emptyUnfiltered = await runDiscoverySearchWithFallback(emptyClient, "knife", "all");
    expect(emptyUnfiltered).toEqual({ mode: "fallback", reason: "empty_unfiltered" });

    // When a facet filter is explicitly applied and discovery succeeds with 0 hits,
    // keep discovery mode so the user sees the filtered empty state rather than unfiltered fallback.
    const emptyFiltered = await runDiscoverySearchWithFallback(emptyClient, "knife", "ppv");
    expect(emptyFiltered.mode).toBe("discovery");
    if (emptyFiltered.mode === "discovery") {
      expect(emptyFiltered.hits).toHaveLength(0);
    }
  });

  it("builds facet filters and discovery attribution link state cleanly", () => {
    expect(buildAccessFilter("all")).toBeUndefined();
    expect(buildAccessFilter("public")).toEqual({ facet_eq: { key: "access_level", value: "public" } });
    expect(buildAccessFilter("group")).toEqual({ facet_eq: { key: "access_level", value: "group" } });
    expect(buildAccessFilter("ppv")).toEqual({ facet_in: { key: "access_level", values: ["ppv", "group_ppv"] } });

    expect(discoveryLinkState(undefined)).toBeUndefined();
    expect(discoveryLinkState({ request_id: "req_1", position: 2, surface: "search" })).toEqual({
      discovery: { request_id: "req_1", position: 2, surface: "search" },
    });
  });
});
