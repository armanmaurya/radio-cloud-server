# Radio Cloud: design

Date: 2026-12-23
Status: steps 1 and 2, the admin pages and the server side of step 4 (TV sign-in) are built. Step 3 is in progress in the app. Step 5 has not been started.

"Decided" means the project owner chose it. "Proposed" means Claude suggested it and it can still be changed.

## Purpose

Back up a user's station library and keep it the same on all their devices.
Assumed reason: people use the app on both phone and TV, or switch phones, and today must move export files by hand.

## Decided

- Radio Cloud is its own service. The Internet Radio app is its first client, and other apps may use it later.
- The server is written in plain Go, in this separate repo.
- Stations and saved songs. Nothing else is synced for now.
- Sign-in is by emailed one-time code only. No passwords, no social sign-in.
- Postgres for the database. Email through Resend or Brevo, chosen by `EMAIL_PROVIDER` (default Resend). Codes come from `noreply@radiocloudnetwork.com`.
- Sync works station by station, not by uploading the whole library.
- Publishing stations to Radio Browser will be removed from the app, so a station's ID will no longer change.
- For a signed-in user the server is the source of truth, and the app adapts to the server's design.
- The server alone decides what the account holds, and never relies on the app for it. The app sends what the user did, and takes over the server's answer, except where that would undo something the user did on that device. Then it asks (see "When both sides changed").
- When two devices change the same thing, the account keeps the first change to reach the server, and the user of the other device chooses which one to keep. Changes that do not clash are both kept.
- A signed-in device that is behind cannot bring back a removed station by changing it. If it has nothing unsent for the station, it loses the station too; otherwise the user chooses. What the user adds always counts.
- Signing in joins the device's library with the account's and never deletes anything from the device, not even what was once removed from the account. Other sync services do the same. Where a station differs, the user chooses.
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
4. TV sign-in: the TV shows a QR code and a short code that a signed-in phone approves, with email entry as fallback.
5. Before public release: hosting, privacy policy, Play data safety form, and a public web page for account deletion (Google Play requires one as well as in-app deletion).
6. Admin pages and a fixed sign-in code for development. Built after step 2, ahead of the others.
7. Saved songs: sync the songs a user has starred.

The order of steps 2 to 5 is proposed. Listening history, schedules and settings are out of scope.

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
- Codes come from `crypto/rand`, last 10 minutes, work once and die after 5 wrong tries. A new code cancels the previous one requested from the same network.
- Anyone who knows an address can request codes for it and guess at them, and that must not keep the user from signing in. So requests, cancelling and tries count for each network (an IPv4 address or IPv6 /48) on its own. Phones change networks, so a code can also be entered from another one, but all others together get only 3 tries, which are counted apart. Someone on the user's own network can still get in the way.
- Codes are stored as HMAC-SHA256 of email and code, keyed with `OTP_SECRET`. A plain hash of 6 digits is trivial to reverse. Compare in constant time.
- Checking a code, counting the attempt and consuming the code must be atomic, so parallel requests cannot bypass the limit or reuse a code.
- Session tokens are 32 random bytes. Only their SHA-256 hash is stored. They are not JWTs, so signing out works at once.
- Sessions expire after 180 days without use. Using one moves its expiry forward, written at most once a day per session.
- Code requests are limited to one per minute, 5 per hour and 10 per 24 hours per email from one network, 60 per 24 hours per email from all networks together, and 20 per hour and 30 per 24 hours per IP. That leaves at most 480 guesses a day at one address (60 codes, 8 tries each), and 50 from a single network. Someone with at least 6 networks can use up the 60 and block new codes for that address for up to a day; without that limit they could guess endlessly. A server-wide cap per UTC day (`EMAIL_DAILY_LIMIT`, default 90 for Resend and 290 for Brevo, just under their free plans) protects the provider's quota. Brevo does not say when its day starts, so near the cap a little more may be sent in one of Brevo's days. IPv6 addresses are limited and stored by their /48 network, as one person can easily get a whole /48 and switch between its 65,536 /64 networks.
- Trust `X-Forwarded-For` only as far as `TRUSTED_PROXY_HOPS` says (default 0, ignore it). With n proxies, the client is the n-th entry from the end.
- Never log codes, tokens or full email addresses, except for the development mailer below.
- **Fixed development code:** if `DEV_SIGNIN_CODE` is set (6 digits), it is accepted as well as the real code. A code must still have been requested, and expiry and the attempt limit still apply. The server refuses to start with it unless `APP_ENV=development` and `HTTP_ADDR` listens only on loopback (`127.0.0.1`, `[::1]` or `localhost`), so a hosted server cannot accept it. The Android emulator reaches the host's loopback at `10.0.2.2`.

