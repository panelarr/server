# Updating the library

An update checks many series for new chapters. It is kept as a record, a **run**, with one line per series, so people can watch it, see what failed and cancel it. How one series is checked is in [matching](matching.md#update-checks); how checks are queued, retried and held back is in [configuration](configuration.md#background-work).

## Two kinds

| Kind | Checks | On a schedule |
|---|---|---|
| `reading` | The works that the conditions select | Every 6 hours |
| `full` | Every work in a library | Every 24 hours |

Works that aren't being read rarely matter within hours, and each check costs the source a request. Checking them once a day leaves the sources' limits to the works people wait for.

### The conditions

- **Started:** the person opened a chapter or marked one read.
- **Not completed:** the publication isn't completed or cancelled. A status that isn't known, as with a work without a catalogue entry, counts as not completed: a wrong guess the other way would hide new chapters.
- **Automatic download:** also the works whose new chapters the person has downloaded automatically, whatever the other two say. Without it those would be downloaded up to a day late.

Admins turn each on or off, and choose whether the first two must **both** hold (`all`, the default) or **one** of them (`any`). At least one must be on, unless there is an expression.

- **Expression:** a condition as text, such as `unread < 50 && !read_within(1)` (see [expressions](expressions.md)). It must hold together with the ones above, for the same person. That goes for works with automatic download too: one that it isn't true for isn't checked. With an expression, all the others may be off; then it decides alone.

Only admins are shown the expression. In `PUT /api/v1/system/updates/settings`, leaving `expression` out of the conditions keeps the stored one and an empty string removes it, so an app that doesn't know it can't delete it.

The conditions can use every value of [expressions](expressions.md#in-the-conditions-of-an-update), reading numbers too, and they are looked at with each person's own reading, so an admin who tries conditions can learn how far somebody has read a work, and roughly when, although no name is shown.

An expression is checked when it is saved. Should one still not work, because the server was replaced with one that reads it differently or it takes too long on a library, then a reading update isn't started: checking everything instead would surprise the sources. Starting one answers `409`, code `conditions_invalid`, with the message for admins. A scheduled one is listed as `skipped` with the message in `expression_error`, and is tried again at its next time. The settings show `expression_error` as well. Full updates don't look at the conditions and go on.

## Whose library

- **For everyone** (scheduled, or started by an admin): the conditions are looked at for each person who has the work in their library. One of them is enough, and the series is checked once.
- **Your own** (`POST /api/v1/me/updates/refresh`): only the works in your library you may see, and only your own reading.

An expression is looked at for each person by itself too, with their own numbers and only the works they may see. An error in it never says for whom it failed.

Nobody is shown what somebody else reads, apart from what an admin can learn by trying conditions (above). The list of a run for everyone is for admins and never says whose reading put a work there; everyone else only learns that such a run is going on. A person's own run is theirs alone, also towards admins, because its list would say what they read. Admins get `404` for it, no `updates.run` event, and nothing in their own status; and when a run for everyone counts on the same check, its lines and counts don't show that. The admins' task list does show which series are being checked, without saying for whom.

## What a run shows

Each line is in one state:

| State | Meaning |
|---|---|
| `queued` | Waits for its turn. With an error, the last try failed and another follows |
| `checking` | Runs now |
| `waiting` | The source [keeps failing](configuration.md#when-a-source-keeps-failing); the series is checked once it answers again. In a finished run, also any other check that has yet to run |
| `done` | Checked, with the number of new chapters |
| `failed` | Failed for good |
| `skipped` | There was nothing to ask, such as a source that is turned off |
| `cancelled` | Dropped, or left to whoever else asked for it |

A run is `finished` once nothing is queued or being checked. What waits for a failing source doesn't hold it open. Such a line is still brought up to date when the check runs later, and so is a failed one that somebody retries. Its check still queued, it shows as `waiting`, also after a restart, when the server no longer knows that the source rests.

A series is never checked twice at the same time. When its check is queued or running already, the run counts that one and brings it forward if it is queued. That includes a check that began a moment before the run; asking for one work, in contrast, checks a series that is being checked once more.

If chapter checks are paused, a run stays open and says so.

Runs are kept for 30 days, their lines for 7 days after the end. The counts stay. A work that is deleted takes its lines with it, but the counts of a run that has ended aren't taken again, so they can be higher than the number of lines.

## Why a line failed

A line's `error` is text for reading: an admin gets what the plugin said, cleaned, everyone else a general sentence. Beside it, `error_code` says what kind of failure it is, so that an app can say what to do. It is there whenever `error` is, on skipped and failed lines and on those that wait for another try.

| Code | What happened | What helps |
|---|---|---|
| `rate_limited` | The source asks for fewer requests | Waiting |
| `unreachable` | The source is down, failing or didn't answer in time | Waiting |
| `challenge` | An anti-bot check wants a person | Opening the site, or the browser service |
| `refused` | The source refused the request or wants a login | Opening the site, or the source's settings |
| `gone` | The source no longer has the series | Another source |
| `unsupported` | The source can't do this as it is set up | Another source |
| `source_off` | The source or its plugin is turned off, not installed or no longer listed | Turning it on |
| `not_attached` | The series was taken off the work meanwhile | Nothing |
| `other` | None of these | |

`gone` can also mean that the source was uninstalled on the plugin's side, until the next sync.

More codes may be added; treat one you don't know as `other`. The code comes from the status and reason that the plugin gave, never from the words of its message.

## Order in the queue

The checks of a person's own run go ahead of downloads and scheduled work, and behind what somebody asks for by itself (one work's check, a work that was just added). Those of a run for everyone are ordinary background work. A scheduled one spreads them over half an hour, one that an admin starts over a second for each series, half an hour at most. Chapter checks never take all of the queue's workers, so downloads go on during a large update.

## When updates meet

At most one run for everyone goes on at a time, and one for each person beside it. Starting a second one answers `409` with the ID of the first.

- A scheduled **reading** update that comes due while another run for everyone goes on is left out until its next time. The list of runs shows it as `skipped`.
- A scheduled **full** one waits and starts when the other ends, so a day isn't lost.
- When both are due, the full one runs: it checks everything the other would.

The next time of each kind is the start of its last run for everyone plus the interval, whoever started that run and however it ended. So a restart postpones nothing, and a run that was cancelled doesn't start again at once. A kind that never ran is due a minute after the server started. An update that is overdue after a long stop runs once.

Admins set both intervals (from 1 hour to 7 days), or turn a kind off, in `PUT /api/v1/system/updates/settings`. Changes apply without a restart. The job `updates.check` starts a full run by hand.

## Cancelling

People cancel their own runs, admins those for everyone.

1. Queued checks of the run are dropped.
2. Checks that are running finish and keep their result. One that fails isn't tried again.
3. A check that a person asked for by itself stays: one work's check, a failed check that somebody retried. So does the first check of a newly attached series.
4. A check that another run counts on passes to that run. That includes a run that has finished with the line still waiting.

## After a restart

Nothing of a run is only in memory. Its checks are tasks in the database and go on. What a check found is written down in the run together with the chapters themselves, so a stop in between neither loses nor repeats it. A run is created with all its checks or not at all.

Going back to a version without expressions leaves them stored but unused: views show more works, and the frequent update goes by the other conditions alone. If those are all off, it checks nothing until they are set; the full one goes on.

Going back to a version without runs drops the records. The checks that are queued stay and run.

Checks that an older version queued belong to no run. An update counts them, but cancelling it doesn't drop them.
