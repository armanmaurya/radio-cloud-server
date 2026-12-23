# InternetRadio Cloud

Go backend for the InternetRadio Android app: station library backup and sync across devices.

**Read `docs/design.md` before doing any work.** It holds the decisions, the step 1 design and the later steps.
The Android app is in the sibling folder `../InternetRadio`.

## Working agreements

- Work one step at a time. Do not start a later step until asked.
- Propose changes and wait for a go-ahead before building.
- Never add Claude as co-author, or any AI attribution, to commits or PRs.
- "Commit message" means give the text only. Do not run `git commit`.
- Never commit `.env` or print its secrets. Add new settings to `.env.example` with placeholder values.

## Stack

Plain Go, Postgres, Resend for email. No backend framework (PocketBase was considered and rejected).