### Email

A small `Mailer` interface with three versions: Resend's HTTP API, Brevo's transactional email API, and one that prints the code to the terminal. `EMAIL_PROVIDER` (`resend` or `brevo`) picks the provider, with `RESEND_API_KEY` or `BREVO_API_KEY`, so switching is config only.
The terminal version is always used when `APP_ENV=development`, even if a key is set, and never otherwise. In any other environment, a missing or placeholder key for the chosen provider, or sender, stops the server at startup.
Both providers need the sender's domain verified to email arbitrary users. Errors are logged with the provider's error code only, as their messages can contain the recipient. A Brevo key with "Authorized IPs" on refuses unlisted servers with a 401, and the log says so.
The email is plain: "Your Radio Cloud sign-in code is:", the code on its own line, then "It expires in 10 minutes. If you got more than one, use the newest. If you did not request this, ignore this email." The subject leaves the code out. Brevo also gets the same as simple HTML, with the code large.

### Code

- `net/http` for routing, `pgx` for Postgres, `goose` for SQL migrations (applied at startup in development, and by `server migrate` as a deploy step elsewhere), `log/slog` for logs. Few other dependencies.
- Suggested layout: `cmd/server`, `internal/{config,database,mail,auth,httpapi}`, `migrations`.
- Tests cover the rules above against a real Postgres, including expiry, attempt limits, parallel verification and access to another user's session.

### Done when

With local Postgres running, a developer can request a code, read it in the terminal, verify it, call `/v1/me`, sign out and delete the account, and the tests pass.

### Still open

