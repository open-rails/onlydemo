/* eslint-disable react-refresh/only-export-components */
import { useEffect, useRef, type CSSProperties } from "react";
import { Link } from "react-router-dom";
import { useSession } from "@openrails/auth-ui/react";
import { RenditionImg } from "@openrails/contentkit-ui";
import type { PublicRendition, Rendition } from "@openrails/contentkit-ui/client";
import { createEventTracker } from "@openrails/user-intelligence-ui/events";
import {
  createDiscoveryClient,
  type DiscoveryRequestOptions,
  type Filter,
  type RankedItem,
  type SearchQuery,
  type SearchResult,
} from "@openrails/user-intelligence-ui/discovery";
import { Badge } from "@/components/ui/badge";
import { auth, sessionKey, subscribeSession } from "./api";
import { dateTime } from "./format";
import { channelPath, postPath } from "./paths";
import { subscribePurchases } from "./purchases";

export interface DiscoveryChannelCard {
  id: string;
  slug: string;
  name: string;
  path?: string;
  avatar?: {
    image?: string;
    renditions?: Rendition[];
  };
}

/** Public, non-sensitive display card returned directly by User Intelligence discovery. */
export interface DiscoveryPostCard {
  id: string;
  kind: string;
  code: string;
  path: string;
  title: string;
  excerpt?: string;
  language: string;
  published_at?: string;
  cover?: PublicRendition[];
  access?: {
    level: "public" | "group" | "ppv" | "group_ppv" | "tier" | string;
  };
  channel?: DiscoveryChannelCard;
}

export interface DiscoveryAttribution {
  request_id?: string;
  position?: number;
  surface?: string;
}

export interface DiscoveryLocationState {
  discovery?: DiscoveryAttribution;
}

export type AccessLevelFilter = "all" | "public" | "group" | "ppv";

export interface DiscoveryTokenResponse {
  token: string;
  expires_at: string;
  base_url: string;
}

export const tracker = createEventTracker({
  baseUrl: "/api/v1",
  fetch: auth.authFetch,
});

export async function fetchDiscoveryToken(): Promise<string> {
  await auth.ready();
  const anonymousId = tracker.getAnonymousId();
  const response = await auth.authFetch("/api/v1/discovery/token", {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "X-Anonymous-Id": anonymousId,
    },
    body: JSON.stringify({ anonymous_id: anonymousId }),
  });
  if (!response.ok) {
    throw new Error(`Discovery token request failed (${response.status})`);
  }
  const data = (await response.json()) as DiscoveryTokenResponse;
  if (!data?.token) {
    throw new Error("Discovery token response omitted token");
  }
  return data.token;
}

export const discovery = createDiscoveryClient({
  baseUrl: "/api/v1/intelligence",
  pathPrefix: "",
  getToken: fetchDiscoveryToken,
});

// Invalidate cached discovery query tokens whenever auth identity or purchases change.
let lastSession = sessionKey();
subscribeSession(() => {
  const next = sessionKey();
  if (next !== lastSession) {
    lastSession = next;
    discovery.invalidateToken();
  }
});
subscribePurchases(() => {
  discovery.invalidateToken();
});

export function buildAccessFilter(access: AccessLevelFilter): Filter | undefined {
  switch (access) {
    case "public":
      return { facet_eq: { key: "access_level", value: "public" } };
    case "group":
      return { facet_eq: { key: "access_level", value: "group" } };
    case "ppv":
      return { facet_in: { key: "access_level", values: ["ppv", "group_ppv"] } };
    default:
      return undefined;
  }
}

export type DiscoverySearchOutcome =
  | { mode: "discovery"; result: SearchResult<DiscoveryPostCard>; hits: RankedItem<DiscoveryPostCard>[] }
  | { mode: "fallback"; reason: "error" | "empty_unfiltered" };

export interface DiscoverySearcher {
  search(query: SearchQuery, options?: DiscoveryRequestOptions): Promise<SearchResult<DiscoveryPostCard>>;
}

/**
 * Executes a direct User Intelligence discovery search and reports whether the
 * caller should render returned `hit.card`s directly or fall back seamlessly to
 * ContentKit's `<SearchResults>`.
 */
