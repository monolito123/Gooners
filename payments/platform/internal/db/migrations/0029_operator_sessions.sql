-- 0029: the back-office's operator sessions (internal/backoffice). An operator signs in at the
-- company's identity provider; the browser then holds only a random token in a cookie, and
-- this row says whose it is. Signing out deletes the row; expired rows are deleted at the
-- next sign-in.
CREATE TABLE operator_sessions (
  token_hash  BYTEA       PRIMARY KEY,           -- SHA-256 of the cookie's token; the token itself is never stored
  email       TEXT        NOT NULL,              -- the verified e-mail: the actor of everything done in the session
  subject     TEXT        NOT NULL,              -- the provider's subject and issuer, kept with it
  issuer      TEXT        NOT NULL,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  seen_at     TIMESTAMPTZ NOT NULL DEFAULT now(), -- the last request: idle sessions end
  expires_at  TIMESTAMPTZ NOT NULL               -- the session's absolute end
);
CREATE INDEX operator_sessions_by_expiry ON operator_sessions (expires_at);