- Go module path and final repo name
- Sending domain
- Hosting (decided): Cloud Run, built from `Dockerfile`, with Postgres on Aiven, set up by hand in the console as `docs/deploy.md` describes. `TRUSTED_PROXY_HOPS` is set to 1 and must be checked after the first deploy.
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
    {"op": "remove", "id": "…"}
  ]
}
```

```json
{
  "version": 42,
  "full": false,
  "stations": [{"id": "…", "station": {}, "position": "a5", "added_at": "…"}],
  "removed": ["…"],
  "refused": [{"index": 0, "id": "…", "op": "add", "reason": "library_full"}]
}
```

- `stations` and `removed` hold everything changed after `since`, including the device's own changes, and always the account's side of every station in `changes`. That is how the device learns what became of its changes. It stores them, then remembers `version` as its next `since`. A station in `changes` that the account does not know is in `removed` as well.
- `since: 0` returns the whole library with `full: true`. It leaves out what was once removed, as `removed` would delete the user's own stations from a device that is signing in. So does a `since` newer than the account's version, which can only happen if the database was restored from a backup. A device never deletes a station just because a full response lacks it.
- A bad change is refused on its own, with a reason (`invalid` or `library_full`), so it cannot block the rest. A station that was refused is not reported as removed because of that, so the device keeps it.

### Station details

Details that only make sense together are one field, so two devices cannot each change half of it:

| Field | Contains |
|---|---|
| `name` | |
| `stream` | `url`, `url_resolved`, `codec`, `bitrate` |
| `homepage`, `favicon`, `tags`, `language_codes` | |
| `region` | `country_code`, `subdivision` |
| `geo_lat`, `geo_long`, `is_custom` | Set when added, cannot be edited |

### Applying changes

An `edit` or `move` says what it was based on. If the account no longer has that, another device was first and the change is left out. The answer has the account's side. The app shows the user both and keeps its own until they choose (see "When both sides changed").

| Change | Station is in the library | Station was removed, or never seen |
|---|---|---|
| `add` | Keep the account's copy | Insert or restore it |
| `edit`, per field | Apply if the account still has `from`, otherwise leave it out | Leave it out |
| `move` | The same, for the position | Leave it out |
| `remove` | Mark it removed and blank its details, whatever happened to it in the meantime | Do nothing |

- **What the user adds always counts:** a device sends an `add` only for a station that the user added there, never for an old copy of one that it knows from the account. So it is stored even if another device had the same station and removed it in the meantime.
- **Same time:** a sync locks the user's row, so syncs for one user take turns.
- **Versions:** a sync that changes something raises `users.sync_version` by one and stamps it on every row it changed. One that changes nothing does not.
- **Repeats:** `batch` counts up from 1 in each session, and the session stores the last one applied. The device must resend an unanswered batch unchanged. The server writes nothing for a batch it has already applied, but works out again what it refused, so a lost response loses nothing.

### Order

`position` is text made of `0-9A-Za-z`, compared byte by byte, up to 100 characters, not ending in `0`. There is always room for a new value between two others, so moving a station changes one row. Equal positions are ordered by station ID.

### First sync on a device

1. The device syncs with `since: 0` and no changes, and gets the account's library. `removed` is empty.
2. It adds the stations it lacks. For a station that both have, it uses the account's position. If the details differ, it keeps its own and asks the user (see "When both sides changed").
3. It sends an `add` for each station that only it has, positioned after the account's last one.

Both sides are joined, and neither loses a station. If the account once removed a station that the device has, it comes back. The app forgets the account when signing out, so nobody can tell an old copy from a station added again on purpose, and losing one without warning would be worse than having to remove it twice. Sending the stations with `since: 0` gives the same result.

### When both sides changed

Decided on 2026-12-29: nothing the user did on a device is replaced or removed without asking. This is up to the app, and the server needs nothing for it. The app shows both versions in one review, like its import, when:

- a station that both have differs at the first sync;
- the same detail of a station was changed on the device and in the account;
- another device removed a station that has unsent changes or new songs on this one.

Until the user chooses, the device keeps its version and sends nothing about those details, or about a station removed elsewhere and its songs. Everything else keeps syncing.

- **This device's version** is sent as an `edit` whose `from` is the account's version that the user saw. If the account has changed again by then, the edit is left out as usual, and the app asks again.
- **The account's version** replaces the device's, and nothing is sent.
- **Keeping a removed station** sends an `add` with the device's details, then a `star` for each of its songs there.
- **Removing it** deletes the station, its songs and its schedules from the device.

The app does not ask about the order of stations, where the account's counts, or about song titles. Signing out also forgets open questions, and the next first sync asks again.

### Tables

- `stations`: `user_id` (cascade on delete), `station_id` uuid, `name`, `url`, `url_resolved`, `homepage`, `favicon`, `tags` text[], `country_code`, `subdivision`, `language_codes` text[], `codec`, `bitrate`, `geo_lat`, `geo_long`, `is_custom`, `position`, `added_at`, `version`, `removed_at`. Primary key `(user_id, station_id)`, index on `(user_id, version)`.
- `users` gains `sync_version`, starting at 0. It was called `library_version` until step 7.
- `sessions` gains `last_batch`, starting at 0.

### Limits

- 2,000 stations per user, and 10,000 rows including removed ones, of which the oldest make room for new stations.
- Each station up to 16 KB of text, with a name and stream URL required. The largest of 18,634 real stations measured on Radio Browser needed 1.8 KB, so this leaves plenty of room. A larger picture pasted in as a `data:` logo link is refused as `invalid`. Links are not checked further, as about 1% of real stations have a broken logo value such as `null`.
- `added_at` from 1970 (sent by the app when it has no date) up to 2100, otherwise `invalid`. Postgres can store dates that JSON cannot hold, and one of those would break every later answer to the account.
- Each account may sync 20 times a minute and 120 times an hour, with 4 at once, and be sent 30,000 stations, 150,000 songs and 600,000 IDs of removed ones a day, at least 10 times the largest library. Beyond that the answer is 429 `rate_limited` with `Retry-After`. The app sends at most about 6 a minute. The counts are kept in memory, so they cost no database writes; a restart clears them, and each copy of the server counts on its own.
- An answer stays in memory until the device has read it, which a slow one can stretch to 2 minutes. So answers are written in pieces instead of being built a second time as JSON, and only 3 answers that take over 2 MB of memory may exist at once. The next one gets 429 with `Retry-After: 60`, and its changes are not applied, so the device sends the same batch again. 2,000 ordinary stations or about 3,000 songs fit in 2 MB, so only a first sync of a larger library needs one of the 3 places. With completely full accounts attacking, the server stayed at 227 MB. Before this, one account asking 20 times for a huge library crashed a server with 512 MB.
- Removed rows hold only an ID, and tell devices that were offline to remove the station too. They are kept until the account has 10,000 rows; then each new station replaces the oldest removed one, or years of adding and removing would leave the account full for good. A device that has not synced since a removal that old is not told about it, and keeps the station until it sends a change to it.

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
- **Signing out and back in (decided):** the app syncs only while signed in. Removing a station while signed out is never sent, and changing one only if the user chooses that version at the next sign-in. Stations added then are sent, as part of the library. Signing out or deleting the account keeps the device's stations but forgets the account's copy, the sync state and any unsent changes, including an unanswered batch. Signing in again, even to the same account, is a first sync (see "First sync on a device"), which joins both libraries, deletes nothing, and asks the user where a station was changed while signed out. Changed after a test where stations deleted while signed out were sent as removals on the next sign-in.
- **Expired session:** a session the server no longer accepts (expired, or signed out from another device or the admin pages) is not a sign-out. The app keeps its copy and unsent changes, and after signing in again resends an unanswered batch unchanged except for the new session's batch number.
- **Signing in to a different account:** this is a first sync like any other, so the stations on the device are added to that account.

## Findings from the app, for step 2

Paths are under `app/src/main/java/com/armanmaurya/internetradio/` in `../InternetRadio`.

- **Library table:** `data/local/entity/StationEntity.kt`. The key is `stationUuid`: Radio Browser's ID, or a random UUID for custom stations (`isCustom`).
- **Backup format:** `data/backup/LibraryBackup.kt` (`BackupStation`) already covers the station details, including volume, and could be reused. It lacks `orderIndex`, the custom order.
- **Removals leave no trace:** `StationDao.deleteStationById` deletes the row. Sync needs removal markers, or other devices will add the station back.
- **No modified time:** stations have `addedAt` and `lastPlayedAt` only. Sync needs to know when or whether a station changed.
- **Changing IDs:** publishing a custom station currently replaces its ID (`uploadExistingCustomStation` in `data/repository/LibraryRepositoryImpl.kt`). The planned removal of publishing solves this.
- **Order:** `orderIndex` is a plain integer, so reordering can touch many stations.
- **Edits:** `updateStation` in `LibraryRepositoryImpl.kt` is the only way details change, and only when the user edits. Nothing refreshes them in the background.

## Step 4: TV sign-in

Typing an email and a code with a TV remote is slow. Instead, the TV shows a QR code and a short code, and the user approves the TV from their phone. This follows the OAuth device authorization grant (RFC 8628), cut down to what the app needs. The API below is agreed with the app session. Email sign-in on the TV stays as the fallback. The server side and the TV screen are built. Approving in the phone app is not; the app signs a device out only on the device itself.

### Flow

1. The TV starts a sign-in, sending its device name. The server returns a secret device code, a short user code such as `WDJB-MJHT`, the approval page's address with and without the code, how long they last (10 minutes) and how often to poll (5 seconds).
2. The TV shows the address with the code as a QR code, and the short code and the plain address under it. It never shows the device code.
3. The TV polls with the device code, at the given interval.
4. The user approves the TV in one of two ways:
   - **Any phone, no app needed (built first):** the QR code opens a page on the server. It names the TV, and the user signs in there with the usual emailed code. Entering the code approves the TV. The page also has a Deny button, and a box for the short code when it was typed rather than scanned.
   - **The phone app, already signed in (being built in the app):** the user types the short code, or the QR link opens the app as a verified App Link. It shows the TV's name and code, and approves with one tap. No email is needed. Phones without the app still get the web page.
5. The TV's next poll gets the same body as `POST /v1/auth/verify`, so the app stores it the same way. The TV then does a first sync (see "First sync on a device").

The web page works before the app supports it and before there is a domain, so only the TV screen depends on step 3.

### API

| Method and path | Sign-in | Request | Success |
|---|---|---|---|
| `POST /v1/auth/device` | no | `{device_name}` | 200 `{device_code, user_code, verification_uri, verification_uri_complete, expires_in, interval}` |
| `POST /v1/auth/device/token` | no | `{device_code}` | 200 `{token, user}`, once |
| `GET /v1/auth/device/{user_code}` | yes | | 200 `{device_name, user_code, expires_at}`, for the app's confirmation screen |
| `POST /v1/auth/device/approve` | yes | `{user_code, approve}` | 204. `approve: false` denies |

Until the TV is approved, `/token` returns 400 with one of these codes, in the usual error format:

| Code | Meaning | The TV |
|---|---|---|
| `authorization_pending` | Not approved yet | Polls again after `interval` |
| `slow_down` | Polled faster than `interval` | Adds 5 seconds to its interval |
| `expired_token` | Expired, unknown, or already used | Starts again with a new code |
| `access_denied` | The user denied it | Shows that, and offers to start again |

To the phone, an unknown, expired, used or denied user code is always 404 `invalid_user_code`.

### Approval page

- `GET /device` and `GET /device?code=WDJBMJHT`, server-rendered like the admin pages, with the same strict CSP, form tokens and Origin check, and no JavaScript.
- Page 1 shows the TV's name, when it started and the warning "Only continue if you started this on your own TV, just now". It asks for an email, then sends a code through the usual rules and limits. It also has a Deny button.
- Page 2 asks for the emailed code. The right code signs in to that account, creating it if it is new, just like the app, and approves the TV. No session is left in the browser.
- Wrong user codes are limited to 10 per hour per IP.

### Rules

- The user code is 8 letters from `BCDFGHJKLMNPQRSTVWXZ` (no vowels, so no words, and nothing that looks like a digit), shown as `XXXX-XXXX`. Typing it ignores case, spaces and the dash.
- The device code is 32 random bytes, and only its SHA-256 hash is stored, like session tokens.
- Both last 10 minutes. A device code gets at most one token: approving and claiming are atomic.
- The session is created when the TV claims it, so its token is never stored. It is an ordinary session with the TV's name: it lists under the user's sessions and on the admin pages, and signs out the same way.
- Starting a sign-in is limited to 20 per hour per IP. In the app, wrong user codes are limited to 10 per hour per session.
- Every approval screen, web or app, names the TV and shows its code before approving. Otherwise someone could send a user a QR code for their own TV and get it signed in to the user's account.
- The page addresses come from a new setting, `PUBLIC_BASE_URL`: https and no path, or in development http, defaulting to `http://localhost:<port>`. The domain is not hardcoded.
- Polls may come up to a second early, as timers on TVs are not exact. An approved TV gets its token even when it polls early.
- The web page has no form tokens, because it keeps no session: approving needs the emailed code, and forms from other sites are refused by their `Origin`, so another site cannot deny a TV's sign-in.

