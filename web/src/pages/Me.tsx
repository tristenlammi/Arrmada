import { lazy, Suspense, useEffect, type ReactNode } from "react";
import { Link, useLocation } from "react-router-dom";
import { PageHeader } from "../components/PageHeader";
import { lazyPage } from "../lib/lazyPage";
import { useMe } from "../lib/me";
import { signOut } from "../lib/session";
import type { UserRole } from "../lib/api";
import { Page } from "../ui/Page";

// "Get notified": push on this device, then a personal Apprise link under Advanced. The
// bell's Settings button lands here (/me#notifications).
const NotificationSettings = lazyPage(() => import("../components/NotificationSettings"), "NotificationSettings");
// Linking your Plex account (Discover's "Recommended for you", Sign in with Plex). Its own
// chunk, with the Plex sign-in code behind it.
const PlexAccountLink = lazy(() => import("../components/PlexAccountLink"));
// Linking your Jellyfin user (Sign in with Jellyfin lands here), with its sign-in sheet.
const JellyfinAccountLink = lazy(() => import("../components/JellyfinAccountLink"));
// Your password, two-factor sign-in and your other devices (every role).
const AccountSettings = lazyPage(() => import("../components/AccountSettings"), "AccountSettings");
// Your Kindle's address, for Send to Kindle on My shelf or, for staff, the book page
// (anyone requester and up).
const KindleCard = lazyPage(() => import("../components/Kindle"), "KindleCard");
// Your personal API keys, for scripts and apps (every role). Its own chunk, so the
// requester's first load doesn't grow.
const PersonalApiKeys = lazyPage(() => import("../components/PersonalApiKeys"), "PersonalApiKeys");
// Your private calendar link for Google / Apple Calendar (LAN only, like the Calendar).
const CalendarFeedPanel = lazyPage(() => import("../components/CalendarFeed"), "CalendarFeedPanel");

const ROLE: Record<UserRole, string> = {
  admin: "Admin",
  manager: "Manager",
  requester: "Can request",
  readonly: "Can browse",
};

// Me is the one page about you: who you're signed in as, how Arrmada reaches you, and the
// places that don't get a tab of their own. It's the phone's last tab, the avatar menu's
// first item and the staff sidebar's name. Each part is its own MeSection, in this order,
// so later work slots in without a second account page:
//   Get notified — the one push switch for this device, with a plain answer when it can't
//                  be on, then Apprise under Advanced;
//   Media servers — link your Plex account (PLEX-14; plex.tv's redirect comes back here)
//                  and your Jellyfin user;
//   Send to Kindle — your Kindle's address (Books on, requester and up);
//   Calendar feed — your private link for Google / Apple Calendar (not from outside);
//   Account      — change your password (or set a first one after Plex sign-in), two-factor
//                  sign-in, and sign out your other devices;
//   Personal API keys — keys a script or app (n8n, Home Assistant) uses to act as you;
//   More, Sign out.
export function Me({ chrome = false }: { chrome?: boolean }) {
  const { user, external, booksEnabled } = useMe();
  const name = user?.username || "Guest";
  const kindle = booksEnabled && !!user && user.role !== "readonly";
  useHashScroll();
  return (
    <>
      {chrome && <PageHeader title="Me" crumb={null} />}
      <Page className="py-5">
        <div className="flex max-w-form flex-col gap-5">
        <div className="flex items-center gap-3.5">
          <span className="grid h-14 w-14 flex-none place-items-center rounded-full text-3xl font-bold" style={{ background: "var(--accent-soft)", color: "var(--accent-text)", border: "1px solid var(--accent-line)" }} aria-hidden>
            {(name[0] ?? "?").toUpperCase()}
          </span>
          <div className="min-w-0">
            <h1 className="m-0 truncate text-2xl font-bold">{name}</h1>
            {user && <div className="text-base text-ink-dim">{ROLE[user.role] ?? user.role}</div>}
          </div>
        </div>

        <MeSection id="notifications" title="Get notified">
          <Suspense fallback={<Loading />}>
            <NotificationSettings />
          </Suspense>
        </MeSection>

        <MeSection id="media-servers" title="Media servers">
          <Suspense fallback={<Loading />}>
            <PlexAccountLink variant="me" />
          </Suspense>
          <Suspense fallback={null}>
            <JellyfinAccountLink />
          </Suspense>
        </MeSection>

        {kindle && (
          <MeSection id="kindle" title="Send to Kindle">
            <Suspense fallback={<Loading />}>
              <KindleCard />
            </Suspense>
          </MeSection>
        )}

        {!external && (
          <MeSection id="calendar-feed" title="Calendar feed">
            <div className="p-3.5">
              <Suspense fallback={<Loading />}>
                <CalendarFeedPanel />
              </Suspense>
            </div>
          </MeSection>
        )}

        <MeSection id="account" title="Account">
          <Suspense fallback={<Loading />}>
            <AccountSettings />
          </Suspense>
        </MeSection>

        <MeSection id="api-keys" title="Personal API keys">
          <Suspense fallback={<Loading />}>
            <PersonalApiKeys />
          </Suspense>
        </MeSection>

        <MeSection id="more" title="More">
          {/* Calendar has no phone tab while Requests does; from outside the network the
              server doesn't serve it at all. */}
          {!external && <MeRow to="/calendar">Calendar</MeRow>}
          <MeRow to="/audiobooks?tab=apps">Audiobook apps</MeRow>
        </MeSection>

        <MeSection id="session">
          <button onClick={() => { void signOut(user?.id); }} className="flex min-h-[48px] w-full items-center px-3.5 text-left text-md font-semibold" style={{ color: "var(--reject-text)" }}>
            Sign out
          </button>
        </MeSection>
        </div>
      </Page>
    </>
  );
}

function Loading() {
  return <div className="px-3.5 py-3 text-sm text-ink-faint">Loading…</div>;
}

// Older names of a section, for links made before it was renamed: the Plex card became
// Media servers (Plex and Jellyfin).
const SECTION_ALIAS: Record<string, string> = { plex: "media-servers" };

// useHashScroll brings /me#notifications (the bell's Settings button) to its section. The
// router doesn't scroll to a hash, and the bell can send you here from /me itself.
function useHashScroll() {
  const { hash } = useLocation();
  useEffect(() => {
    const id = hash.slice(1);
    if (id) document.getElementById(SECTION_ALIAS[id] ?? id)?.scrollIntoView({ block: "start" });
  }, [hash]);
}

// MeSection is one card on the Me page; id makes it linkable (/me#notifications).
export function MeSection({ id, title, children }: { id: string; title?: string; children: ReactNode }) {
  return (
    <section id={id} aria-label={title} className="scroll-mt-4">
      {title && <h2 className="m-0 mb-2 px-1 font-mono text-2xs font-bold uppercase tracking-[0.12em] text-ink-faint">{title}</h2>}
      <div className="overflow-hidden rounded-xl" style={{ background: "var(--panel)", border: "1px solid var(--line)" }}>
        {children}
      </div>
    </section>
  );
}

function MeRow({ to, children }: { to: string; children: ReactNode }) {
  return (
    <Link to={to} className="flex min-h-[48px] items-center justify-between gap-2 px-3.5 text-md font-medium [&+&]:border-t [&+&]:border-[var(--line-soft)]" style={{ color: "var(--ink)" }}>
      {children}
      <svg width="14" height="14" viewBox="0 0 24 24" fill="none" aria-hidden style={{ color: "var(--ink-faint)" }}><path d="M9 6l6 6-6 6" stroke="currentColor" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" /></svg>
    </Link>
  );
}
