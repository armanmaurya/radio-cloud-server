# Radio Cloud

A backend service that syncs radio stations and saved songs between a user's
devices. Radio apps use it through a JSON API.

- Sign-in with a code sent by email, no passwords
- TV sign-in with a QR code
- Station and saved song sync
- Admin pages

Apps that use it:

- [Internet Radio](https://github.com/armanmaurya/InternetRadio) for Android

Written in plain Go, with Postgres.

## Run it locally

You need Docker on Linux.

1. Copy the settings: `cp .env.example .env`
2. In `.env`, set `OTP_SECRET` to the output of `openssl rand -hex 32`
3. Start everything: `docker compose up`

The API is then at http://localhost:8080. Sign-in codes are printed in the
terminal instead of being emailed.

## Run the tests

With the containers running:

    docker compose exec server go test ./...

## Documentation

- [Design](docs/design.md): how it works, the API and the decisions behind it
- [Deployment](docs/deploy.md): running it on Google Cloud Run