### Tables

- `device_logins`: `id` uuid, `device_code_hash` unique, `user_code` unique, `device_name`, `request_ip`, `created_at`, `expires_at`, `last_polled_at`, `user_id` (cascade on delete, set on approval), `approved_at`, `denied_at`, `claimed_at`. Rows over a day old are deleted with the other cleanup.
- `device_code_misses`: `subject` (`ip:<address>` for the web page, `session:<id>` for the app, and `otp:<id>` for wrong tries at an emailed code from another network), `created_at`. One row per wrong user code, for the limit. Rows over an hour old are deleted with the other cleanup.

### Code

- `internal/auth/device.go` holds the rules. `internal/httpapi/device.go` adds the API, and the new `internal/devicepage` package the web page, built like the admin pages with `html/template` and `embed`, no JavaScript and no new dependencies.
- The fourth migration adds both tables. `httpapi.New` now takes an `Options` struct.

### App Links

The QR link `<PUBLIC_BASE_URL>/device?code=…` opens the app when it is installed, through an Android App Link with `autoVerify` on the production host. Android verifies it against `GET /.well-known/assetlinks.json`: always 200 JSON with no redirect, one statement with relation `delegate_permission/common.handle_all_urls` per package.

The packages and their SHA-256 signing fingerprints are hard-coded in `internal/httpapi/assetlinks.go`, as they are public and change only with the signing key: release (`com.armanmaurya.internetradio`, one key for both the FOSS and Play builds) and nightly (`.nightly`). Debug builds (`.debug`) claim only their own development server's host, which cannot be verified, so they are not listed. A new or changed key means a code change and a deploy.

