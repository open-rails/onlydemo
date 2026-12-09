import { useMemo } from "react";
import { NotificationBell, NotificationInbox } from "@openrails/user-intelligence-ui";
import { createInboxClient, type NotificationItem } from "@openrails/user-intelligence-ui/client";
import { useSession } from "@openrails/auth-ui/react";
import { BillingNotification, isBillingNotification } from "@openrails/billing-ui";
import { auth } from "../api";

const titles: Record<string, string> = {
  "comment.reply": "Someone replied to your comment",
  "comment.liked": "Someone liked your comment",
};

function renderItem(item: NotificationItem) {
  if (isBillingNotification(item))
    return (
      <BillingNotification
        item={item}
        appearance={{ theme: "inherit" }}
        actions={{
          update_payment_method: "/me?tab=billing",
          authenticate_payment: "/me?tab=billing",
          manage_billing: "/me?tab=billing",
          resubscribe: "/me?tab=billing",
        }}
      />
    );
  return titles[item.kind] ? <p>{titles[item.kind]}</p> : null;
}

function useViewer() {
  const session = useSession();
  return session.status === "authenticated" ? session.userId : null;
}

function useInboxClient(viewer: string | null) {
  return useMemo(
    () => (viewer ? createInboxClient({ baseUrl: "/api/v1", fetch: auth.authFetch }) : null),
    [viewer],
  );
}

export function InboxBell() {
  const viewer = useViewer();
  const client = useInboxClient(viewer);
  return viewer && client ? (
    <NotificationBell
      key={viewer}
      client={client}
      appearance={{ theme: "inherit" }}
      renderItem={renderItem}
    />
  ) : null;
}

export function AccountNotifications() {
  const viewer = useViewer();
  const client = useInboxClient(viewer);
  return viewer && client ? (
    <NotificationInbox
      key={viewer}
      client={client}
      appearance={{ theme: "inherit" }}
      renderItem={renderItem}
    />
  ) : null;
}
