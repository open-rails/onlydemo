import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useSearchParams } from "react-router-dom";
import { AccountSecurity } from "@openrails/auth-ui";
import { AccountBilling } from "@openrails/billing-ui";
import { HugeiconsIcon } from "@hugeicons/react";
import {
  Add01Icon,
  Book02Icon,
  Settings02Icon,
} from "@hugeicons/core-free-icons";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { billing, request } from "../api";
import { contentkit } from "../media";
import { ContentKitError } from "@openrails/contentkit-ui/client";
import { Badge } from "@/components/ui/badge";
import { AccountBillingScope } from "../billing";
import type { AppConfig } from "../models";
import { useMyChannels } from "../roles";
import { usePublicImage } from "@openrails/contentkit-ui/react";
import { ChannelAvatar, ChannelCover } from "@openrails/contentkit-ui";
import {
  EmptyState,
  ErrorState,
  Loading,
} from "../components/states";
import { AvatarUpload } from "@openrails/contentkit-ui";
import { Card, CardContent } from "@/components/ui/card";
import { UserAvatar } from "../components/cards";
import { userRef } from "../media";
import { useAuth } from "../session";
import { channelPath, channelsPath, newChannelPath, postByIDPath } from "../paths";
import { VerifyEmailBanner } from "../verify";
import { AccountNotifications } from "../components/notifications";

const titles: Record<string, string> = {
  library: "Purchased",
  billing: "Billing",
  notifications: "Notifications",
  channels: "My channels",
  settings: "Account",
};
export function AccountPage() {
  const [search, setSearch] = useSearchParams();
  const tab = search.get("tab") || "library";
  const auth = useAuth();
  const user = auth.user!;
  return (
    <>
      <div className="page-title">
        <Link to="/me?tab=settings" aria-label="Change your avatar">
          <UserAvatar user={user} className="avatar-lg" />
        </Link>
        <h1>{titles[tab] || "Account"}</h1>
        <span className="muted">@{user.username}</span>
      </div>
      <Tabs value={tab} onValueChange={(value) => setSearch({ tab: String(value) })} className="my-4">
        <TabsList variant="line" aria-label="Account sections" className="w-full overflow-x-auto">
          {Object.entries(titles).map(([key, label]) => (
            <TabsTrigger key={key} value={key}>
              {label}
            </TabsTrigger>
          ))}
        </TabsList>
      </Tabs>
      {tab === "notifications" && <AccountNotifications />}
      {tab === "library" && <Library />}
      {tab === "channels" && <MyChannels />}
      {tab === "billing" && <Billing />}
      {tab === "settings" && <AccountSettings user={user} />}
    </>
  );
}
// The posts the viewer bought, from OpenRails entitlements: deleted ones stay.
function Library() {
  const auth = useAuth();
  const config = useQuery({
    queryKey: ["config"],
    queryFn: () => request<AppConfig>("/api/v1/config", {}, false),
  });
  const appId = config.data?.app_id ?? "";
  const library = useInfiniteQuery({
    queryKey: ["library", auth.user?.id, appId],
    initialPageParam: "",
    queryFn: ({ pageParam }) => billing.getEntitlements({ limit: 50, cursor: pageParam || undefined, prefix: `${appId}:content:` }),
    getNextPageParam: (last) => last.next_cursor || undefined,
    enabled: !!appId,
  });
  const versions = [...new Set((library.data?.pages.flatMap((page) => page.data) ?? []).map((item) => item.entitlement.split(":")[2]).filter(Boolean))];
  if (config.isPending || library.isPending) return <Loading />;
  if (config.error) return <ErrorState error={config.error} retry={() => void config.refetch()} />;
  if (library.error) return <ErrorState error={library.error} retry={() => void library.refetch()} />;
  if (!versions.length)
    return (
      <EmptyState
        icon={Book02Icon}
        title="Nothing unlocked yet."
        action={
          <Button nativeButton={false} render={<Link to={channelsPath} />}>
            Explore creators
          </Button>
        }
      >
        Your active purchased access appears here. Deleted content is recoverable for 30 days; payment history is retained separately.
      </EmptyState>
    );
  return (
    <>
      <ul className="library-list">
        {versions.map((version) => <PurchasedPost key={version} version={version} />)}
      </ul>
      {library.hasNextPage && (
        <div className="pagination">
          <Button variant="outline" disabled={library.isFetchingNextPage} onClick={() => void library.fetchNextPage()}>
            {library.isFetchingNextPage && <Spinner data-icon="inline-start" />}
            Older purchases
          </Button>
        </div>
      )}
    </>
  );
}
function PurchasedPost({ version }: { version: string }) {
  const auth = useAuth();
  const post = useQuery({ queryKey: ["purchased-post", auth.user?.id, version], queryFn: () => contentkit.contents.getByVersion(version), retry: false });
  if (post.error instanceof ContentKitError && post.error.status === 404) return <li>This purchased post is no longer available. Its payment remains in Billing.</li>;
  if (post.error) return <li><ErrorState error={post.error} retry={() => void post.refetch()} /></li>;
  const href = post.data ? `${postByIDPath(post.data.id)}?v=${encodeURIComponent(version)}` : "#";
  return <li><Link to={href}>{post.data?.title || "Purchased post"}</Link>{post.data?.state === "deleted" && <Badge variant="outline">Deleted by its creator</Badge>}</li>;
}

function MyChannels() {
  const channels = useMyChannels();
  return (
    <>
      <div className="section-heading">
        <div>
          <h2>Channels you run</h2>
          <p>Only channels where you can manage or edit publication appear here.</p>
        </div>
        <Button nativeButton={false} render={<Link to={newChannelPath} />}>
          <HugeiconsIcon icon={Add01Icon} data-icon="inline-start" />
          Create channel
        </Button>
      </div>
      {channels.isPending ? (
        <Loading />
      ) : channels.error ? (
        <ErrorState error={channels.error} retry={() => void channels.refetch()} />
      ) : channels.data?.length ? (
        <div className="suggested-list">
          {channels.data.map(({ group, role }) => (
            <Link to={channelPath(group)} key={group.id} className="suggested-item">
              <ChannelCover channel={group} className="cover" />
              <span className="suggested-info">
                <ChannelAvatar channel={group} className="avatar" />
                <span>
                  <strong>{group.name}</strong>
                  <small>
                    @{group.slug} · {role === "owner" ? "Owner" : "Editor"}
                  </small>
                </span>
              </span>
            </Link>
          ))}
        </div>
      ) : (
        <EmptyState icon={Settings02Icon} title="No editorial channels yet.">
          Create a channel or accept an editor invitation to start publishing.
        </EmptyState>
      )}
    </>
  );
}
function Billing() {
  const config = useQuery({
    queryKey: ["config"],
    queryFn: () => request<AppConfig>("/api/v1/config", {}, false),
  });
  if (config.isPending) return <Loading />;
  return (
    <AccountBillingScope>
      <AccountBilling
        plansHref={channelsPath}
        defaultCountry={config.data?.country || undefined}
      />
    </AccountBillingScope>
  );
}
function AccountSettings({ user }: { user: { id: string; username: string } }) {
  const navigate = useNavigate();
  const avatar = usePublicImage(userRef(user.id), "avatar");
  return (
    <>
      <VerifyEmailBanner />
      <Card className="mb-6">
        <CardContent>
          <AvatarUpload
            item={userRef(user.id)}
            image={avatar.isDefault ? null : avatar.image}
            label="Profile photo"
          />
        </CardContent>
      </Card>
      <AccountSecurity onDeleted={() => navigate("/")} />
    </>
  );
}
