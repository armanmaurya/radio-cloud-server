-- +goose Up

-- One row per signed-in admin browser. Admins are listed in ADMIN_EMAILS, not
-- here, so the email is checked against that list on every request.
CREATE TABLE admin_sessions (
    id         uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    email      text        NOT NULL,
    token_hash bytea       NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL
);

-- What admins did. No foreign keys, so entries outlive deleted accounts.
CREATE TABLE admin_audit (
    id             bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    at             timestamptz NOT NULL DEFAULT now(),
    admin_email    text        NOT NULL,
    action         text        NOT NULL,
    target_user_id uuid,
    target_email   text        NOT NULL DEFAULT '',
    detail         text        NOT NULL DEFAULT '',
    ip             inet
);

-- +goose Down

DROP TABLE admin_audit;
DROP TABLE admin_sessions;
