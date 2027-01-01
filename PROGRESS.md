# Progress

The plan for the server's first version, in slices. Each slice works end to end, has tests and ends with `make check` green. The first version covers: accounts and first-run setup, adding a work from the metadata service and matching it on sources, unified chapters, the reader API and downloads.

- [x] **0. Scaffold:** Go module, `make` targets, lint, CI, release config, repo docs. `panelarr serve | migrate | healthcheck | version`; env and flag config; JSON/text logs; Prometheus metrics on a private listener (off by default); `/healthz` and `/readyz` with required and optional checks; PostgreSQL with goose, sqlc and pgx; spec-first REST API (`api/openapi.yaml`, oapi-codegen strict server) with RFC 9457 problem errors and a breaking-change check.
- [x] **1. Accounts and setup:** users (argon2id), roles admin and user, grants (`may_add`, `may_download`, `may_manage_matches`, allowed sources, content-rating ceiling); cookie sessions with CSRF protection; scoped personal API keys (hashed, shown once); rate-limited login; first-run gate (the first account becomes the admin); users admin; invite links; secrets encryption (used from slice 2); authorization from the spec with a test matrix over every operation; request validation against the spec; detailed health for admins; metrics via a `metrics:read` key.
- [x] **2. Metadata service:** connection over gRPC (admin key encrypted; or fixed by `PANELARR_META_URL`/`PANELARR_META_KEY`) and the wizard's check (reachable, key valid, admin scope, a provider with entries), with what to do when not ready and a "start sync" action; degraded (not down) while it isn't ready; catalogue search, browse and details through the server, filtered by the user's ceiling (unrated entries shown unless hidden); covers fetched and cached by the server (no SVG); authorization now runs before the generated code parses parameters.
- [x] **3. Source plugins (remote):** register plugin services (checked: reachable, speaks the contract), keys and settings encrypted, settings handed back after a plugin restarts (secret fields kept when left empty); sources synced with health every 5 minutes, absent ones kept; sources on/off; per-user visibility (allowed sources, ceiling, unknown ratings); popular, latest, search with filters, series, chapters and images through the server (signed, cached image links); plugin errors mapped (rate limits → 429 with Retry-After, site failures → 502 with the reason); degraded while a plugin is down.
- [x] **4. Jobs and events:** task queue on PostgreSQL (SKIP LOCKED claims, leases with heartbeat, retries with back-off and retry-after hints, permanent failures, de-duplication, per-kind and per-source caps, cancel, retry, pause, restart-safe); per-source limits from plugins' declared limits; named jobs with runs (schedules, params, cancel, skipped runs, retention, interrupted runs) following the shared jobs model; plugin sync and cleanups as jobs; the event stream with per-user audiences; job and task metrics.
- [x] **5. Works, libraries and matching:** add from the catalogue (one shared work per entry, one library entry per user); matching fans out per source (source limits apply), searches main then alternative titles by the source's language until candidates appear, scores each result's title against every title of the entry (sources may carry only one), fetches details (people, chapter count) of the best; auto-attaches a single exact-title + shared-author result, keeps the rest as candidates with evidence; fix match (attach, detach = reject for good, priority, by source and key, by URL asking every plugin with native resolvers first and flagging best-effort guesses, re-run); placeholder person names never count as a shared author; add from a source's browse page (clear entry → added with the series, else candidates); per-user visibility of works; library listing; work covers.
- [x] **6. Unified chapters and update checks:** each attached series' chapters kept as listed (per-source tab); canonical chapters by normalized number (numbers read from names when missing; volume by majority; unnumbered chapters kept as extras); a chosen copy per chapter with the reason (pin, preferred languages, healthy source, series priority, newest upload); chapters no source lists stay but unavailable; ghosts (chapters no attached series has any copy of, i.e. only a replaced or detached series had them) are deleted unless progress, a bookmark, a file, a pin or a pending download points at them; checks per series as tasks within source limits (scheduled every 6 hours with jitter, on demand, and when a series is attached); per-user "new" badges and events; an updates feed per user (chapters a later check found, newest first, with read and download state), the checks' state and a refresh of the whole library; works refreshed from the catalogue daily (merged entries logged).
- [x] **7. Reader API:** page lists and page images through the source's plugin (chosen copy, a named copy, or the first copy the user may use; source rate limits apply; page lists cached briefly); previous/next chapter in unified order; progress per user (last page marks read, synced to other devices by event), bulk read/unread, "continue" point, history; reader settings at global, source and work level (merged) and app preferences as client-owned JSON; chapter bookmarks per user (one or many at once, flagged and filterable in the chapter list, counted in the library). Queued work asked for again comes forward (no waiting out a retry back-off).
- [x] **8. Storage and downloads:** storage endpoints (local, S3-compatible; checked by a probe; default; encrypted secret; moving files between storages as a task; guarded removal); CBZ writer (stored pages, ComicInfo.xml, SHA-256, atomic, nothing partial left) with a naming template safe for SMB/NTFS; one download task per chapter, de-duplicated across users, within each source's limits; "download new chapters" per library entry; downloads list (own / all) with live progress; admin file deletion; the reader serves downloaded chapters from their file on any storage (ranged reads) and falls back to the source. Fixed a deadlock between concurrent chapter checks of one work (writes now take the work's lock).
- [x] **9. Hardening and packaging:**
  - [x] embedded web app per the web app's contract (root SPA fallback except API, feeds, assets, probes and metrics; immutable assets; its security headers; `make web` for a pinned release with checksum, `make web-local`, `PANELARR_WEB_DIR`);
  - [x] authorization and security review: every endpoint is covered by the matrix; API responses get `nosniff`, a `default-src 'none'` CSP and no framing; page images limited to raster types (no SVG from plugins or archives);
  - [x] container image: Dockerfile (distroless, non-root, `/config` and `/data`, port 8900, health check; sibling modules and the web build as named build contexts) and Dockerfile.release; GoReleaser publishes multi-arch `panelarr/server`. The full-stack compose lives outside this repo.

