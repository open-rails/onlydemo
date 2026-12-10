import { describe, expect, it, vi } from "vitest";
import { createDiscoveryClient } from "@openrails/user-intelligence-ui/discovery";
import {
  buildAccessFilter,
  discoveryLinkState,
  runDiscoverySearch,
  type DiscoveryPostCard,
} from "./intelligence";

function b64url(obj: unknown): string {
  return btoa(JSON.stringify(obj))
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/g, "");
}

function makeFakeDiscoveryJWT(expSeconds: number, sig: string): string {
  const header = b64url({ alg: "ML-DSA-65", kid: "demo-ephemeral-mldsa", typ: "discovery+jwt" });
  const payload = b64url({
    iss: "http://localhost:3000",
    aud: "user-intelligence",
    scope: "tenant-1",
    system: "contentkit",
    exp: expSeconds,
  });
  return `${header}.${payload}.${sig}`;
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

describe("user-intelligence v0.12.0 discovery client and search", () => {
  it("caches asymmetric discovery+jwt tokens and re-mints after invalidateToken()", async () => {
    const exp = Math.floor(Date.now() / 1000) + 600;
    const getToken = vi
      .fn<() => Promise<string>>()
      .mockResolvedValueOnce(makeFakeDiscoveryJWT(exp, "sig1"))
      .mockResolvedValueOnce(makeFakeDiscoveryJWT(exp, "sig2"));

    const calls: { url: string; auth: string | null }[] = [];
    const mockFetch: typeof fetch = vi.fn(async (input, init) => {
      const headers = new Headers(init?.headers);
      calls.push({ url: String(input), auth: headers.get("Authorization") });
      return new Response(
        JSON.stringify({
          request_id: "req_123",
          model: "baseline",
          generated_at: "2026-12-10T10:00:00Z",
          total: 1,
          has_more: false,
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

    const first = await client.search<DiscoveryPostCard>({ query: "knife", sort: "newest", limit: 12, offset: 0 });
    const second = await client.recommend<DiscoveryPostCard>({ limit: 4 });
    expect(first.items[0]?.card?.title).toBe(sampleCard.title);
    expect(first.total).toBe(1);
    expect(first.has_more).toBe(false);
    expect(second.items[0]?.id).toBe(sampleCard.id);
    expect(getToken).toHaveBeenCalledTimes(1);
    expect(calls[0]?.url).toBe("/api/v1/intelligence/search");
    expect(calls[0]?.auth?.split(".")).toHaveLength(3);
    expect(calls[1]?.auth).toBe(calls[0]?.auth);

    client.invalidateToken();
    await client.similar<DiscoveryPostCard>({ type: "post", id: sampleCard.id, limit: 4 });
    expect(getToken).toHaveBeenCalledTimes(2);
    expect(calls[2]?.url).toBe("/api/v1/intelligence/similar");
    expect(calls[2]?.auth).not.toBe(calls[0]?.auth);
  });

  it("forwards sort, pagination, and access facet filter to discovery.search", async () => {
    const client = {
      search: vi.fn(async () => ({
        request_id: "req_page2",
        model: "baseline",
        generated_at: "2026-12-10T10:00:00Z",
        total: 25,
        has_more: true,
        items: [
          { system: "contentkit", type: "post", id: sampleCard.id, score: 1, card: sampleCard },
          { system: "contentkit", type: "post", id: "missing_card", score: 0.5 },
        ],
      })),
    };

    const outcome = await runDiscoverySearch(client, {
      query: "  knife  ",
      access: "public",
      sort: "title",
      limit: 12,
      offset: 12,
    });

    expect(outcome.hits).toHaveLength(1);
    expect(outcome.hits[0]?.card?.id).toBe(sampleCard.id);
    expect(outcome.result.total).toBe(25);
    expect(outcome.result.has_more).toBe(true);
    expect(outcome.result.request_id).toBe("req_page2");
    expect(client.search).toHaveBeenCalledWith(
      {
        query: "knife",
        surface: "search",
        sort: "title",
        filter: { facet_eq: { key: "access_level", value: "public" } },
        limit: 12,
        offset: 12,
      },
      { signal: undefined },
    );
  });

  it("propagates discovery search errors cleanly without a ContentKit fallback", async () => {
    const failingClient = {
      search: vi.fn(async () => {
        throw new Error("503 service unavailable");
      }),
    };

    await expect(
      runDiscoverySearch(failingClient, { query: "knife", access: "all", sort: "relevance" }),
    ).rejects.toThrow("503 service unavailable");
  });

  it("returns empty hits cleanly when discovery finds zero matches", async () => {
    const emptyClient = {
      search: vi.fn(async () => ({
        request_id: "req_empty",
        model: "baseline",
        generated_at: "2026-12-10T10:00:00Z",
        total: 0,
        has_more: false,
        items: [],
      })),
    };

    const outcome = await runDiscoverySearch(emptyClient, { query: "nonexistent", access: "ppv", sort: "newest" });
    expect(outcome.hits).toHaveLength(0);
    expect(outcome.result.total).toBe(0);
    expect(outcome.result.has_more).toBe(false);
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