### Done when

With the server running locally, a test can start a TV sign-in, poll it, approve it on the web page with an emailed code and through the app API, get a working token on the next poll, and not get one a second time. Tests also cover expiry, denial, wrong codes and their limits, polling too fast, and the approving account being deleted. The web page is checked in a real browser.

### Still open

- The domain. `radiocloudnetwork.com` is planned but not bought.

## Step 6: admin pages

A few HTML pages built into the server, for looking after accounts once it is hosted. They work the same in development. Adminer stays for local work on the database.

### Admins

- Admins are the addresses in `ADMIN_EMAILS`, comma-separated. There is no admin role in the database and no page that makes admins.
- The list is checked on every request, so removing an address ends that admin's access at once.
- With `ADMIN_EMAILS` empty, `/admin` does not exist (404).

### Signing in

- `/admin/login` takes an email and the admin password, and sends a code by the same rules as the app. The password is needed because a 6-digit code alone can be guessed by someone patient, and so that access to an admin's inbox is not enough.
- `ADMIN_PASSWORD` is one password for all admins, at least 32 characters. The server refuses to start without it when there are admins, except in development, where it may be left out.
- If the address is not an admin, the password is wrong, a limit is reached or sending fails, the page looks the same and no code is sent, so it does not reveal who is an admin. All of these are logged, and so is a wrong code, with the reason and for refused sign-ins the IP address, but never the email, password or code. They are not in the audit log, as anyone could fill the database with them. Only an admin with the right password causes an email, so response time reveals nothing useful either.
- Admin codes are separate from the app's, and neither works in place of the other. Anyone can request app codes for an admin's address and guess at them, and that must not keep the admin out. In `otps` they are stored with `admin:` before the address, which no valid address starts with. Only the limits per email apply to them (one per minute, 5 per hour), not those per IP or the daily cap, which others can use up. The daily caps stay 10 under the providers' limits, which leaves room for them.
- The code form carries a signed proof that the password was given for that address, valid for 10 minutes. Guesses without it do not count against a code, so only someone with the password can use up its tries.
- The code is checked like the app's (including the development code), but creates no user and no app session.
- An admin session is a random token in a cookie, `HttpOnly`, `SameSite=Strict`, path `/admin`, and `Secure` everywhere except development (browsers drop `Secure` cookies over plain HTTP from any address but `localhost`). Only its hash is stored, in `admin_sessions`. It lasts 12 hours and is not extended.
- Every form that changes something carries a token derived from the session token, and the server checks it.
- Forms may be up to 16 KB. Anyone can post to the sign-in page, and without a limit a few large uploads used up the server's memory.

