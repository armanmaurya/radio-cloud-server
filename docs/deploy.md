# Deploying to Cloud Run

The server runs on Google Cloud Run, built from this repo's `Dockerfile`, with Postgres on Aiven. Everything below is done in the Google Cloud console. `.env` is not used in production: settings are set on the service, and secrets are kept in Secret Manager.

## 1. Before you start

- A Google Cloud project with billing turned on. Cloud Run's free tier still needs a billing account.
- The Aiven Postgres service running. Note its **cloud and region** on the service's overview page, and pick the Cloud Run region nearest to it. Every request goes to the database, so the distance matters.
- In Aiven, check the connection limit (`max_connections`). Each Cloud Run instance opens up to `pool_max_conns` connections, so `max instances × pool_max_conns` must stay under it, with room left for migrations and Aiven itself. The settings below use 3 × 5 = 15.
- In Brevo: turn off **Authorized IPs** for the API key (Security > Authorized IPs). Cloud Run has no fixed outgoing IP, so Brevo would refuse it. Check that `radiocloudnetwork.com` is verified under Senders & Domains.

## 2. Secrets

Secret Manager > Create secret, one for each. Paste the value only, with no quotes and no name, and no trailing newline.

| Secret name | Value |
|---|---|
| `DATABASE_URL` | Aiven's service URI with `&pool_max_conns=5` added at the end: `postgres://avnadmin:<password>@<host>:<port>/defaultdb?sslmode=require&pool_max_conns=5` |
| `OTP_SECRET` | A new one, not the one in your `.env`: run `openssl rand -hex 32` |
| `BREVO_API_KEY` | The Brevo key |
| `ADMIN_PASSWORD` | For the admin pages. Run `openssl rand -hex 32` again, and keep a copy in your password manager |

`sslmode=require` encrypts the connection but does not check Aiven's certificate. To check it too, see "Stricter database TLS" at the end.

## 3. The service

Cloud Run > Deploy container > **Service**.

1. **Source:** "Continuously deploy from a repository". Set up Cloud Build, connect GitHub, choose `armanmaurya/radio-cloud-server`, branch `^main$`, build type **Dockerfile**, source location `/Dockerfile`. Each push to `main` then deploys.
2. **Service name:** `radio-cloud`. **Region:** the one nearest Aiven (step 1).
3. **Authentication:** allow unauthenticated invocations. The app calls the API without Google sign-in; the server does its own.
4. **Billing:** request-based. **Minimum instances:** 0. **Maximum instances:** 3.
5. **Container > Settings:** port 8080 (the server reads `PORT`, which Cloud Run sets). 512 MiB and 1 CPU are plenty. Request timeout: leave 300 seconds.
6. **Container > Variables & secrets > Environment variables:**

   | Name | Value |
   |---|---|
   | `APP_ENV` | `production` |
   | `PUBLIC_BASE_URL` | `https://radiocloudnetwork.com` |
   | `EMAIL_PROVIDER` | `brevo` |
   | `EMAIL_FROM` | `Radio Cloud <noreply@radiocloudnetwork.com>` |
   | `ADMIN_EMAILS` | your admin address(es), comma-separated |
   | `TRUSTED_PROXY_HOPS` | `1` (check it in step 6) |

   Leave out `DEV_SIGNIN_CODE`: the server refuses to start with it outside development.

7. **Secrets exposed as environment variables:** `DATABASE_URL`, `OTP_SECRET`, `BREVO_API_KEY` and `ADMIN_PASSWORD`, each from the secret of the same name, version `latest`. If the console says the service account cannot read them, grant it **Secret Manager Secret Accessor**.
8. **Container > Health checks:** add a startup probe, HTTP, path `/health`. It does not touch the database.
9. Create. The first build takes a few minutes. The service then starts, but the API fails until the tables exist (step 4).

## 4. Migrations

The server only migrates by itself in development, because several instances may start at once. Elsewhere, `server migrate` is a separate step: a Cloud Run **job**.

Cloud Run > Jobs > Create job:

1. **Container image:** Select, then the image the service's build pushed to Artifact Registry (in the service's region, usually under `cloud-run-source-deploy` > `radio-cloud`). Pick the newest one. The service's Revisions tab shows which image it runs.
2. **Name:** `radio-cloud-migrate`. **Region:** the same as the service.
3. **Container arguments:** `migrate`.
4. **Variables and secrets:** the same as the service in step 3. Settings are checked before migrating, so all of them are needed.
5. **Task timeout:** 5 minutes. **Max retries:** 0.
6. Create, then **Execute**. Its logs end with `database migrated applied=5` the first time.

**After any push that adds a file to `migrations/`:** once the new build is done, edit the job, select the newest image, and execute it. Until the job has run, whatever needs the new tables or columns fails. `00005_starred_tracks.sql` also renames a column, but only syncing uses it, so syncing fails until then and everything else works. If a later migration removes or renames something that released apps depend on, run the job before the new version takes traffic.

## 5. The domain

The app and the TV sign-in QR codes use `https://radiocloudnetwork.com`.

**If the region supports Cloud Run domain mappings** (Cloud Run > Manage custom domains lists the ones that do):

1. Add mapping: service `radio-cloud`, domain `radiocloudnetwork.com`. Verify the domain in Google Search Console when asked.
2. In Cloudflare DNS, add the 8 records Google shows (4 `A` and 4 `AAAA`, all with the name `@`), with the proxy **off** (grey cloud). Google issues the certificate itself. That usually takes under an hour, but can take a day, and HTTPS fails until then. So when moving to another domain, keep the old mapping until the new one works.

**If it does not:** put a Google load balancer in front (it costs a monthly fee), or use Cloudflare's proxy in front of the `run.app` address. Either way, ask first: each adds a proxy, and `TRUSTED_PROXY_HOPS` must then be checked again.

## 6. Checks

1. `https://radiocloudnetwork.com/health` returns `{"status":"ok"}`.
2. Sign in to `https://radiocloudnetwork.com/admin` with an address from `ADMIN_EMAILS` and the admin password. The code should arrive by email.
3. **`TRUSTED_PROXY_HOPS`:** open the Audit log page. The IP on your `sign_in` entry must be your own public IP (search "what is my IP"). If it is a Google address (such as `169.254.…`) or someone else's, the setting is wrong, and IP rate limits will either lump all users together or let clients fake their address. Tell Claude what you see.
4. In the app, sign in and sync. On a TV, try the QR sign-in.

## Stricter database TLS

To make the server check Aiven's certificate, not only encrypt the connection:

1. Download the CA certificate from the Aiven service's overview page.
2. Create a secret `AIVEN_CA` from that file.
3. In the service and the job, mount it as a **volume**: Variables & secrets > Volumes > Secret, path `/secrets`, file name `aiven-ca.pem`.
4. Create a new version of the `DATABASE_URL` secret with `sslmode=verify-full&sslrootcert=/secrets/aiven-ca.pem&pool_max_conns=5`.
5. Deploy a new revision, and run the job once, to check both still connect.