export async function runDiscoverySearchWithFallback(
  client: DiscoverySearcher,
  query: string,
  access: AccessLevelFilter,
  signal?: AbortSignal,
): Promise<DiscoverySearchOutcome> {
  const trimmed = query.trim();
  if (!trimmed) {
    return { mode: "fallback", reason: "empty_unfiltered" };
  }
  try {
    const result = await client.search(
      {
        query: trimmed,
        surface: "search",
        filter: buildAccessFilter(access),
        limit: 24,
      },
      { signal },
    );
    const hits = result.items.filter((item) => Boolean(item.card?.id && item.card?.title));
    if (hits.length === 0 && access === "all") {
      return { mode: "fallback", reason: "empty_unfiltered" };
    }
    return { mode: "discovery", result, hits };
  } catch (err) {
    if (signal?.aborted) throw err;
    return { mode: "fallback", reason: "error" };
  }
}

export function discoveryLinkState(attribution?: DiscoveryAttribution): DiscoveryLocationState | undefined {
  if (!attribution || (!attribution.request_id && !attribution.position && !attribution.surface)) {
    return undefined;
  }
  return { discovery: attribution };
}

/** Automatically stitches anonymous events on sign-in and rotates identity on sign-out. */
export function IntelligenceSync() {
  const session = useSession();
  const prevUserRef = useRef<string | null>(null);

  useEffect(() => {
    if (session.status === "authenticated") {
      if (prevUserRef.current !== session.userId) {
        prevUserRef.current = session.userId;
        discovery.invalidateToken();
        void tracker.identify().catch(() => {});
      }
      return;
    }
    if (session.status === "anonymous" && prevUserRef.current !== null) {
      prevUserRef.current = null;
      tracker.resetAnonymousId();
      discovery.invalidateToken();
    }
  }, [session]);

  return null;
}

function accessBadgeLabel(level?: string): string | null {
  switch (level) {
    case "group":
      return "Members only";
    case "ppv":
      return "Pay-per-view";
    case "group_ppv":
      return "Members · PPV";
    case "tier":
      return "Subscribers";
    default:
      return null;
  }
}

function channelHue(seed: string): number {
  let h = 0;
  for (const ch of seed) h = (h * 31 + ch.charCodeAt(0)) % 360;
  return h;
}

function DiscoveryAvatar({ channel }: { channel: DiscoveryChannelCard }) {
  const renditions = channel.avatar?.renditions;
  return (
    <span className="avatar" style={{ "--h": channelHue(channel.id || channel.slug) } as CSSProperties}>
      {(channel.name || channel.slug || "?").slice(0, 1).toUpperCase()}
      {renditions && renditions.length > 0 && (
        <RenditionImg
          outputs={renditions}
          alt={channel.name}
          style={{ position: "absolute", inset: 0, width: "100%", height: "100%", objectFit: "cover", borderRadius: "inherit" }}
        />
      )}
    </span>
  );
}

export function DiscoveryPostCardView({
  card,
  attribution,
  compact = false,
  onSelect,
}: {
  card: DiscoveryPostCard;
  attribution?: DiscoveryAttribution;
  compact?: boolean;
  onSelect?: () => void;
}) {
  const href = postPath({ code: card.code, slug: "", path: card.path });
  const linkState = discoveryLinkState(attribution);
  const badge = accessBadgeLabel(card.access?.level);
  const channel = card.channel;
  const channelHref = channel?.path ? channelPath(channel) : null;

  return (
    <article className={compact ? "discovery-rec-card" : "feed-card"}>
      <header className="feed-head">
        {channel &&
          (channelHref ? (
            <Link to={channelHref} className="feed-author">
              <DiscoveryAvatar channel={channel} />
              <span>
                <strong>{channel.name}</strong>
                <small>@{channel.slug}</small>
              </span>
            </Link>
          ) : (
            <span className="feed-author">
              <DiscoveryAvatar channel={channel} />
              <span>
                <strong>{channel.name}</strong>
                <small>@{channel.slug}</small>
              </span>
            </span>
          ))}
        <div className="feed-meta">
          {badge && (
            <Badge variant="secondary" className="text-xs">
              {badge}
            </Badge>
          )}
          {card.published_at && (
            <span className="feed-date">
              <time dateTime={card.published_at}>{dateTime(card.published_at)}</time>
            </span>
          )}
        </div>
      </header>
      <Link to={href} state={linkState} onClick={onSelect} className="feed-text block">
        <h3 className={compact ? "text-base font-semibold leading-snug" : "reader-title"}>{card.title}</h3>
        {card.excerpt && <p className={compact ? "mt-1 line-clamp-2 text-sm text-muted-foreground" : "mt-1 text-muted-foreground"}>{card.excerpt}</p>}
        {card.cover && card.cover.length > 0 && (
          <div className="mt-3 overflow-hidden rounded-lg">
            <RenditionImg outputs={card.cover} alt={card.title} className="w-full object-cover" />
          </div>
        )}
      </Link>
    </article>
  );
}
