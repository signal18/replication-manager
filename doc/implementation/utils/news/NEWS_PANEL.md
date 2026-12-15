# The News panel

A panel of cards (Signal18 blog posts and announcements) at the top of the cluster list of the
dashboard. Its content is one JSON file, images embedded in it.

## Where the file comes from

| Source | Where | When it changes |
|---|---|---|
| embedded | `utils/news/default.json`, `go:embed` in the binary | at each release |
| delivered | `<monitoring-datadir>/.pull/news.json`, written by the back office in the instance's `-pull` repository, next to the plugins and the licence | at each pull (`applyPullDir`) |

The panel shown is the newer of the two by `generated` date (`news.Newer`; equal dates: the
embedded one). replication-manager makes **no network call** for it: the delivered file arrives
with the git pull the instance already does, and the images are data URIs inside the file, so the
browser fetches nothing either.

## Format (version 1)

```json
{
  "version": 1,
  "generated": "2026-12-15T10:00:00Z",
  "panel": {
    "title": "Partner News",
    "cards": [
      {"id": "blog-analytics-401", "kind": "blog", "title": "...", "text": "...",
       "image": "data:image/webp;base64,...", "link": "https://www.signal18.io/blog/...",
       "date": "2026-12-14", "cta": "Read the post", "from": "2026-12-14", "until": "2027-01-31"}
    ]
  }
}
```

- `kind: "sponsor"` is a sponsored card: it carries `sponsor_label` (required for that kind, 40
  characters, refused on any other kind). The GUI shows the label as the card's badge, a "Sponsored"
  mention and a dashed border: a sponsored card is never shown as a Signal18 card. The back office
  decides everything else (targeting, slots, review); repman only renders it.
- `kind` is otherwise a label and a style only. The GUI colours `blog`, `release`, `ad`, `cloud18`; any other
  kind is a generic card. Adding a kind needs no change in replication-manager.
- `from` / `until`: `YYYY-MM-DD`, UTC, both days included; a card outside its window is left out of
  the API answer (`File.Visible`, at each request). `until` before `from` refuses the file.
- `source` (`embedded` / `delivered`) is added by the API; it is never read from the file.

## Validation (`news.Parse`)

A file that breaks any rule is refused **whole**; nothing of it is shown.

| Rule | Bound |
|---|---|
| file size | 2 MB (`MaxFileBytes`), checked on the file size before reading it |
| `version` | 1 |
| `generated` | RFC 3339 |
| cards | 20 at most, `id` unique |
| `id` | required, 64 characters |
| `kind` | 32 characters |
| `title` | required, 120 characters; panel title 80 |
| `text` | 600 characters |
| `cta` | 40 characters |
| text fields | valid UTF-8, no control character but newline and tab |
| `link` | optional; absolute `https://` URL with a host, no credentials, 2048 bytes |
| `image` | optional; `data:image/png|jpeg|webp;base64,...`, decoded at most 200 KB, its first bytes match the declared type (PNG, JPEG, WebP magic). SVG is never accepted (a document that can carry scripts and fetch resources), nor GIF, nor a remote URL |
| dates | `date`, `from`, `until`: `YYYY-MM-DD` |

Lengths are counted in characters (runes), not bytes.

## Life cycle in the server (`server/server_news.go`)

- `loadNewsFromPull` runs at the end of `applyPullDir` (git pull and license-pull). It reads
  `news.json` with `readPullJSONMax` (the change detection by modification time and checksum the
  other `.pull` JSON files use, with the 2 MB bound instead of 8 MB).
  - valid: it becomes the delivered panel (`atomic.Pointer`, read by the API without a lock);
  - refused (too large, does not decode, breaks a rule, or `generated` more than 24 hours ahead of
    the server's clock: such a date would win over the embedded panel of every later release): the delivered panel read before is kept
    (or the embedded one), the reason is kept for GINF006, the checksum is dropped so that the next
    version, even the last valid one again, is read;
  - gone: no delivered panel, the embedded one is shown.
- Memory is bounded (F4, T18): one delivered panel at most (≤ 2 MB of file), the embedded one in
  the binary. Nothing accumulates.
- Nothing runs in the monitor loop but `ProduceNewsState`, which only reads two pointers.

## View counts

A view is one signed-in user seeing a card: the panel open and the card on screen (half of it, an
`IntersectionObserver`). The GUI posts the ids seen, once per card per browser session
(sessionStorage `news-viewed`), batched, to `POST /api/news/views {"cards": [...]}`.

`news.Views` (`utils/news/views.go`) counts the **distinct users per card per UTC day**:

- only ids of the panel shown (its visible cards), at most 20 per request and 20 cards per day;
- a user is told apart by a SHA-256 of a random per-process salt, the user name and the card id,
  kept in memory for the current day only (the set of a past day is freed at the day change), at
  most `ViewsDedupeMax` (10 000) entries. When the set is full the day is marked `dedupe_saturated`
  and further views are counted raw (one per card per browser session);
- 35 days kept (`ViewsDays`), older ones dropped at each call;
- nothing is counted when `news` is off, or for a request without a user;
- the handler only does a few map operations under one mutex: nothing touches the monitor loop.

No user name, login, IP or hash is ever written or reported: the report holds counts only.

### news-views.json (the report to the back office)

At the root of the instance's config repository (next to `default.toml`), which the back office
already harvests:

```json
{"version": 1, "generated": "2026-12-16T00:01:00Z",
 "days": [{"date": "2026-12-15", "cards": {"blog-x": {"views": 12}}, "dedupe_saturated": false}]}
```

- Written **only by the global save callback** (`SaveGlobalConfigs` → `writeNewsViewsFile`, T25)
  and staged with `default.toml` by the config-sync push (`manager.InstanceNewsViewsFile`). Never
  from the HTTP handler.
- **At most once a day** (T17): the gate runs the save callback every cycle; the file is written
  only when views were counted since the last write and the UTC day changed since it. The first
  write of a day carries the day before complete. At a clean stop (`flushOnSave`, set before the
  last synchronous save) the counts not written yet are written whatever the day, so a restart
  loses nothing but the current day's dedupe.
- Read back at the first use after a start (bounded to 1 MB; a file that does not decode is a WARN
  line and the counts start empty): the past days survive a restart; the day of its `generated`
  date counts as already written.
- What the trade-offs cost: the back office sees a day about a day late; a crash or a kill (no
  clean stop) loses the counts since the last write, up to a day; a restart forgets the current
  day's dedupe, so a user who saw a card before and after a restart that day counts twice (at most
  one extra view per user and card per restart); a saturated day counts raw. A clock stepped back
  keeps the days recorded ahead of it (still 35 days at most, the oldest dropped first).
