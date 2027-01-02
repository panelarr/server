# The API

The Panelarr server's REST API is a **public client API**: the web app is one client among others, and everything it does goes through the same documented endpoints.

- **Contract:** [`api/openapi.yaml`](../api/openapi.yaml) (OpenAPI 3.1). A running server also serves it at `GET /api/v1/openapi.json`.
- **Base path:** `/api/v1`. Breaking changes need `/api/v2`; within v1, endpoints and fields are only added. CI checks every change against the base branch.
- **Errors:** [RFC 9457](https://www.rfc-editor.org/rfc/rfc9457) problem details (`application/problem+json`) with a stable `code` such as `not_found` or `invalid_request`, the `request_id` and, for validation errors, per-field `errors`. Unexpected errors are answered with a bare `internal` problem; details go to the server log under the same request ID.
- **What plugins, sources and the metadata service say** about a failure is for admins only: it can name internal addresses or carry secrets. Admins get the message on one line, with URLs, `user:password@host` credentials, `Bearer` and `Basic` values, cookie headers and the values of parameters, headers and quoted keys that name a secret (such as `token=`, `X-Api-Key:`, `private_key:` or `"password":`) hidden, and led by the reason (e.g. `SOURCE_DOWN`) where there is one; a long one keeps its first 100 and last 200 characters. Everyone else gets a general sentence for that reason, or for the kind of problem, or else a general one. This covers problem details (the metadata service's too), a work's match `message`, a series' `check_error`, a source's health `message`, an import's `message` and a task's `last_error` (also in `task.*` events). The server's own reasons, such as `no source lists this chapter any more` or `waiting for chapters to be placed; trying again later`, are shown to everyone as they are.
- **Request IDs:** every response carries `X-Request-Id`. Send your own (letters, digits, `.`, `_`, `-`, up to 64 characters) to correlate calls.
- **Lists** are cursor-paginated (`page_token` → `next_page_token`).

## Authentication

- **Browser sessions.** `POST /api/v1/auth/login` (or the first-run `POST /api/v1/setup/admin`, or accepting an invite) sets two cookies: `panelarr_session` (HTTP-only) and `panelarr_csrf` (readable). Every request that changes something (not GET, HEAD or OPTIONS) must echo the CSRF token in the `X-CSRF-Token` header. Cross-site requests are refused. Sessions last 30 days from their last use. When single sign-on is configured (`GET /api/v1/auth/methods` says so), a browser navigation to `GET /api/v1/auth/oidc/start` signs in with the identity provider and ends with the same two cookies (a signed-in user links a login with `POST /api/v1/auth/oidc/link` and sends the browser to its `redirect_to`); `return_to` must be a page outside `/api`; see [configuration](configuration.md#single-sign-on-oidc). With provider logout configured, `POST /api/v1/auth/logout` of such a session answers `200` with a `redirect_to` to send the browser to.
- **Personal API keys** (`pnl_…`), created by a signed-in user under `/api/v1/me/api-keys`. Send `X-Api-Key: <key>` or `Authorization: Bearer <key>`; no CSRF token is needed. Scopes: `read` (GET), `write` (changes), `admin` (admin endpoints; admins only), `metrics:read` (`/metrics`; admins only). A key never holds more than its owner's current role allows. Changing or resetting a password doesn't affect keys. Changing the password and managing sessions and keys need a browser session.
- Sending an invalid key is an error (`401 invalid_api_key`), never a silent fallback to anonymous.

Every operation in the spec declares who may call it (`x-panelarr-access`: `public`, `user` or `admin`; `x-panelarr-session-only`). The server enforces exactly that, and a test calls every operation as each kind of caller.

## First run

Until the first account exists, every endpoint except `GET /system/info`, `GET /setup` and `POST /setup/admin` answers `409 setup_required`. `GET /system/info` tells clients whether setup is needed (`setup_required`).

Creating that account takes a **setup code**, so that only someone who can read the server's log or configuration can set up a new install. `GET /setup` says so (`setup_code_required`), and `POST /setup/admin` takes it as `setup_code`; see [first-run setup](configuration.md#first-run-setup) for where to find it. Without it, or with a wrong one, the answer is `403 setup_code_invalid`; after 10 wrong codes from one client address within a minute it is `429 rate_limited` with a `Retry-After` header; the right code is accepted even then. Letter case, spaces and dashes don't matter.

```sh
curl -X POST https://panelarr.example.com/api/v1/setup/admin \
  -H 'Content-Type: application/json' \
  -d '{"setup_code":"<code>","username":"admin","password":"choose a good one"}'
```

## The catalogue

`/catalog/search`, `/catalog/browse` and `/catalog/entries/{id}` show the metadata service's catalogue, limited to the caller's content-rating ceiling (entries above it answer `404` like missing ones). Covers come from `/catalog/entries/{id}/cover`, served by Panelarr, never from the metadata sites. Text comes in the `lang` parameter's language, else the `Accept-Language` header's.

## Sources

Sources are an admin concern. Listing sources (`GET /sources`) and browsing one directly (its popular and latest lists, search, filters, a series and its chapters under `/sources/{source_id}/…`) are admin endpoints, so an API key needs the `admin` scope for them. Browsing is the admin's test view: it also works on a source turned off (to try it before turning it on), but not on one its plugin no longer lists (absent, e.g. its package uninstalled or its language turned off) or whose plugin is turned off; those answer `404`. Everything else (search for a work, matching, chapter checks, the reader, downloads) uses only sources that are on, listed and of a plugin that is on.

Looking for something to add is a user's view of the sources, under `/search/sources`, for those with `may_add` (and admins): `GET /search/sources` lists the sources they may search (name, language, icon and health), `POST /search/sources/{source_id}` searches one and `GET /search/sources/{source_id}/series?key=` reads one of its series with its chapters. A result that is already a work the caller may see carries `work`. See [searching the sources](matching.md#searching-the-sources).

Users with `may_manage_matches` search one of a work's sources by hand with `POST /works/{work_id}/sources/{source_id}/search`: the same request and results as the source search, each result marked with `match` when the work already knows it. The source must be usable and within the caller's source grants. Apart from that search, regular users see sources only where they belong to a work: `GET /works/{work_id}` lists the work's sources with their language and health, and `GET /works/{work_id}/series/{series_id}/chapters` lists one source's chapters of it. A user's source grants (`all_sources`, `allowed_sources`) decide which sources may serve their works. Two source endpoints stay open to users: `GET /sources/{source_id}/image`, which only serves links the server signed (covers of a work's series and of series in source search results, and sources' icons), and `POST /library/from-source`, which still checks the caller's grants and `may_add`.

## Saved library views

Each user keeps named views of their own library under `/me/library-views`: a name, and a `LibraryViewDefinition` with tri-state filters (`include` or `exclude` for `unread`, `started`, `downloaded`, `bookmarked` and `new`), work types and statuses, content ratings, `updated_within_days`, a sort, `reverse` and display settings. It can also have an `expression`, a condition as text such as `!(unread == 0 && started)` (see [expressions](expressions.md)). The server only stores and validates views; clients apply them to the library (`GET /library` is unchanged), and ask `POST /library/matches` which works the expression is true for. A work is shown when it passes the expression and all other filters. Unknown keys and values are refused, so a new filter or sort needs a server that knows it.

- `GET /me/library-views` lists the caller's views in their order; `POST` adds one at the end (`201`); `GET`, `PATCH` and `DELETE /me/library-views/{id}` read, change and delete one; `PUT /me/library-views/order` takes all of the caller's view IDs in the new order.
- Every user with views has exactly one default. The first view is the default; `default: true` on create or change moves the mark. Deleting the default passes it to the first remaining view.
- Limits: 50 views, names of 1 to 60 characters (trimmed) unique per user ignoring case, definitions of at most 4 KiB, at most 20 types and 20 statuses of up to 40 characters each, `updated_within_days` from 1 to 365.
- `content_ratings` keeps only works with those ratings (`work.content_rating`, the meta rating the ceiling also uses): any of `safe`, `suggestive`, `erotic`, `pornographic` and `unknown` (no rating in the metadata), each at most once. Empty or absent means any rating; an empty list is stored as absent, so definitions saved before the filter existed are unchanged. A view only narrows the library: `GET /library` never lists works above the caller's content-rating ceiling, so a view can't bring them back. Values above the ceiling are accepted (an admin may lower it later) and match nothing.
- `expression` is checked when the view is saved; what can't be used answers `400` with a message and a position. Leaving the key out of a changed `definition` **keeps** the stored expression, and an empty string removes it. That is for apps that were open, or installed, before expressions existed: they send the definition back without the keys they don't know, and would otherwise delete the expression without anyone noticing. The 4 KiB are measured without it.
- Error codes (all `409` except validation): `name_taken`, `view_limit`, `default_required` (`default: false` on the default view), `last_view` (deleting the only view), `order_mismatch` (the order doesn't list each view exactly once). Invalid names and definitions answer `400 invalid_request`.
- Views are private: another user's view answers `404` on every call, like a missing one, and there is no admin API for them. Deleting a user deletes their views.
- Changes publish `library_views.changed` on the owner's event streams only; other devices refetch the list.

## Imports

Each user imports their own library and reading state from a Suwayomi or Mihon backup, or from a list of titles, under `/me/imports` (tag `imports`); see [import.md](import.md) for how series are matched.

- `POST /me/imports` takes the backup as the multipart field `file`. This one operation accepts bodies up to 64 MiB (`413 too_large` above); every other operation keeps the 1 MiB limit. The server parses the file during the request and keeps only the parsed series, never the file. A file that isn't a usable backup answers `422 bad_backup` and creates nothing.
- The answer is `202` with an import in state `previewing`. The preview (task `import.preview`, for a list `import.preview_list`) matches each series in the background; the import then moves to `preview`, or `failed` with a `message`. Nothing in the library changes until the import is applied.
- Uploading the same file again (same SHA-256) answers `200` with the earlier import, unless that one failed or was cancelled. While another import of the user is running, `409 import_running`. Each user keeps at most 20 imports: with 20, `409 too_many_imports` (delete one first).
- The server reads one backup at a time, because a read may take a few hundred MiB. When another read is in progress, the upload waits a few seconds and then answers `429 busy` with `Retry-After`.
- Each import says how it was made (`origin`: `file`, `api` or `assistant`; absent for older ones), and a candidate of an item names the entry's `authors` where known.
- `GET /me/imports` lists the caller's imports, newest first, in pages (`page_size`, `page_token`). `GET /me/imports/{id}` returns one, with the backup's totals (series, chapters read, bookmarks, categories, tracker links), progress (series matched out of the total, or applied while applying), series per outcome and package hints. `GET /me/imports/{id}/items?outcome=` pages through its series in file order. `DELETE /me/imports/{id}` deletes the record (stopping a preview that is still running) but not what the import added.
- `POST /me/imports/{id}/apply` starts applying an import in state `preview` (task `import.apply`): `202` with the import in state `applying`, then `done`. A cancelled or failed import whose preview finished can be applied again; it resumes. The user's grants are checked again as they are then. Another state answers `409 import_state`; another running import of the user, `409 import_running`. Every import has a `revision` that changes with each choice, skip and new match; send it in the body (`{"revision": …}`) to apply only what you showed, else `409 import_changed` and nothing is applied. An empty `revision` answers `400`. `outcomes[].skipped` says how many of an outcome's series you skipped.
- `POST /me/imports/{id}/attach` asks again for the series an applied import brought in without their source because it didn't answer: `202` with the import in state `applying`, then `done`. It attaches them and places only what needed their source; nothing is applied twice. `409 import_state` unless the import is applied to the end, `409 import_nothing_to_attach` without such a series, `409 import_running` while an import of yours runs, `422 not_allowed` without `may_add` or `may_manage_matches`. The import counts these series in `without_source`, and their items say `without_source`. The series of a backup left to choose because their source didn't answer, which `rematch` with `needs_choice` asks for, are counted in `source_unanswered`, and their items say `source_unanswered`.
- `POST /me/imports/{id}/cancel` stops a preview or an apply: `200` with the import `cancelled`. What was applied stays, and applying again resumes. An import that isn't running answers `409 import_not_running`.
- `POST /me/imports/{id}/items/{idx}/resolve` with `{"entry_id": …}` gives a `needs_choice`, `not_found` or skipped series its catalogue entry; with `{"skip": true}` it leaves out a series not applied yet. Before apply, the choice goes with the rest; after it, the series is applied right away. `400` on `entry_id` for an entry the user may not see, `422 not_allowed` for one they may not add, `409 import_running` while the import runs, `409 import_preview_unfinished` for a series that isn't matched yet, `409 import_item_state` for a series in another state.
- `POST /me/imports/{id}/items/resolve` with `{"choices": [{"idx": …, "entry_id": …}, {"idx": …, "skip": true}]}` makes up to 100 of these choices, for a backup too. It answers `200` with a result per choice, in order: `resolved`, `skipped`, or `refused` with a `code` (those above, `not_found` for an `idx` the import doesn't have, `duplicate_choice` for one listed twice) and a `message`. A refused choice doesn't stop the others, and sending the same choices again changes nothing. `409 import_running` refuses the whole call.
- A candidate says its `type` and whether its work is `in_library`.
- Outcomes per series: `pending`, `ready`, `in_library`, `needs_choice` (with candidates), `not_found`, `source_missing`, `not_allowed` (with a `message`). What apply did is the series' `result`: `applied`, `already_imported` or `skipped` (filter with `?result=`; the import counts them in `results`). Each series also says how many of its chapters were `placed`, are `pending` (waiting for the work's chapters: a backup's up to 24 hours after its matching and first check, a list's without a limit) or `unplaced`, whether apply `added` the work, and the `highest_chapter` known. The import's `waiting` sums up the reading that still waits; `DELETE /me/imports/{id}` gives it up and then answers `200` saying how much, else `204`.
- **Lists.** `POST /me/imports/lists` with `{"name": …}` opens a draft (`201`, state `draft`), or returns the open draft of that name (`200`); another name answers `409 import_draft_open`. `POST /me/imports/{id}/items` adds up to 100 items to it and answers for each: `accepted`, `replaced` (the same `ref` again) or `invalid` with `field` and `reason`. `POST /me/imports/{id}/preview` closes the draft and starts the preview (`202`; `409 import_empty` without items). Items after that answer `409 import_not_draft`. From there on, a list is an import like any other. Its items are matched by their external IDs, title and author, or title, year and type, and any doubt leaves a `needs_choice` with a `message`: see [import.md](import.md#matching-a-list).
- `POST /me/imports/{id}/rematch` matches a list's `not_found` items again, or those named in `outcomes` (`not_found`, `needs_choice`, `not_allowed`): `202` with the import `previewing`. A backup takes `not_allowed`, and `needs_choice` for the series its source didn't answer for. `409 import_nothing_to_match` when it has none, `409 import_state` for a draft or a backup asked for anything else, `409 import_running` while the import runs.
- `POST /me/imports/lists/upload` takes a whole list as a JSON file in the multipart field `file` (64 MiB), under the rules of `POST /me/imports`. A file that isn't right answers `422 bad_list` with up to 20 `errors` and creates nothing. See [import.md](import.md#importing-a-list) for the format and its limits.
- Imports are private: another user's import answers `404` on every call. `import.progress` and `import.finished` go only to the owner's event streams.

## Joining works that became one

Admins only, under `/api/v1/system/joins` ([joining.md](joining.md) has the rules). Nothing is joined until an admin asks
or turns `automatic` on, and **a join can't be undone**: back up the database before the first one.

| Request | What it does |
|---|---|
| `GET /system/joins?state=` | Pairs with what each side has, why one is held and its `revision`; counts per kind; `as_of` |
| `POST /system/joins/{id}/join` | `{"revision": …, "force": false}`; queues a task, answers its `task_id` |
| `POST /system/joins/join-safe` | `{"found_before": as_of}`, optional: leaves out what was found or changed since that list; one task for every safe pair, also those the setting queued |
| `PUT` / `DELETE /system/joins/{id}/apart` | Keep the two works apart / take that back |
| `GET` / `PUT /system/joins/settings` | `{"automatic": false}` |

## Matching a work without an entry

For users with `may_manage_matches` ([matching.md](matching.md#matching-it-later) has the rules).

| Request | What it does |
|---|---|
| `GET /works/{id}/entry` | Suggested and rejected entries, and what waits; for a work matched later, how and whether that can be taken back |
| `GET /works/{id}/entry/preview?entry_id=` | What matching would do: `match`, `join`, `held` or `apart`, and its `revision` |
| `PUT /works/{id}/entry` | `{"entry_id": …, "revision": …}`; answers `matched`, `joining` (a `work.joined` event follows) or `waiting` (for an admin). Admins may `force` a held one. **A join can't be undone** |
| `DELETE /works/{id}/entry` | Take the match back, or withdraw what waits. Admins may add `?force=true` when others added the series since; never after a join |
| `PUT` / `DELETE /works/{id}/entry/rejected/{entry_id}` | "Not this one" / take that back |
| `GET /system/entry-matches` | Admins: matches in place that wait for a decision. Two works that wait to be joined are under `/system/joins` |

`GET /works/{id}` has `entry_match` for a work that was matched later: `automatic` when the server did it, `matched_at`, and `can_take_back` for the caller. Each change sends `work.updated`.

## Events about works

`GET /events` sends `work.updated` to everyone connected who may see the work, by the rule `GET /works/{id}` answers with, followers or not. `chapters.new`, `chapter.downloaded` and `work.joined` go to those listed for them in the API description, also only while they may see the work. Who that is, is read when the event is sent, so a lowered limit or a disabled account counts from the next event on; if it can't be read, nobody is told. The events go out just after the change, without holding it up, and they aren't replayed: on reconnecting, refetch what you show.

The cost grows with the people connected, not with the accounts: who may see a work is read only while a stream is open, in the same few queries for each event, returning a row for each connected person. For `chapters.new`, `chapter.downloaded` and `work.joined` the work's followers are read as well, also while nobody is connected. A client that refetches its lists on `work.updated`, as the web app does, refetches for every work that changes which its user may see, so a check of many works keeps every open page busy.

## When an event stream ends

An event stream lasts only as long as the rights it was opened with. The server ends it when:

- its session ends: signing out, the session revoked or run out, a password change (every other session) or reset (every session), an administrator unlinking the login (single sign-on sessions), [password sign-in being for admins only](configuration.md#single-sign-on-oidc) (a password session of someone who isn't an admin);
- its API key is deleted or runs out;
- its account is disabled or deleted;
- the role or a limit of its account changes (what it may do, its rating ceiling, its allowed sources), in either direction and also when a single sign-on sets the role.

A stream never goes on with other rights. Connect again, as browsers do by themselves: the new stream has the rights of now, or the answer is the one any request gets (`401` for a session or key that is gone). On `401`, stop and ask the person to sign in. Changing a display name or a password doesn't end the stream of the session that did it, and a password change doesn't end those of API keys, which stay valid.

This happens at once after a change made through the server, and for a session or key that runs out, when it does. A change the server isn't told of, such as one made directly in the database, is found within 15 seconds: the server reads the rights of all open streams together every 10 seconds, in at most two queries whatever their number. If they can't be read for about 30 seconds, because the database doesn't answer, the streams end too. Nothing is read while no stream is open.

Every other request, a call to `/mcp` included, is judged when it comes in and runs to its end.

## Changes within v1

Endpoints and fields are only added within v1, with two deliberate exceptions:

- **Setup code.** `POST /setup/admin` needs the [setup code](#first-run) while no account exists. Scripts that create the first admin have to send it (or set it with `PANELARR_SETUP_CODE`); installs that have an account notice nothing.

- **Admin-only sources.** `GET /sources` and the source browsing endpoints (`/sources/{source_id}/popular`, `/latest`, `/search`, `/filters`, `/series`, `/chapters`) used to be open to every user and now answer `403 forbidden` to non-admins. Sources are managed and browsed by admins only; users reach them through their works (see [Sources](#sources)).

A work's `entry_id` is always there, but **empty for a work without a metadata entry** (`unmatched: true`, see [matching.md](matching.md#works-without-a-metadata-entry)): don't ask the catalogue about an empty one. There are none until someone adds a series with `without_entry`.

Some sets of values may grow: an import's `format` and `state` got `list` and `draft` when lists of titles came. A client should show a value it doesn't know neutrally (as it is, or as "other") instead of failing.

## Validation

Requests are checked against the spec before they reach a handler: wrong types, missing fields, unknown enum values, lengths and patterns answer `400 invalid_request` with one `errors` entry per field. An entry about a text with rules of its own, an [expression](expressions.md#when-something-is-wrong), also has the `position` of the character it is about, from 1.

Text can't contain the NUL character (U+0000): PostgreSQL can't store it. A NUL in a path or query parameter, or in any string or key of a JSON body (`\u0000`), answers `400 invalid_request` naming the field (e.g. `definition.types.0`), for every operation, before the spec check. A JSON body over 1 MiB answers `413 too_large`.

Receiving a request body is timed by its progress, not by one total, so a large upload over a slow line takes as long as it needs. A body that sends nothing for 30 seconds, or that has been waited for longer than 30 seconds plus its size so far at 4 KiB/s, answers `400 body_timeout` and the connection is closed (`/mcp` answers `400` in plain text). It is not `408`, which browsers answer by sending the request again on their own. A request that is refused before its body is read (no key, not allowed) is answered at once and its connection closed. Responses aren't timed: event streams, downloads and images run as long as they need.

An upload is judged twice: when the request comes in, and again when the file has arrived, before anything is made of it. If the session or API key has ended or the account has been disabled meanwhile, the answer is the one a new request would get, nothing is created and the file is removed.

Uploads (operations with `x-panelarr-max-body`, such as `POST /me/imports`) stream to their handler: their body is neither buffered for this check nor validated against the spec, and the handler checks it.
