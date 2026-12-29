-- Removes the fixture. Runs before it and after the tests.
\set ON_ERROR_STOP on
SET client_min_messages TO warning;
SET search_path TO public;
BEGIN;
DROP VIEW IF EXISTS rt_book_view, rt_author_view, rt_ro_view CASCADE;
DROP TABLE IF EXISTS rt_authors, rt_books, rt_tags, rt_book_tags, rt_profiles, rt_people, rt_docs, rt_notes, rt_secret,
  rt_pairs, rt_children, rt_messages, rt_users, rt_defaults, rt_nopk, "rt_we""ird; t", rt_events, rt_counters CASCADE;
DO $$ DECLARE f regprocedure; BEGIN
  FOR f IN SELECT oid::regprocedure FROM pg_proc WHERE pronamespace = 'public'::regnamespace AND proname LIKE 'rt\_%' LOOP
    EXECUTE 'DROP ROUTINE IF EXISTS ' || f || ' CASCADE';
  END LOOP;
END $$;
DROP TYPE IF EXISTS rt_mood CASCADE;
DROP DOMAIN IF EXISTS rt_positive CASCADE;
COMMIT;
