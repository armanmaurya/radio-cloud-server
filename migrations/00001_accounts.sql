-- +goose Up

CREATE TABLE users (
    id         uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    email      text        NOT NULL UNIQUE CHECK (email <> '' AND email = lower(btrim(email))),
    created_at timestamptz NOT NULL DEFAULT now()
);

-- One-time sign-in codes sent by email. They are tied to an email address, not
-- a user, because the account may not exist until the code is verified.
CREATE TABLE otps (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    email       text        NOT NULL CHECK (email <> '' AND email = lower(btrim(email))),
    code_hash   bytea       NOT NULL CHECK (octet_length(code_hash) = 32),
    request_ip  inet        NOT NULL,
    attempts    integer     NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    expires_at  timestamptz NOT NULL,
    consumed_at timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- For finding the latest code and for the per-email and per-IP limits.
CREATE INDEX otps_email_created_at_idx ON otps (email, created_at);
CREATE INDEX otps_request_ip_created_at_idx ON otps (request_ip, created_at);

-- One row per signed-in device. Only the hash of its token is stored.
CREATE TABLE sessions (
    id           uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id      uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    token_hash   bytea       NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    device_name  text        NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL
);

CREATE INDEX sessions_user_id_idx ON sessions (user_id);

-- +goose Down

DROP TABLE sessions;
DROP TABLE otps;
DROP TABLE users;
