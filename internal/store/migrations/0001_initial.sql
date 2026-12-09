-- +goose Up
-- Existing installations already have the initial tables.
CREATE TABLE IF NOT EXISTS subscriptions (
    id          bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    chat_id     bigint  NOT NULL UNIQUE,
    -- The followed group, such as 2.1; NULL follows every group.
    grp         text    CHECK (grp ~ '^[0-9]+\.[0-9]+$'),
    -- True once the first schedule is queued.
    initialized boolean NOT NULL DEFAULT false,
    -- Also used as the subscription ETag.
    version     integer NOT NULL DEFAULT 1 CHECK (version > 0),
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- A rendered schedule image. Every recipient of one image shares the row,
-- so it is uploaded once and then sent by its file_id.
CREATE TABLE IF NOT EXISTS photos (
    id      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    day     date   NOT NULL,           -- the day the image shows
    name    text   NOT NULL CHECK (name LIKE '%.png'),  -- 2026-02-13-1.1.png
    png     bytea  NOT NULL,
    file_id text                       -- NULL until Telegram has it
);

-- One message to one subscriber: an image with its caption, or a text.
CREATE TABLE IF NOT EXISTS deliveries (
    id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    sub_id     bigint  NOT NULL REFERENCES subscriptions ON DELETE CASCADE,
    photo_id   bigint  REFERENCES photos,   -- NULL: a text message
    day        date    NOT NULL,             -- the first day it shows
    body       text    NOT NULL,             -- the HTML text or caption
    attempts   integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    last_error text,
    sent_at    timestamptz,                  -- NULL: not delivered yet
    created_at timestamptz NOT NULL DEFAULT now()
);

-- The queue reads undelivered rows by subscriber and id: the next delivery,
-- and whether the same subscriber has an earlier one pending. Sent rows,
-- almost all of them, are not in the index.
CREATE INDEX IF NOT EXISTS deliveries_pending ON deliveries (sub_id, id) WHERE sent_at IS NULL;
-- The FK to photos has no index of its own otherwise; deleting old photos
-- checks it.
CREATE INDEX IF NOT EXISTS deliveries_photo ON deliveries (photo_id) WHERE photo_id IS NOT NULL;

-- The schedule texts last queued for today and tomorrow.
CREATE TABLE IF NOT EXISTS schedule_days (
    day  date PRIMARY KEY,
    body text NOT NULL CHECK (body <> '')
);

-- Single-row tables: the schedule API ETag with the day it was saved, and
-- the bot's next getUpdates offset.
CREATE TABLE IF NOT EXISTS schedule_etag (
    id   boolean PRIMARY KEY DEFAULT true CHECK (id),
    etag text NOT NULL,
    day  date NOT NULL
);

CREATE TABLE IF NOT EXISTS bot_offset (
    id            boolean PRIMARY KEY DEFAULT true CHECK (id),
    update_offset bigint NOT NULL
);