### Pages

Server-rendered with `html/template` and one CSS file, both built into the binary with `embed`. No JavaScript and no new dependencies. Pages send a strict `Content-Security-Policy` and cannot be framed.

| Page | Shows | Actions |
|---|---|---|
| `/admin/` | The dashboard (see below). Signing in leads here | |
| `/admin/users` | Email, created, last active, stations, devices. Search by part of the email, 50 per page | |
| `/admin/users/{id}` | The same, plus each device's name, created and last used | Sign a device out. Delete the account, confirmed by typing its email |
| `/admin/users/{id}/stations` | The user's stations in their order: name, stream URL, country, tags, added. Read-only | |
| `/admin/stations` | Every station over all libraries, once per station ID: the most common name, stream URL and country, a custom mark, and how many users have it. Most common first, search by name or stream URL, 50 per page. No user is named | |
| `/admin/stations/{id}` | The station, and each user who has it with their own name, stream and added time. Each view is recorded | |
| `/admin/audit` | Admin actions, newest first, 50 per page | |

The users and user pages show only station counts. Stations are on their own page, linked from the user's page, so that opening them is a deliberate step, and every view is recorded. Admins cannot change stations.

### Dashboard

Totals only, with no user named except in the last 10 audit log entries, so opening it is not recorded.

