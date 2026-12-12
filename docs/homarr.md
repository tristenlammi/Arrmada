# Arrmada on a Homarr dashboard

[Homarr](https://homarr.dev) is a dashboard for a homelab. Homarr 2 has **Custom Widgets**:
a JSON file that says which API to call and how to draw the answer. Arrmada comes with one,
[`arrmada-homarr-widget.json`](arrmada-homarr-widget.json), built on the same read-only
summary as the [Homepage widget](homepage.md), with the same widget key. It shows:

- library counts: movies and shows, and if you want them episodes, books and music (artists,
  albums, tracks)
- what's wanted (with a breakdown), what needs you and requests waiting
- the download queue (downloading, seeding, and stalled, paused or errored when there are
  any), download and upload speed, and a red badge when the download client can't be read
- health errors and warnings
- free space on the fullest disk and across all of them
- the running version, with **Up to date** or **Update** when the update check is on

Every part except the movie and show counts has its own switch in the widget's settings.

It shows **counts only**. It never shows a title, a person's name, a folder or anything about
what anyone watches or listens to.

It needs Homarr 2: the file is in Homarr 2's Custom Widget format (`homarr-custom-widget-v2`).
The file passes the import checks of Homarr v2.12.0 and v2.16.0.

## Set it up

### 1. Make a widget key in Arrmada

As an admin, open **Settings → System → Dashboard widget** and press **Make widget key**.
It's the same key the Homepage widget uses, so if you already have one, use that. The card
offers a `services.yaml` entry for Homepage; for Homarr you only need **Copy key only**.

The key is shown **once**. Arrmada keeps only a fingerprint of it, so it can't be read back
later. If you lose it, press **Make a new key** (the old one stops working straight away)
and enter the new one in Homarr (step 4). **Turn off** stops the widget altogether.

### 2. Get the widget file

Download [`docs/arrmada-homarr-widget.json`](arrmada-homarr-widget.json) from this repository
(on GitHub, open it and use **Download raw file**). It has no key in it, only the example
address `http://192.168.1.10:7878`, which you replace in the next step.

### 3. Import it into Homarr

As a Homarr admin, open **Management → Custom widgets** and press **Import**, then choose the
file. You can also copy the file's contents and paste them with Ctrl+V (Command+V on a Mac)
anywhere on that page.

Homarr shows a review before it imports. For this widget it should say:

| | |
| --- | --- |
| Base origin | `http://192.168.1.10:7878` (you change it below) |
| Authentication | `apiKeyHeader` (the key goes in the `X-Api-Key` header) |
| HTTP methods | `GET` only |
| Required board permissions | `view` |

It has no actions, so it can't change anything in Arrmada.

### 4. Point it at your Arrmada and add the key

While importing, Homarr asks you to configure the widget's API source:

1. Replace the suggested URL with the address **Homarr's server** uses to reach Arrmada (see
   [Which address](#which-address)), with no path after it, e.g. `http://arrmada:7878` or
   `http://192.168.1.10:7878`. Tick the box confirming the URL is right for your Homarr.
2. Enter the widget key from step 1 (`arrw_…`) as the API key.

Homarr stores the key encrypted, apart from the widget. It's never in an export of the
widget, so you can share an export without giving the key away.

You can import without the key and add it later: the widget shows an error until you do. To
change the address or the key later, open **Management → Custom widgets**, then
**Actions → Configure sources** on the Arrmada widget.

### 5. Put it on a board

Edit a board, add an item and pick **Custom widget**, then choose **Arrmada**. Its settings
have the switches below and a **Refresh interval** in seconds. Anything from 30 to 60 is
fine: Arrmada works out the answer at most every 15 seconds anyway.

| Switch | On at first | Shows |
| --- | --- | --- |
| Show episodes | off | `episodes` |
| Show books | on | `books` |
| Show music | off | `artists`, `albums`, `tracks` (all 0 while the Music module is off) |
| Show wanted, needs you and requests | on | `wanted.*`, `needs_you`, `requests_pending` |
| Show the download queue | on | `queue.downloading`, `queue.seeding`, `queue.stalled`, `queue.paused`, `queue.errored`, `queue.ok` |
| Show download and upload speed | on | `queue.down_speed`, `queue.up_speed` (needs the queue switch on too) |
| Show health | on | `health.status`, `health.errors`, `health.warnings` |
| Show free disk space | on | `disk.lowest_free_bytes`, `disk.lowest_free_pct`, `disk.free_bytes`, `disk.total_bytes` |
| Show version and updates | on | `version`, `update_available`, `latest_version` |

`movies` and `shows` are always shown. What each field means is in
[the Homepage page's field list](homepage.md#every-field); it's the same answer.

Sizes and speeds are in binary units (1 GiB = 1024 MiB), like most download clients.

### Public boards

Homarr lets **anyone who can see a board** run its Custom Widgets' requests, including people
who aren't signed in when the board is public. Homarr adds the key on its server, so a
visitor never sees it, but they do see the counts. If that matters to you, put the widget
on a board that isn't public.

## Which address

Homarr calls Arrmada from **its own server**, not from your browser, and Arrmada only answers
the widget on your home network. So the source URL must be an address Homarr's container can
reach Arrmada on directly:

- **Both on the same Docker network** (the same Compose project, or a shared network): use
  the container name, e.g. `http://arrmada:7878`.
- **Otherwise:** the Arrmada host's LAN address, e.g. `http://192.168.1.10:7878`.

Don't use your outside (tunnel or reverse-proxy) address: a request that arrives from outside
your network is refused.

## If it shows an error

| The widget says | What to do |
| --- | --- |
| Arrmada refused the widget key | The key is wrong, was replaced, or the widget was turned off in Arrmada. Make a new key (step 1) and enter it under **Configure sources**. |
| Arrmada only answers the widget on your home network | The source URL is an outside address. Use the LAN address or container name. |
| Too many wrong keys from this address | Arrmada got 30 wrong keys from Homarr's address within a minute. Fix the key, then wait a minute. |
| Anything else, or it never loads | Check that Homarr's container can reach the source URL, and that it has no path after the port. |

## Make your own

The file is an ordinary Homarr Custom Widget, so you can open it in Homarr's editor and change
it. If you'd rather start from scratch, everything it needs is:

- an API source whose base URL is your Arrmada address, with **API key header** authentication
  using the header name `X-Api-Key` (bearer authentication works too)
- one `GET` request to `/api/v1/widget/homepage`

The answer and every field are described in [the Homepage page](homepage.md#every-field).

## Security

The widget key works the same way as it does for Homepage (see
[Security on the Homepage page](homepage.md#security)): it opens this one read-only route and
nothing else, only admins can make it, and the answer is counts only. Treat it like a
password anyway: anyone who has it, on your network, can see the counts.
