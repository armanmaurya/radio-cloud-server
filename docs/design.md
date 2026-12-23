# InternetRadio Cloud: design

Date: 2026-12-23
Status: steps 1 and 2 are built. Steps 3 to 5 have not been started.

"Decided" means the project owner chose it. "Proposed" means Claude suggested it and it can still be changed.

## Purpose

Back up a user's station library and keep it the same on all their devices.
Assumed reason: people use the app on both phone and TV, or switch phones, and today must move export files by hand.

## Decided

- The server is written in plain Go, in this separate repo.
- Stations only for now.
- Sign-in is by emailed one-time code only. No passwords, no social sign-in.
- Postgres for the database, Resend for email.
- Sync works station by station, not by uploading the whole library.
- Publishing stations to Radio Browser will be removed from the app, so a station's ID will no longer change.
- For a signed-in user the server is the source of truth, and the app adapts to the server's design.
- Whenever a merge conflict occurs, the user chooses, without exception. The server never picks a side. Changes that do not clash merge by themselves.
- Each user has their own copy of a station, at most one per station ID.
- Volume is not synced. It stays on each device.
- Work goes step by step, starting with accounts, database, email and authentication.

## Approaches considered

1. Whole-library upload, newest wins, plain Go. Quickest, but loses changes when two devices edit offline.
2. **Chosen: station-by-station sync, plain Go.** Edits to different stations never clash. Costs more work, as we write the auth ourselves.
3. Station-by-station sync on PocketBase. Less auth work, but depends on that project.

## Steps

1. **Foundation: project setup, database, email, accounts, sign-in (this document).**
2. Station sync API.
3. App: sign-in and sync, optional and off by default. The app must keep working fully offline and signed out.
4. TV sign-in: the TV shows a short code that a signed-in phone approves, with email entry as fallback.
5. Before public release: hosting, privacy policy, Play data safety form, and a public web page for account deletion (Google Play requires one as well as in-app deletion).

The order of steps 2 to 5 is proposed. Listening history, starred tracks, schedules and settings are out of scope.

## Step 1 (proposed)

### Sign-in flow

1. The client sends an email address. The server emails a 6-digit code.
2. The client sends the email and code. If the email is new, the account is created at this point.
3. The server returns a session token for that device. Later requests send `Authorization: Bearer <token>`.

### API

JSON in and out. Errors look like `{"error":{"code":"invalid_code","message":"..."}}`.

| Method and path | Sign-in | Request | Success |
|---|---|---|---|
| `GET /health` | no | | 200 when the server is up. Does not touch the database, so checks do not keep a serverless one awake |
| `POST /v1/auth/code` | no | `{email}` | 202, the same whether or not the account exists |
| `POST /v1/auth/verify` | no | `{email, code, device_name}` | 200 `{token, user}` |
| `POST /v1/auth/logout` | yes | | 204, ends this session |
| `GET /v1/me` | yes | | 200 `{user}` |
| `GET /v1/me/sessions` | yes | | 200 `{sessions}`, marking the current one |
| `DELETE /v1/me/sessions/{id}` | yes | | 204, only for the user's own sessions, otherwise 404 |
| `DELETE /v1/me` | yes | | 204, deletes the account and everything tied to it |

Wrong, expired and used codes all return the same 401 `invalid_code`. Hitting a limit returns 429 with `Retry-After`.

### Tables

- `users`: `id` uuid, `email` unique, `created_at`
- `otps`: `id` uuid, `email`, `code_hash`, `request_ip`, `attempts`, `expires_at`, `consumed_at`, `created_at`
- `sessions`: `id` uuid, `user_id` (cascade on delete), `token_hash` unique, `device_name`, `created_at`, `last_used_at`, `expires_at`

`otps` is keyed by email because the user may not exist yet. Deleting an account strips the email address from its codes. The rows themselves stay until cleanup, because deleting them would reset the IP and daily limits. Codes over a day old and expired sessions are deleted whenever a code is requested, as a serverless host has no place for a timer.

### Rules

- Email addresses are trimmed and lowercased, and nothing else is rewritten.
- Codes come from `crypto/rand`, last 10 minutes, work once and die after 5 wrong tries. A new code cancels the previous one.
- Codes are stored as HMAC-SHA256 of email and code, keyed with `OTP_SECRET`. A plain hash of 6 digits is trivial to reverse. Compare in constant time.
- Checking a code, counting the attempt and consuming the code must be atomic, so parallel requests cannot bypass the limit or reuse a code.
- Session tokens are 32 random bytes. Only their SHA-256 hash is stored. They are not JWTs, so signing out works at once.
- Sessions expire after 180 days without use. Using one moves its expiry forward, written at most once a day per session.
- Code requests are limited to one per minute and 5 per hour per email, and 20 per hour per IP. A server-wide cap per UTC day (`EMAIL_DAILY_LIMIT`, default 90) protects the Resend quota. IPv6 addresses are limited and stored by their /64 network, as one user usually controls a whole /64.
- Trust `X-Forwarded-For` only as far as `TRUSTED_PROXY_HOPS` says (default 0, ignore it). With n proxies, the client is the n-th entry from the end.
- Never log codes, tokens or full email addresses, except for the development mailer below.

