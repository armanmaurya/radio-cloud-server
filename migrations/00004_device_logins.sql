-- +goose Up

-- TV sign-ins waiting for, or given, approval from a phone. Only the hash of the
-- device code is stored. The session is created when the TV collects it, so its
-- token is never stored either.
CREATE TABLE device_logins (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    device_code_hash bytea       NOT NULL UNIQUE CHECK (octet_length(device_code_hash) = 32),
    user_code        text        NOT NULL UNIQUE CHECK (user_code ~ '^[BCDFGHJKLMNPQRSTVWXZ]{8}$'),
    device_name      text        NOT NULL,
    request_ip       inet        NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    expires_at       timestamptz NOT NULL,
    last_polled_at   timestamptz,
    user_id          uuid        REFERENCES users (id) ON DELETE CASCADE,
    approved_at      timestamptz,
    denied_at        timestamptz,
    claimed_at       timestamptz,
    CHECK ((approved_at IS NULL) = (user_id IS NULL)),
    CHECK (approved_at IS NULL OR denied_at IS NULL)
);

CREATE INDEX device_logins_request_ip_created_at_idx ON device_logins (request_ip, created_at);
CREATE INDEX device_logins_user_id_idx ON device_logins (user_id);

-- Wrong user codes, for limiting guesses. subject is "ip:<address>" for the
-- web page and "session:<id>" for the app.
CREATE TABLE device_code_misses (
    subject    text        NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX device_code_misses_subject_created_at_idx ON device_code_misses (subject, created_at);

-- +goose Down

DROP TABLE device_code_misses;
DROP TABLE device_logins;
