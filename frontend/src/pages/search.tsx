import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { useNavigate, useSearchParams } from "react-router-dom";
import type { Card, EntityCard } from "@openrails/contentkit-ui/client";
import { SearchBox, SearchResults, ChannelDirectory } from "@openrails/contentkit-ui";
import { Search01Icon } from "@hugeicons/core-free-icons";
import { Button } from "@/components/ui/button";
import { EmptyState, Loading } from "../components/states";
import { Post } from "./explore";
import {
  discovery,
  DiscoveryPostCardView,
  runDiscoverySearchWithFallback,
  tracker,
  type AccessLevelFilter,
} from "../intelligence";
import { channelPath, postPath, searchPath } from "../paths";

// ContentKit supplies canonical paths for both posts and metadata.
const href = (item: Card | EntityCard) => ("title" in item ? postPath({ code: item.code, slug: "", path: item.path }) : channelPath(item));

const ACCESS_FILTERS: { value: AccessLevelFilter; label: string }[] = [
  { value: "all", label: "All posts" },
  { value: "public", label: "Public" },
  { value: "group", label: "Members" },
  { value: "ppv", label: "Pay-per-view" },
];

/** Posts and channels as the reader types, recent searches while empty; Enter opens the results. */
export function SiteSearch({ className }: { className?: string }) {
  const navigate = useNavigate();
  const [params] = useSearchParams();
  return (
    <SearchBox
      key={params.get("q") ?? ""}
      className={className}
      kind="post"
      entityKinds={[]}
      channels
      channelHref={channelPath}
      defaultValue={params.get("q") ?? ""}
      placeholder="Search posts and creators"
      href={href}
      onSearch={(q) => navigate(searchPath(q))}
    />
  );
}

export function SearchPage() {
  const q = (useSearchParams()[0].get("q") ?? "").trim();
  const [access, setAccess] = useState<AccessLevelFilter>("all");

  const searchQuery = useQuery({
    queryKey: ["ui-discovery-search", q, access],
    enabled: q.length > 0,
    queryFn: ({ signal }) => runDiscoverySearchWithFallback(discovery, q, access, signal),
  });

  const outcome = searchQuery.data;
  const fallbackToContentKit = outcome?.mode === "fallback";

  return (
    <>
      <div className="page-title">
        <h1>Search</h1>
      </div>
      <SiteSearch className="mb-4" />
      {q ? (
        <>
          <ChannelDirectory query={{ q, limit: 12 }} href={channelPath} />
          {!fallbackToContentKit && (
            <div className="discovery-filters" role="group" aria-label="Filter posts by access level">
              {ACCESS_FILTERS.map((option) => (
                <Button
                  key={option.value}
                  type="button"
                  size="sm"
                  variant={access === option.value ? "default" : "outline"}
                  aria-pressed={access === option.value}
                  onClick={() => setAccess(option.value)}
                >
                  {option.label}
                </Button>
              ))}
            </div>
          )}
          {searchQuery.isPending ? (
            <Loading label="Searching posts…" />
          ) : outcome?.mode === "discovery" ? (
            outcome.hits.length > 0 ? (
              <div className="feed">
                {outcome.hits.map((hit, idx) => {
                  const card = hit.card!;
                  const position = idx + 1;
                  const targetPath = postPath({ code: card.code, slug: "", path: card.path });
                  return (
                    <DiscoveryPostCardView
                      key={`${hit.system}:${hit.type}:${hit.id}`}
                      card={card}
                      attribution={{
                        request_id: outcome.result.request_id,
                        position,
                        surface: "search",
                      }}
                      onSelect={() => {
                        void tracker
                          .track({
                            event: "search_clicked",
                            subject: { system: hit.system, type: hit.type, id: hit.id },
                            surface: "search",
                            request_id: outcome.result.request_id,
                            position,
                            result_count: outcome.hits.length,
                            path: targetPath,
                          })
                          .catch(() => {});
                      }}
                    />
                  );
                })}
              </div>
            ) : (
              <EmptyState
                icon={Search01Icon}
                title="No posts match this filter."
                action={
                  access !== "all" ? (
                    <Button variant="outline" size="sm" onClick={() => setAccess("all")}>
                      Show all posts
                    </Button>
                  ) : undefined
                }
              >
                Try another access filter or different search terms.
              </EmptyState>
            )
          ) : (
            <SearchResults
              className="feed"
              surface="search"
              query={{ q, kind: "post" }}
              renderCard={(card) => <Post card={card} />}
              empty={
                <EmptyState icon={Search01Icon} title="No posts match.">
                  Try other words, or a creator's name.
                </EmptyState>
              }
            />
          )}
        </>
      ) : (
        <EmptyState icon={Search01Icon} title="Search posts and creators." />
      )}
    </>
  );
}