- **Counts:** users, signed-in devices, stations and saved songs. A user is active if a device of theirs was used in the last 7 days.
- **Sign-ups:** a bar for each of the last 30 UTC days, from when the existing accounts were created. A deleted account disappears from it. The server draws it as SVG, with the numbers in a table below.
- **Emails sent today** in UTC, against the daily limit.
- **Warnings,** on the page only: 80% of the daily email limit used, the limit reached, or 20 wrong emailed-code attempts from other networks in an hour.

It uses only what is stored for other reasons (decided: no migration for now). There is no history of active users or emails: codes are deleted after a day, and a session keeps only when it was last used. That would need a table of daily totals.

### Audit log

`admin_audit`: `id`, `at`, `admin_email`, `action` (`sign_in`, `sign_out`, `sign_out_device`, `delete_user`, `view_stations`, `view_station_users`), `target_user_id`, `target_email`, `detail`, `ip`. It has no foreign key, so entries outlive deleted accounts. Deleting an account and recording it happen in one transaction, and so do reading a user's stations, or a station's users, and recording the view.

### Code

- A new `internal/admin` package, mounted under `/admin/` by `internal/httpapi`, so requests are logged the same way.
- `internal/auth` gains a way to check a code without creating a session, and to delete an account inside a caller's transaction.
- A third migration adds `admin_sessions` and `admin_audit`.

## Step 7: saved songs

A song the user stars in the app is synced like a station, through the same request. It belongs to the station it was playing on, which need not be in the library. Removing a station from the account removes its songs too.

### Route

`POST /v1/me/sync` takes three more kinds of change in the same `changes` list:

```json
{"op": "star", "id": "…", "starred_at": "…", "track": {"station_id": "…", "title": "…", "raw_title": "…", "artist": "…", "cover_url": "…"}}
{"op": "edit_track", "id": "…", "track": {"title": "…", "artist": "…", "cover_url": "…"}}
{"op": "unstar", "id": "…"}
```

The answer gains `tracks`, a list of `{"id", "track", "starred_at"}` sorted newest first, and `removed_tracks`, a list of IDs. `since`, `version`, `full`, `batch` and `refused` cover stations and songs together.

`id` is made once by the app from the station's ID and the raw title (a version 5 UUID), so two devices that save the same song make the same ID. The server accepts any UUID and does not check how it was made. The app keeps the ID with the song, even if the title is corrected.

### Applying changes

| Change | Song is saved | Song was removed, or never seen |
|---|---|---|
| `star` | Keep the account's copy and date, and fill in an artist or cover it lacks | Save it, with the new details and date |
| `edit_track` | Replace the title, and fill in an artist or cover it lacks. The station and raw title never change | Do nothing |
| `unstar` | Mark it removed and blank its details | Do nothing |