## Extensions, source languages, admin-only sources

Sources become an admin concern; plugins that host many sites get an extensions (packages) API with languages.

- [x] **S1. Admin-only sources:** listing sources and browsing one directly (popular, latest, search, filters, series, chapters) are admin endpoints; users see sources only on their works (sources with language and health, a series' chapters, covers). Signed source images and adding from a source stay open to users within their grants. The one deliberate break within v1, noted in the spec and [docs/api.md](docs/api.md).
- [x] **S2. Source filters, absent sources, work-scoped search:** `GET /sources` filters by plugin, enabled and present; sources turned off, absent or of a plugin turned off are skipped by matching, URL resolving, update checks (skipped, not failed), reading and downloads, while admins may still browse a source turned off to test it; chapter copies prefer usable sources and are chosen again for the affected works when a source changes, so works keep their history and move to other sources until it is back; `POST /works/{work_id}/sources/{source_id}/search` for users who may fix matches (within their source grants), results marked when the work knows them.
- [x] **S3. Packages:** for plugins with the `packages` capability, list what they offer (languages, versions, updates, content rating, offers, sources; filtered by the plugin) with the pending task per package; install (from a chosen offer), update and uninstall as `plugin.package` tasks (one at a time, unknown packages refused up front, bad packages fail for good); per-package languages; sources carry their providing package (filter by it), and an absent source whose language is turned off says so (`unavailable_reason: language`, "not available") apart from one no longer provided; the plugin is synced right after every change and again shortly after. Store failures map to `store_fetch_failed` / `store_invalid`, a refused request to `package_rejected`; a task keeps the plugin's reason and fails at once unless the store just couldn't be reached. Package icons through the server (signed links, the plugin's key only to its own address, raster up to 2 MiB, refreshed weekly).

- [x] **Who goes first at a source:** people before imports, downloads and update checks, and pages before covers, which now keep the source's image limits; background work still gets every fifth turn ([docs/matching.md](docs/matching.md#who-goes-first-at-a-source)). Lists are previewed beside backups.
- [x] **Library updates as runs:** what people read every 6 hours and everything once a day, or by hand for one's own library or, for admins, everyone's; followed and cancelled as a run, with admin settings for the conditions and intervals ([docs/updates.md](docs/updates.md)).
- [x] **Downloads don't keep people from a source:** a download holds its source's slot only while it reads the chapter's list of pages; as many tasks of a source run at once as before ([docs/downloads.md](docs/downloads.md#downloading)).
- [x] **Source search for users:** whoever may add series searches the sources they may use, one at a time, under `/search/sources`, within each source's limits, with results marked when they are already works ([docs/matching.md](docs/matching.md#searching-the-sources)).

## Shared network services and plugin settings

Solvers, proxies and network profiles live in Panelarr as options; admins assign profiles to a whole plugin, an extension, a source or a metadata provider (the most specific wins), and the server pushes them to plugins that can use them.

- [x] **S1. Solvers and proxies:** admin CRUD under `/network/solvers` and `/network/proxies`, checks before and after saving (a solver's state; a proxy's connection or a request through it), proxy passwords encrypted and never returned.
- [x] **S2. Profiles and assignments:** profiles built from them (shared or custom to one target), assignments at global, plugin, extension, source, meta and provider level, and the effective profile per source and provider.
- [x] **S3. Push to source plugins:** effective profiles pushed to plugins that declare the network profile service (solver only with the solver service), on change, for new sources and after a plugin restart; push state per source; the server's own source limits follow the profile.
- [x] **S4. Per-source settings:** a source's own settings through the API.
- [x] **S5. Metadata providers:** profiles pushed to meta per provider.
- [x] **S6. Page image retries:** failed page images (reader and downloads) tried again for errors that may pass, never for not found, a rejected key or a challenge, within the source's image limits and its retry-after (up to 30 s); 2 more attempts after 1 s and 3 s by default, set per extension with a per-source override (`…/image-retries`, effective value and its level).

## Connected services' admin

Everything an admin does in mihon-source's or meta's own admin can be done from Panelarr's admin, on that plugin's page, apart from their API clients and keys. mihon-source is reached through source-mihon with generic plugin capabilities; meta through its admin API with the key Panelarr holds.

- [x] **S1. Meta admin:** providers and sync runs, meta's health, jobs (the shared jobs view), duplicates review and its decision model, the search engine (secrets write-only throughout).
- [x] **S2. Custom solvers and proxies:** solvers and proxies custom to one plugin, extension, source or provider, like profiles; usable only by that owner's profiles and removed with its plugin.
- [x] **S3. Plugin jobs:** the shared jobs view for plugins with the `jobs` capability (`PluginJob*`, the server's job shapes with the plugin's own run IDs); run now on behalf of the admin, cancel.
- [x] **S4. Package origins and details:** origins (stores) with their state and refresh now, package details (signing fingerprint, API version, checksum, origin) and reload, the per-source health check switch (`health_checks` capability).

## Joining works that became one

When the metadata service merges two entries that each have a work, the two works can be joined. See [docs/joining.md](docs/joining.md).

- [x] **J1. The join:** everything of one work goes to the other in one transaction, for every user: library entries, reading, bookmarks, sources, chapters, downloads (files stay where they are), waiting tasks and imports; old work, chapter and copy IDs keep working; pairs that could be two series, or that a follower would lose sight of, are held back.
- [x] **J2. Finding pairs:** right after a merge and spread over the day, a list for admins, joining one or all safe ones, and a setting to do it automatically (off by default).

## Works without a metadata entry

A person can follow a series the catalogue doesn't have. See [docs/matching.md](docs/matching.md#works-without-a-metadata-entry).

- [x] **W1. Adding one:** from its source, on purpose; it is a work like any other without a content rating.
- [x] **W2. Matching it later:** in place or, when another work has the entry, by joining the two; with a preview, a way back, and an admin's word where somebody would lose sight of it. A job looks for entries: it takes a clear one and suggests the rest.

## Saved library views

Each user keeps named views of their own library (filters, sort, display). The server stores them; the web app still filters the whole library in the browser.

- [x] **S1. Recently updated:** library entries carry `last_updated_at`, when a later check last found one of the work's chapters that is available or that the user finished (the updates feed's "appeared"), for a "Recently updated" sort and an "updated within" filter.
- [x] **S2. Views storage and API:** `/me/library-views` (list, create, read, change, delete, order) with a validated definition, one default and an order per user, limits, and a `library_views.changed` event to the owner.
- [x] **S3. Content-rating filter:** `content_ratings` in a view's definition, an include-list of the meta ratings (`safe`, `suggestive`, `erotic`, `pornographic`, `unknown`); empty means any and is stored as absent. It only narrows: `GET /library` never lists works above the user's ceiling, whatever a view says.
- [x] **S4. Expressions:** `expression` in a view's definition and in the conditions of the frequent update, checked when saved, with `POST /library/matches` to apply one. See [docs/expressions.md](docs/expressions.md).

## Import from Suwayomi and Mihon

Users import their library and reading state from a Suwayomi or Mihon backup file into their own account: a preview first, then apply. See [docs/import.md](docs/import.md).

- [x] **S1. Sources by compat ID:** sources store the IDs plugins report they are known by in other apps (`compat_ids`, saved and updated on every sync, malformed ones dropped), shown to admins on the source calls; a lookup by compat ID that prefers sources the user may use, then the oldest plugin; `import` as a series origin.
- [x] **S2. Backup reader:** `internal/importer/mihonbackup` reads `.tachibk` backups (gzip or plain protobuf, Mihon's field numbers, other fields skipped) into series, chapters with read marks, bookmarks and last pages, history times, categories joined by order, source names and tracker links; streaming, with a limit on the file, the decompressed data, one message, every collection the model keeps and its text, so memory stays bounded for any input; clear errors for files that aren't backups, legacy JSON backups and backups with nothing in the library.
- [x] **S3. Preview:** `POST /me/imports` reads an uploaded backup (64 MiB, its own body limit) and keeps only the parsed series (`imports`, `import_items`), then the `import.preview` task matches each series: the same series on a work, then the source's details, then the backup's title, through the catalogue matching shared with adding from a source (`library.MatchEntry`); outcomes under the user's grants, package hints for missing sources; re-uploading the same file returns the earlier import, one running import per user, and one backup read at a time across the server (`429 busy` with `Retry-After`).
- [x] **S4. Apply and resolve:** `POST /me/imports/{id}/apply` (task `import.apply`, from `preview`, or again after a cancel or a failure to resume) adds each series' work to the user's library, re-checking their grants as they are then, with the backup's added date for new entries. It attaches the backup's series only where the shared work has none on that source and the user has `may_add` or `may_manage_matches` (never demoting or re-attaching a rejected one) and places read marks, pages, last-read times and bookmarks, by the source's chapter key, else by number, with an upsert that never loses newer reading (marks without any time may add rows or read marks, never move Panelarr's page or time). Chapters not known yet wait for the work's chapters (placed after each rebuild, retried with a backoff, given up after 24 hours). Re-applying reports `already_imported`; a restart resumes after the last series applied. `POST …/cancel` and `POST …/items/{idx}/resolve` (an entry, or skip; applied at once after apply). Also: at most 20 imports per user (`409 too_many_imports`), a paged import list, uploads that store rows as they are built so the gated section peaks at the read's own peak, and a startup sweep of leftover upload files.
- [x] **S5. Follow-ups:** a series on a work without an entry is changed in one step (a refused choice leaves it); series a source didn't answer for are applied last, counted on the import (`without_source`), and can be asked for again after applying (`POST …/attach`).

### Lists of titles

A second import format beside backups, over the same preview, choices and apply. See [docs/import.md](docs/import.md#importing-a-list).

- [x] **S1. Import a list:** the whole list format; a draft (`POST /me/imports/lists`, one open per user) filled in batches of 100 (`POST …/items`, a repeated `ref` replaces, a result per item) and previewed (`POST …/preview`), or a JSON file (`POST /me/imports/lists/upload`); items without a source are `ready`; `entry_id` is taken as chosen; chapters placed by number; fields only kept so far are counted in `summary.not_used_yet`.
- [x] **S4. Calm bulk adds:** works an import adds (from a backup or a list) are matched and first checked at a priority below downloads; asking for one brings it forward, the scheduled checks don't.
- [x] **S2. Match lists well:** by `entry_id`, by IDs at other sites when the title fits, by title and author, then by a single title with the same type and year (one off at most); any doubt is `needs_choice` with the reason; up to 100 choices in one call (`POST …/items/resolve`), matching `not_found` or `needs_choice` items again (`POST …/rematch`), candidates that say their type and whether they are in the library.
- [x] **S3. Reading for lists:** `read_through`, waiting without a deadline, dates that make sense in History; the report says what was `added` and what still waits.

## Single sign-on (OIDC)

Users sign in with an OpenID Connect provider next to their password; off unless configured. See [docs/configuration.md](docs/configuration.md#single-sign-on-oidc).

- [x] **O1. Login for linked users:** `PANELARR_OIDC_*` settings (the secret also from a file), validated at startup; discovery retried in the background and kept once it works, with an `oidc` health component; `GET /auth/methods`, `GET /auth/oidc/start` and `GET /auth/oidc/callback` with PKCE (S256), `state` and `nonce` in a sealed 10-minute cookie, a verified ID token (signature, issuer kept exactly as configured, audience and `azp`, expiry with 2 minutes' skew, nonce), flows finished once, allowed groups (from the token or userinfo), users found by issuer and subject only, disabled users refused, local `return_to` only (cleaned), a rate limit of its own that only callbacks matching their flow count against, so password login can't be locked out cross-site; `user_identities` and `sessions.auth_method`; audit log lines.
- [x] **O2. Linking, provisioning, roles, logout:** linking from the account page (`intent=link`: a same-site start from a session, linked only while that session lasts, never to a login someone else has, one login per provider), invites accepted with SSO (the invite's role and grants, used up), auto-provisioning (off by default; usernames cut to the allowed characters, `-2`, `-3`… on clashes; users without a password until they set one), roles synced from admin groups on each sign-in (never the last enabled admin, never without a groups claim), `/me/identities` and the admin identities endpoints (no unlinking the last way in; an admin's unlink ends SSO sessions), `PANELARR_OIDC_LOCAL_LOGIN=admins` (break-glass: admins always keep password login), provider logout (`PANELARR_OIDC_LOGOUT=provider`), `GET /system/auth`, `sso` and `has_password` on users; a forged callback no longer ends a flow in progress; an integration test against Dex in a container.
- [x] **O2b. Hardening:** link start bound to the session's CSRF token (`POST /auth/oidc/link`; the `GET` with `intent=link` only with `csrf_token`), `return_to` refused under `/api` (in any case or escaping), a concurrency test that two simultaneous role syncs keep an admin, the Dex test checks PKCE's `invalid_grant`, docs on switching to `LOCAL_LOGIN=admins` and on admin groups as the source of truth.
- [x] **O2c. Follow-ups:** a refused SSO start (`oidc_unavailable`, `invalid_return_to`, `invite_invalid`, `csrf_failed`, `cross_site`) redirects browser navigations to `/login?sso_error=<code>` (keeping a valid `return_to` as `redirect`; a link back to its `return_to`) instead of showing JSON, while API clients told apart by Fetch Metadata or `Accept` still get the problem; a test that admin groups decide the role of users created by SSO invites.

## AI assistants (MCP)

An optional `/mcp` endpoint lets an assistant search the catalogue and hand over a list to import. See [docs/mcp.md](docs/mcp.md).

- [x] **S5. Endpoint and catalogue tools:** off by default (`PANELARR_MCP_ENABLED`); stateless Streamable HTTP with the official Go SDK, personal API keys only, a checked `Origin`, a call rate per user; `search_catalogue` and `get_catalogue_entries`, which call the REST operations in the process.
- [x] **S6. Import tools:** the assistant adds a list, previews it, resolves what's unclear and applies it (only with the counts it showed); imports record their `origin`; a ready prompt is in [docs/mcp.md](docs/mcp.md).

## Working assumptions

Settled for now, cheap to change:

- Matching auto-attaches on an exact normalized title (any language) plus an author overlap; everything else becomes a candidate. Thresholds are settings.
- Variant choice: preferred languages first, then healthy sources, per-work source priority, preferred scanlators, latest upload. Settings, not code.
- Chapters group by normalized number; the volume is an attribute. Chapters without a number stay per source.
- Storage: local and S3-compatible first; several named storages with one default.
- Content ratings use the metadata service's scale; source ratings map onto it; "unknown" is shown unless an admin hides it.
- `POST /library/from-source` stays open to users (grants and `may_add` apply) although source browsing is for admins.
- The server keeps no language setting of its own: the plugin's settings and each package's settings decide which sources a plugin lists.
- The sibling modules (`source-api`, `meta`) are used through `replace` directives to local clones until they are published.

## Next

The first version is complete. Now: extensions, source languages and admin-only sources (above). Then what the plan brings (managed plugins, network profiles, search, trackers, backups).