### Email

A small `Mailer` interface with two versions: one calls Resend's HTTP API, the other prints the code to the terminal.
The terminal version is always used when `APP_ENV=development`, even if a Resend key is set, and never otherwise. In any other environment, missing or placeholder secrets stop the server at startup.
Resend needs a verified domain to email arbitrary users. Check the current Resend docs when building this.

### Code

- `net/http` for routing, `pgx` for Postgres, `goose` for SQL migrations (applied at startup in development, and by `server migrate` as a deploy step elsewhere), `log/slog` for logs. Few other dependencies.
- Suggested layout: `cmd/server`, `internal/{config,database,mail,auth,httpapi}`, `migrations`.
- Tests cover the rules above against a real Postgres, including expiry, attempt limits, parallel verification and access to another user's session.

### Done when

With local Postgres running, a developer can request a code, read it in the terminal, verify it, call `/v1/me`, sign out and delete the account, and the tests pass.

### Still open

- Go module path and final repo name
- Sending domain
- Where the server will be hosted. Planned: a serverless host that runs containers, such as Cloud Run. Check how many entries it adds to `X-Forwarded-For` before setting `TRUSTED_PROXY_HOPS`.
- Licence. The app is GPL v3 and on F-Droid, so an open-source server is recommended.

## Step 2: station sync

### Approaches

1. **Chosen: one sync route that takes the device's changes and returns the account's.** One round trip, and one place where changes are applied in order.
2. A route per action (`PUT` and `DELETE` on `/v1/me/stations/{id}`, plus a way to list changes). More familiar, but offline changes need many requests, and a dropped connection can leave them half sent.
3. A full history of every change, rebuilt on each device. Handles anything, but is far more than a station list needs.

### Route

`POST /v1/me/sync`, signed in. A device with nothing to send leaves `changes` empty. The body may be up to 2 MB, with at most 500 changes.

```json
{
  "since": 41,
  "batch": 7,
  "changes": [
    {"op": "add", "id": "…", "station": {"name": "…", "stream": {"url": "…"}}, "position": "a5", "added_at": "…"},
    {"op": "edit", "id": "…", "fields": {"name": {"from": "BBC Radio 1", "to": "Night Jazz"}}},
    {"op": "move", "id": "…", "from": "a5", "to": "a2V"},
    {"op": "remove", "id": "…", "station": {"name": "…", "stream": {"url": "…"}}, "position": "a5"}
  ]
}
```

```json
{
  "version": 42,
  "full": false,
  "stations": [{"id": "…", "station": {}, "position": "a5", "added_at": "…"}],
  "removed": ["…"],
  "conflicts": [{"id": "…", "field": "name", "account": "Jazz", "device": "Night Jazz"}],
  "refused": [{"index": 0, "id": "…", "op": "add", "reason": "library_full"}]
}
```

- `stations` and `removed` hold everything changed after `since`, including the device's own changes, and always the account's side of anything in `conflicts`. The device stores them, then remembers `version` as its next `since`.
- `since: 0` returns the whole library with `full: true`. So does a `since` newer than the account's version, which can only happen if the database was restored from a backup. A device never deletes a station just because a full response lacks it.
- A bad change is refused on its own, with a reason (`invalid` or `library_full`), so it cannot block the rest.

### Station details

Details that only make sense together are one field, so a conflict cannot split them:

| Field | Contains |
|---|---|
| `name` | |
| `stream` | `url`, `url_resolved`, `codec`, `bitrate` |
| `homepage`, `favicon`, `tags`, `language_codes` | |
| `region` | `country_code`, `subdivision` |
| `geo_lat`, `geo_long`, `is_custom` | Set when added, cannot be edited |

### Applying changes

Every change says what it was based on. If the account no longer matches that, the change is left out and reported as a conflict.

| Change | Station is in the library | Station was removed, or never seen |
|---|---|---|
| `add` | Keep the account's copy. Conflict for each detail that differs, and for a different position | Insert or restore it. If it was removed after `since`, so the device did not know, conflict on `removed` |
| `edit`, per field | Apply if the account still has `from`. Do nothing if it already has `to`. Otherwise conflict | Conflict on `removed` |
| `move` | The same, for the position | Conflict on `removed` |
| `remove` | Mark it removed and blank its details if it still matches the `station` and `position` sent. Otherwise conflict on `removed` | Do nothing |