- **Title:** the app cleans it up a few seconds after a song starts, which may be after it was starred, so it can change. The last title to arrive counts, as an `edit_track` does not say what it was based on. The app looks up the artist and cover by itself too, and different devices can find different ones. Only filling in missing ones keeps devices from overwriting each other forever.
- **What the account kept:** the answer always includes the account's side of every song in the batch, in `tracks` or `removed_tracks`, even if `since` says the device has it or the account does not know it. That tells the device when its change had no effect. As for stations, a refused song is not reported as removed because of that.
- **First sync on a device:** as for stations, both sides are joined. `removed_tracks` is empty, and the device sends a `star` for the songs that only it has.
- **Same title twice:** the app cannot hold two songs of a station with the same title, ignoring case and outer spaces, but a corrected title or two devices can make them the same. The server then keeps the song that had the title before the batch, or else the first in the batch, and removes the other. It looks at the result of the whole batch, in which two songs may have swapped titles.
- **Removing a station:** when a `remove` is applied, the server removes all songs of that station in the same step, also those the device does not know about. They come back in `removed_tracks` like any other removed song, so the app need not send an `unstar` for them. A song from a station that is not removed in the same batch needs its own `unstar`, for example if the station was refused with `library_full`.
- **Saved too late:** a `star` for a station that another device removed, from a device that did not know yet (the removal is newer than its `since`), is not saved, and its ID comes back in `removed_tracks`. Otherwise the song would be left without its station. The app keeps the song and asks the user about the station (see "When both sides changed"). This is not about a device that is signing in, or one that adds the station in the same batch before the `star`.
- **Saved after removing:** a station can be played without being in the library, so a `star` that comes after the `remove`, in the same batch or later, is saved. A station that is added back starts without its old songs.

### Table

`starred_tracks`: `version`, `starred_at`, `removed_at`, `user_id` (cascade on delete), `track_id`, `station_id` (empty once removed), `title`, `raw_title`, `artist`, `cover_url`. Primary key `(user_id, track_id)`. There is no index on `version`: even with all 50,000 rows, finding what changed takes about 6 ms.

Each user has their own copy of a song. Sharing one between users would let whoever saves it first choose the title and picture that everyone else sees.

One version counter covers stations and songs. That needs no second `since`, and no released app syncs only stations.

### Limits

- 15,000 songs per user, and 50,000 rows including removed ones, of which the oldest make room as for stations. 15,000 ordinary songs take about 5 MB in the database, and a full download of them with 2,000 stations is about 6.5 MB. Beyond that `star` is refused with `library_full`, which here is only about songs.
- 1 KB for title, raw title, artist and cover link together, also enforced by the database. A title and station ID are required. `starred_at` follows the rule for `added_at`. Otherwise `invalid`.
- Songs count towards the limits on syncing in step 2.

### Not included

- The lyrics a user picked. The app also sets them by itself, so devices would overwrite each other.
- The station's name, which only a list of saved songs from all stations would need.

## Step 8: public pages

Everything is served from one address, `radiocloudnetwork.com` (decided): the API under `/v1`, `/device`, `/admin`, and public pages for people. It replaced `api.radiocloudnetwork.com` on 2026-12-28, before any app release used that.

- `/`: a short page about the service, with a list of the apps that work with it.
- `/privacy`: the privacy policy for the service only; each app needs its own. It must be changed along with what is stored or who hosts it.
- `/delete-account`: deletes an account without an app, as Google Play requires. It emails a code by the usual rules and limits, and the right code deletes the account. Asking for a code looks the same whether or not there is an account. An account is never created here. Forms from other sites are refused by their `Origin`.
- `/docs`: the API reference, for developers. A test fails if a `/v1` route is missing from it.

The pages are in `internal/site`, server-rendered with `html/template` and `embed` like the others, with a strict CSP, no JavaScript and no new dependencies. Any other unknown address still gets the JSON 404.

They are plain on purpose (decided): black on white, or white on black in dark mode, system fonts, no colours and no logo. The app's icon is not used, as Radio Cloud is its own service. The TV sign-in page has the same look.
