import { useEffect, useRef, useState, type FormEvent } from "react";
import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { ChannelDirectory } from "@openrails/contentkit-ui";
import { HugeiconsIcon } from "@hugeicons/react";
import { ArrowLeft02Icon, ArrowRight02Icon, Cancel01Icon, Search01Icon } from "@hugeicons/core-free-icons";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { NativeSelect, NativeSelectOption } from "@/components/ui/native-select";
import { EmptyState, ErrorState, Loading } from "../components/states";
import {
  discovery,
  DiscoveryPostCardView,
  discoveryLinkState,
  runDiscoverySearch,
  tracker,
  type AccessLevelFilter,
  type DiscoveryPostCard,
  type SearchSort,
} from "../intelligence";
import { channelPath, postPath, searchPath } from "../paths";

const PAGE_SIZE = 12;

const ACCESS_FILTERS: { value: AccessLevelFilter; label: string }[] = [
  { value: "all", label: "All posts" },
  { value: "public", label: "Public" },
  { value: "group", label: "Members" },
  { value: "ppv", label: "Pay-per-view" },
];

const SORT_OPTIONS: { value: SearchSort; label: string }[] = [
  { value: "relevance", label: "Relevance" },
  { value: "newest", label: "Newest" },
  { value: "oldest", label: "Oldest" },
  { value: "title", label: "Title" },
];

function SiteSearchInput({ className, initialValue }: { className?: string; initialValue: string }) {
  const navigate = useNavigate();
  const containerRef = useRef<HTMLDivElement>(null);
  const [value, setValue] = useState(initialValue);
  const [debounced, setDebounced] = useState(initialValue);
  const [open, setOpen] = useState(false);

  useEffect(() => {
    const timer = window.setTimeout(() => setDebounced(value.trim()), 180);
    return () => window.clearTimeout(timer);
  }, [value]);

  useEffect(() => {
    if (!open) return;
    const onPointerDown = (event: PointerEvent) => {
      if (containerRef.current && !containerRef.current.contains(event.target as Node)) {
        setOpen(false);
      }
    };
    document.addEventListener("pointerdown", onPointerDown);
    return () => document.removeEventListener("pointerdown", onPointerDown);
  }, [open]);

  const suggestions = useQuery({
    queryKey: ["ui-discovery-suggest", debounced],
    enabled: open && debounced.length > 0,
    queryFn: ({ signal }) =>
      discovery.search<DiscoveryPostCard>(
        { query: debounced, surface: "search_suggest", limit: 6 },
        { signal },
      ),
    retry: false,
  });

  const hits = (suggestions.data?.items ?? []).filter((item) => Boolean(item.card?.id && item.card?.title));
  const trimmed = value.trim();

  const submit = (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    setOpen(false);
    navigate(searchPath(trimmed));
  };

  return (
    <div ref={containerRef} className={className ? `site-search ${className}` : "site-search"}>
      <form role="search" className="site-search-form" onSubmit={submit}>
        <HugeiconsIcon icon={Search01Icon} size={16} className="site-search-icon" aria-hidden="true" />
        <Input
          type="search"
          value={value}
          onChange={(event) => {
            setValue(event.target.value);
            setOpen(true);
          }}
          onFocus={() => setOpen(true)}
          onKeyDown={(event) => {
            if (event.key === "Escape") setOpen(false);
          }}
          placeholder="Search posts and creators"
          aria-label="Search posts and creators"
          className="site-search-input"
        />
        {value && (
          <Button
            type="button"
            variant="ghost"
            size="icon-sm"
            className="site-search-clear"
            aria-label="Clear search"
            onClick={() => {
              setValue("");
              setDebounced("");
              setOpen(false);
            }}
          >
            <HugeiconsIcon icon={Cancel01Icon} size={14} />
          </Button>
        )}
      </form>
      {open && trimmed.length > 0 && (
        <div className="site-search-menu" role="listbox" aria-label="Search suggestions">
          {suggestions.isPending ? (
            <div className="site-search-status">Searching…</div>
          ) : hits.length > 0 ? (
            hits.map((hit, idx) => {
              const card = hit.card!;
              const targetPath = postPath({ code: card.code, slug: "", path: card.path });
              const position = idx + 1;
              return (
                <Link
                  key={`${hit.system}:${hit.type}:${hit.id}`}
                  to={targetPath}
                  state={discoveryLinkState({
                    request_id: suggestions.data?.request_id,
                    position,
                    surface: "search_suggest",
                  })}
                  role="option"
                  className="site-search-item"
                  onClick={() => {
                    setOpen(false);
                    void tracker
                      .track({
                        event: "search_clicked",
                        subject: { system: hit.system, type: hit.type, id: hit.id },
                        surface: "search_suggest",
                        request_id: suggestions.data?.request_id,
                        position,
                        result_count: hits.length,
                        path: targetPath,
                      })
                      .catch(() => {});
                  }}
                >
                  <strong>{card.title}</strong>
                  {card.channel && <small>@{card.channel.slug}</small>}
                </Link>
              );
            })
          ) : (
            <div className="site-search-status">No instant post matches.</div>
          )}
          <button
            type="button"
            className="site-search-all"
            onClick={() => {
              setOpen(false);
              navigate(searchPath(trimmed));
            }}
          >
            <HugeiconsIcon icon={Search01Icon} size={14} />
            <span>Search all results for “{trimmed}”</span>
          </button>
        </div>
      )}
    </div>
  );
}