- Default on: `news` is on by default, so an instance shows the panel and counts views unless the
  admin turns it off; the release notes say so. Counting has no switch of its own: `news` off
  stops both.
- The config-sync gate runs on the active replication-manager only: views counted on a standby
  are not reported.

## State

`GINF006` (instance level, INFO, never an alert): the delivered `news.json` is refused; it names the
panel shown (its `generated` date and source) and the reason. It stays open while the refused file
is the one in the pull repository and the setting is on. A refused news file is the back office's
fault and asks nothing of the operator, so it is an information, not a warning (T3, T4).

## API

`POST /api/news/views` (body at most 4 KB): same middleware and same reasoning as the GET below;
any signed-in user may post. Answer `{"counted": N}`.


`GET /api/news` (HTTP dashboard and HTTPS API routers), behind `validateTokenMiddleware`: any
signed-in user, as `/api/whoami`. It is a read with no grant: no rule in `cluster_acl_rules.go`,
because the route is not under a cluster and `IsURLPassACL` is not on its path (the rule tables
govern cluster, settings, database, proxy and app routes). Answer: the panel (`news.File`), or `{}`
when `news` is off or no panel is valid.

## Off switch

`news` (bool, default `true`, `scope:"server"`): an instance setting, changed by the local admin in
Global Settings (`switchRepmanSetting` / `setRepmanSetting`; the row is in the HTTP & API tab), persisted like the other global
settings, immutable when set in the configuration file under `/etc`. Off: no panel, no pill, the
API answers `{}`, no GINF006, and no view is counted. The delivered file is still read at each pull (cheap, bounded), so
switching it on shows the right panel at once.

## GUI

`share/dashboard_react/src/Pages/ClusterList/NewsPanel.jsx`, above the Clusters accordion:
collapsible, a red pill with the number of unread cards. Read state per browser in localStorage
(`news-read`: the ids read, pruned to the cards shown, 200 at most; `news-open`: left open or
closed). Open by default while a card is unread. Text is rendered as text (never
`dangerouslySetInnerHTML`); links open in a new tab with `rel="noopener noreferrer"`; the GUI checks
again that a link is https and an image a PNG/JPEG/WebP data URI.

## The embedded panel

`utils/news/default.json`, refreshed at each release from the 2 latest posts of the blog RSS feed (the back office delivers 2 too):
title, a one-line text, the link, an image made small (WebP, 480 px wide) from the post's own image
when it has one. No invented announcement: at most one generic card for Cloud18.
`TestEmbeddedIsValid` fails the build of a release whose embedded panel does not validate.

## Tests

- `utils/news/news_test.go`: valid files (every image type, unknown kind), every refusal (sizes,
  lengths, SVG, GIF, remote image, type mismatch, http and javascript links, dates, duplicates, 21
  cards, oversized file), newer-wins, the from/until window, the embedded panel valid.
- `utils/news/views_test.go`: the sponsor card rules, distinct users per day, no identity in the
  report, the 20-card, dedupe (saturation, raw count) and 35-day bounds, the past day's set freed,
  the counts read back.
- `server/server_news_test.go`: views only for the panel's cards, none with news off or without a
  user, news-views.json written once a day, again the next day and at a clean stop, read back at a
  restart; newer-wins between embedded and delivered through the pull, an
  invalid delivered file keeps the previous panel, the same valid file read again after a refusal,
  the file gone, the off switch (switch and set, API `{}`, scope server).

## Layout (2026-12-15, maintainer's choice)

The panel is titled "Partner News" (the panel title of the JSON; "Partner News" when absent). It
shows one row of three columns, by the card's `kind`:

| Column | Kinds |
|---|---|
| Signal18 | every kind but the two below: our blog posts, announcements, `exclusive` offers, sponsored cards |
| MariaDB | `mariadb` (MariaDB Foundation articles) |
| PostgreSQL | `postgresql` (PostgreSQL community news) |

Row n shows the n-th card of each column (a shorter column starts again from its first card; an
empty column keeps its place). The row advances every 10 seconds while the panel is open, and
pauses while the pointer is on it; arrows move by hand. Every card names its source (Signal18, MariaDB, PostgreSQL); a card of kind `exclusive` also carries the
"★ Exclusive" badge and an orange frame. 3 columns on a wide screen, 2 below 1100 px, 1 below
640 px. Only the cards of the row on screen are counted as seen.
