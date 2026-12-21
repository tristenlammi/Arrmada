import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { api } from "../lib/api";
import { useMe } from "../lib/me";
import { Button, useToast } from "../ui";
import { Card } from "../pages/audiobooks/shared";

// EReaderPanel is "Read on your e-reader": the OPDS catalogue's address, the sign-in, and
// a line of setup for each reader app that speaks OPDS. Readers sign in with the person's
// Arrmada username and password (as listening apps do). Someone who only signs in with
// Plex or Jellyfin has no password yet, so the panel says where to set one.
//
// It's a lazy chunk on My shelf and Audiobooks → Apps & devices; nothing here is on a
// requester's first load.

/** Whether the person has an Arrmada password and may connect; undefined = look it up. */
export type ReaderPassword = { has: boolean; allowed: boolean } | null;

/** The catalogue's address on the origin this page was opened from. */
export function opdsAddress(origin: string): string {
  return `${origin.replace(/\/+$/, "")}/opds`;
}

export const READER_APPS: { name: string; where: string; how: string }[] = [
  { name: "KOReader", where: "Kobo (with KOReader), Kindle, PocketBook, Android", how: "Search → OPDS catalog → +, then the address, username and password." },
  { name: "Moon+ Reader", where: "Android", how: "Net Library → add a catalog, then the address; sign in when it asks." },
  { name: "Librera", where: "Android", how: "Library → Network (OPDS) → +, then the address; sign in when it asks." },
  { name: "Thorium Reader", where: "Windows, Mac, Linux", how: "Catalogs → Add OPDS feed, then the address; sign in when it asks." },
  // The stock Kobo software has no OPDS support, and its web browser can't answer the
  // catalogue's sign-in, so the honest route is a download and a USB cable.
  { name: "Kobo (stock reader)", where: "Kobo e-readers without KOReader", how: "Kobo's own software can't open this catalogue. On a computer, open the book in Arrmada (on My shelf, or its page in Books), pick Download for Kobo (KEPUB), then plug the Kobo in by USB and copy the .kepub.epub file onto it. Keep the name ending in .kepub.epub — that's what gives you Kobo's page numbers and reading stats." },
];

// CopyField is one value to type into the reader app, whole (it wraps rather than
// truncating: on a phone you need all of it), with a Copy button.
function CopyField({ label, value, note }: { label: string; value: string; note?: string }) {
  const toast = useToast();
  const copy = () => {
    const done = navigator.clipboard?.writeText(value);
    if (!done) { toast("Couldn't copy — select it and copy by hand.", { tone: "error" }); return; }
    done.then(() => toast(`${label} copied`, { tone: "good" }), () => toast("Couldn't copy — select it and copy by hand.", { tone: "error" }));
  };
  return (
    <div className="mb-2">
      <div className="text-xs font-semibold text-ink-faint">{label}{note ? ` · ${note}` : ""}</div>
      <div className="flex items-center gap-2">
        <code className="min-w-0 flex-1 break-all rounded-lg px-2.5 py-1.5 text-base" style={{ background: "var(--panel-2)", border: "1px solid var(--line)" }}>{value}</code>
        <Button size="sm" onClick={copy} aria-label={`Copy ${label.toLowerCase()}`}>Copy</Button>
      </div>
    </div>
  );
}

/** password: the person's password state (undefined: the panel looks it up). */
export function EReaderPanel({ password }: { password?: ReaderPassword }) {
  const { user, external } = useMe();
  // The Audiobooks page already has the answer; My shelf asks for it.
  const lookup = password === undefined;
  const [fetched, setFetched] = useState<ReaderPassword | undefined>(undefined);
  useEffect(() => {
    if (!lookup) return;
    let live = true;
    api.myAudio()
      .then((d) => { if (live) setFetched({ has: d.account_password ?? d.has_password, allowed: d.allowed }); })
      .catch(() => { if (live) setFetched(null); });
    return () => { live = false; };
  }, [lookup]);
  const known = lookup ? fetched : password;

  const address = opdsAddress(window.location.origin);
  const https = window.location.protocol === "https:";
  return (
    <Card title="Read on your e-reader" note="Browse the library in an e-reader app and download books straight to it.">
      {known && !known.allowed ? (
        <p className="m-0 text-base text-ink-dim">Your account isn't set up for reading apps. Ask an admin.</p>
      ) : (
        <>
          <CopyField label="Catalogue address (OPDS)" value={address} note={!https && !external ? "At home" : undefined} />
          {user?.username && <CopyField label="Username" value={user.username} />}
          <p className="m-0 mb-3 text-sm text-ink-dim">
            Password: your <b>Arrmada password</b>, the one you use on this site.
            {known?.has === false && <>{" "}Your account doesn't have one yet because you sign in with Plex or Jellyfin: <Link to="/me" className="font-semibold" style={{ color: "var(--accent-text)" }}>set a password on your Me page</Link>.</>}
          </p>
          <ul className="m-0 mb-3 flex list-none flex-col gap-1.5 p-0">
            {READER_APPS.map((a) => (
              <li key={a.name} className="rounded-lg px-3 py-2 text-sm" style={{ background: "var(--panel-2)", border: "1px solid var(--line-soft)" }}>
                <span className="font-semibold">{a.name}</span> <span className="text-ink-faint">· {a.where}</span>
                <span className="block text-ink-dim">{a.how}</span>
              </li>
            ))}
          </ul>
          <p className="m-0 text-sm text-ink-faint">
            {https
              ? "This is a secure (https) address, so it works away from home too."
              : "This address works on the home network. Away from home, use your https address instead — the password travels with every request, so never use plain http over the internet."}
            {" "}Apple Books can't open OPDS catalogues; menu names vary between app versions.
          </p>
        </>
      )}
    </Card>
  );
}