/** Instant post suggestions backed by User Intelligence discovery; Enter opens full results. */
export function SiteSearch({ className }: { className?: string }) {
  const [params] = useSearchParams();
  const initialValue = params.get("q") ?? "";
  return <SiteSearchInput key={initialValue} className={className} initialValue={initialValue} />;
}

function SearchResultsPane({ q }: { q: string }) {
  const [access, setAccess] = useState<AccessLevelFilter>("all");
  const [sort, setSort] = useState<SearchSort>("relevance");
  const [offset, setOffset] = useState(0);

  const searchQuery = useQuery({
    queryKey: ["ui-discovery-search", q, access, sort, offset],
    queryFn: ({ signal }) =>
      runDiscoverySearch(
        discovery,
        { query: q, access, sort, limit: PAGE_SIZE, offset },
        signal,
      ),
  });

  const data = searchQuery.data;
  const total = data?.result.total ?? 0;
  const hasMore = Boolean(data?.result.has_more);
  const hits = data?.hits ?? [];
  const rangeStart = hits.length > 0 ? offset + 1 : 0;
  const rangeEnd = offset + hits.length;

  return (
    <>
      <ChannelDirectory query={{ q, limit: 12 }} href={channelPath} />
      <div className="discovery-toolbar">
        <div className="discovery-filters" role="group" aria-label="Filter posts by access level">
          {ACCESS_FILTERS.map((option) => (
            <Button
              key={option.value}
              type="button"
              size="sm"
              variant={access === option.value ? "default" : "outline"}
              aria-pressed={access === option.value}
              onClick={() => {
                setAccess(option.value);
                setOffset(0);
              }}
            >
              {option.label}
            </Button>
          ))}
        </div>
        <div className="discovery-sort">
          <label htmlFor="discovery-sort-select" className="text-sm text-muted-foreground">
            Sort
          </label>
          <NativeSelect
            id="discovery-sort-select"
            size="sm"
            value={sort}
            aria-label="Sort posts"
            onChange={(event) => {
              setSort(event.target.value as SearchSort);
              setOffset(0);
            }}
          >
            {SORT_OPTIONS.map((option) => (
              <NativeSelectOption key={option.value} value={option.value}>
                {option.label}
              </NativeSelectOption>
            ))}
          </NativeSelect>
        </div>
      </div>
      {searchQuery.isPending ? (
        <Loading label="Searching posts…" />
      ) : searchQuery.isError ? (
        <ErrorState error={searchQuery.error} retry={() => void searchQuery.refetch()} />
      ) : hits.length > 0 ? (
        <>
          <div className="feed">
            {hits.map((hit, idx) => {
              const card = hit.card!;
              const position = offset + idx + 1;
              const targetPath = postPath({ code: card.code, slug: "", path: card.path });
              return (
                <DiscoveryPostCardView
                  key={`${hit.system}:${hit.type}:${hit.id}`}
                  card={card}
                  attribution={{
                    request_id: data?.result.request_id,
                    position,
                    surface: "search",
                  }}
                  onSelect={() => {
                    void tracker
                      .track({
                        event: "search_clicked",
                        subject: { system: hit.system, type: hit.type, id: hit.id },
                        surface: "search",
                        request_id: data?.result.request_id,
                        position,
                        result_count: total || hits.length,
                        path: targetPath,
                      })
                      .catch(() => {});
                  }}
                />
              );
            })}
          </div>
          {(offset > 0 || hasMore || total > PAGE_SIZE) && (
            <nav className="discovery-pagination" aria-label="Search result pages">
              <span className="text-sm text-muted-foreground">
                Showing {rangeStart}–{rangeEnd} of {total}
              </span>
              <div className="inline-actions">
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  disabled={offset === 0 || searchQuery.isFetching}
                  onClick={() => setOffset((prev) => Math.max(0, prev - PAGE_SIZE))}
                >
                  <HugeiconsIcon icon={ArrowLeft02Icon} data-icon="inline-start" />
                  Previous
                </Button>
                <Button
                  type="button"
                  size="sm"
                  variant="outline"
                  disabled={!hasMore || searchQuery.isFetching}
                  onClick={() => setOffset((prev) => prev + PAGE_SIZE)}
                >
                  Next
                  <HugeiconsIcon icon={ArrowRight02Icon} data-icon="inline-end" />
                </Button>
              </div>
            </nav>
          )}
        </>
      ) : (
        <EmptyState
          icon={Search01Icon}
          title={access !== "all" ? "No posts match this filter." : "No posts match."}
          action={
            access !== "all" ? (
              <Button
                variant="outline"
                size="sm"
                onClick={() => {
                  setAccess("all");
                  setOffset(0);
                }}
              >
                Show all posts
              </Button>
            ) : undefined
          }
        >
          {access !== "all" ? "Try another access filter or different search terms." : "Try other words, or a creator's name."}
        </EmptyState>
      )}
    </>
  );
}

export function SearchPage() {
  const q = (useSearchParams()[0].get("q") ?? "").trim();

  return (
    <>
      <div className="page-title">
        <h1>Search</h1>
      </div>
      <SiteSearch className="mb-4" />
      {q ? (
        <SearchResultsPane key={q} q={q} />
      ) : (
        <EmptyState icon={Search01Icon} title="Search posts and creators." />
      )}
    </>
  );
}