In a conflict on `removed`, `account` and `device` are true for the side that removed the station.

The server does not store conflicts. The device shows the account's side and keeps its own until the user decides, without blocking anything else:

| The user picks | The device does |
|---|---|
| The account's side | Drops its change |
| Its own detail or position | Sends the `edit` or `move` again, with `from` set to the account's value |
| To remove it | Sends the `remove` again, with the account's current copy |
| To keep it | Sends an `add` with its own copy |

If the account changes again before the user answers, that becomes a new question rather than being overwritten.

- **Same time:** a sync locks the user's row, so syncs for one user take turns.
- **Versions:** a sync that changes something raises `users.library_version` by one and stamps it on every row it changed. One that changes nothing does not.
- **Repeats:** `batch` counts up from 1 in each session, and the session stores the last one applied. The device must resend an unanswered batch unchanged. The server writes nothing for a batch it has already applied, but works out its conflicts again, so a lost response loses nothing.

### Order

`position` is text made of `0-9A-Za-z`, compared byte by byte, up to 100 characters, not ending in `0`. There is always room for a new value between two others, so moving a station changes one row. Equal positions are ordered by station ID.

### First sync on a device

1. The device syncs with `since: 0` and no changes, and gets the account's library.
2. It sends an `add` for each station it has, positioned after the account's last one if the account does not have it.
3. The server reports every difference, and stations that the account removed, as conflicts.

If both sides have an order of their own, the app asks once which to keep, and uses the account's positions in its `add`s if the user picks the account's. The app should also group other conflicts, with a way to answer all of them at once.

Nothing is deleted on either side.

### Tables

- `stations`: `user_id` (cascade on delete), `station_id` uuid, `name`, `url`, `url_resolved`, `homepage`, `favicon`, `tags` text[], `country_code`, `subdivision`, `language_codes` text[], `codec`, `bitrate`, `geo_lat`, `geo_long`, `is_custom`, `position`, `added_at`, `version`, `removed_at`. Primary key `(user_id, station_id)`, index on `(user_id, version)`.
- `users` gains `library_version`, starting at 0.
- `sessions` gains `last_batch`, starting at 0.

### Limits

- 2,000 stations per user, and 10,000 rows including removed ones.
- Each station up to 16 KB, with a name and stream URL required.
- Removed rows are kept for as long as the account exists. They hold only an ID, and deleting them would let an old device bring stations back.

### Code

A new `internal/library` package holds the rules, with a thin handler in `internal/httpapi` and a second migration. No new dependencies.

### Not included

- Daily snapshots. They can be added later without changing sync.
- Merging custom stations that have the same link but different IDs. The app may warn about them in step 3.
- Listening history, last played time and volume.

### Done when

Tests against a real Postgres cover every cell of the tables above, repeated batches, two devices syncing at once, users not seeing each other's stations, limits and account deletion. Three simulated devices making random changes, going offline and losing responses end up with the same library.

### For step 3 to handle

- Store unsent changes, the batch number, the last version and positions, and stop changing station IDs.
- **Signing out and back in:** signing out keeps the library on the device, along with the account's ID, last version and unsent changes. The app keeps recording changes while signed out. Signing in to the same account carries on from that version, so removals made elsewhere arrive as normal and are not undone. Only the batch number starts again, as it belongs to the session. Unsent changes, including an unanswered batch, go into new batches.
- **Signing in to a different account:** the app asks whether to add the device's stations to that account or replace them with the account's. It never mixes two people's libraries silently.

## Findings from the app, for step 2

Paths are under `app/src/main/java/com/armanmaurya/internetradio/` in `../InternetRadio`.

- **Library table:** `data/local/entity/StationEntity.kt`. The key is `stationUuid`: Radio Browser's ID, or a random UUID for custom stations (`isCustom`).
- **Backup format:** `data/backup/LibraryBackup.kt` (`BackupStation`) already covers the station details, including volume, and could be reused. It lacks `orderIndex`, the custom order.
- **Removals leave no trace:** `StationDao.deleteStationById` deletes the row. Sync needs removal markers, or other devices will add the station back.
- **No modified time:** stations have `addedAt` and `lastPlayedAt` only. Sync needs to know when or whether a station changed.
- **Changing IDs:** publishing a custom station currently replaces its ID (`uploadExistingCustomStation` in `data/repository/LibraryRepositoryImpl.kt`). The planned removal of publishing solves this.
- **Order:** `orderIndex` is a plain integer, so reordering can touch many stations.
- **Edits:** `updateStation` in `LibraryRepositoryImpl.kt` is the only way details change, and only when the user edits. Nothing refreshes them in the background.
