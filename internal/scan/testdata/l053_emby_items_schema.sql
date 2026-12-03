-- L-053 复现用表结构：生产 pg_dump -s -t emby_items（2026-12-03），
-- 已去掉外键（需 emby_libraries 表）、OWNER/GRANT 与 6 个 pg_trgm
-- GIN 索引（与扫描写路径无关）；ix_emby_items_guid 唯一索引原样保留。
--
-- PostgreSQL database dump
--


-- Dumped from database version 16.16
-- Dumped by pg_dump version 16.16

SET statement_timeout = 0;
SET lock_timeout = 0;
SET idle_in_transaction_session_timeout = 0;
SET client_encoding = 'UTF8';
SET standard_conforming_strings = on;
SET check_function_bodies = false;
SET xmloption = content;
SET client_min_messages = warning;
SET row_security = off;

SET default_tablespace = '';

SET default_table_access_method = heap;

--
-- Name: emby_items; Type: TABLE; Schema: public; Owner: aetrix
--

CREATE TABLE public.emby_items (
    id integer NOT NULL,
    guid character varying(32) NOT NULL,
    library_id integer NOT NULL,
    item_type character varying(20) NOT NULL,
    name character varying(300) NOT NULL,
    original_title character varying(300),
    sort_name character varying(300),
    overview text,
    tagline character varying(300),
    parent_id integer,
    series_id integer,
    season_number integer,
    episode_number integer,
    production_year integer,
    community_rating double precision,
    official_rating character varying(20),
    genres text,
    tags text,
    studios text,
    platforms text,
    tmdb_id character varying(20),
    imdb_id character varying(20),
    tmdb_loose_repair_at timestamp without time zone,
    aliases text,
    pinyin_full text,
    pinyin_initials text,
    countries text,
    languages text,
    file_path character varying(1024),
    drive_file_id character varying(64),
    source_id integer,
    provider_file_id character varying(128),
    scan_title character varying(300),
    scan_year integer,
    content_hash character varying(40),
    content_hash_algo character varying(16),
    identity_json text,
    drive_share_ok boolean,
    drive_share_checked_at timestamp without time zone,
    container character varying(20),
    size bigint,
    file_mtime double precision,
    duration_ticks bigint,
    metadata_runtime_ticks bigint,
    bitrate bigint,
    width integer,
    height integer,
    video_codec character varying(30),
    audio_codec character varying(30),
    audio_languages character varying(200),
    subtitle_languages character varying(200),
    video_resolution character varying(10),
    media_source character varying(30),
    poster_path character varying(1024),
    backdrop_path character varying(1024),
    primary_image_url character varying(1024),
    backdrop_image_url character varying(1024),
    poster_blur_hash character varying(64),
    backdrop_blur_hash character varying(64),
    last_probed_at timestamp without time zone,
    moov_position character varying(10),
    probe_status character varying(20),
    probe_priority integer,
    probe_attempts integer,
    probe_next_retry_at timestamp without time zone,
    probe_claimed_at timestamp without time zone,
    probe_last_error character varying(255),
    last_scraped_at timestamp without time zone,
    repair_requested_at timestamp without time zone,
    is_hidden boolean,
    date_added timestamp without time zone,
    last_content_added_at timestamp without time zone,
    premiere_date timestamp without time zone,
    date_modified timestamp without time zone,
    file_fingerprint character varying(64),
    enrich_status character varying(20),
    enrich_attempts integer,
    enrich_next_retry_at timestamp without time zone,
    enrich_claimed_at timestamp without time zone,
    enrich_claim_token character varying(32),
    enrich_last_error character varying(255),
    enrich_failed_reschedules integer,
    enrich_none_reschedules integer,
    enrich_priority integer,
    enrich_field_refill_done boolean,
    metadata_locked boolean,
    metadata_source character varying(20),
    external_ids text,
    identity_bound boolean,
    has_identity boolean,
    deleted_at timestamp without time zone,
    missing_since timestamp without time zone,
    missing_count integer DEFAULT 0 NOT NULL,
    merged_into_id integer,
    upstream_source_id integer,
    manual_unbound boolean DEFAULT false,
    chapters_json text,
    primary_image_source character varying(20) DEFAULT NULL::character varying
);



--
-- Name: emby_items_id_seq; Type: SEQUENCE; Schema: public; Owner: aetrix
--

CREATE SEQUENCE public.emby_items_id_seq
    AS integer
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;



--
-- Name: emby_items_id_seq; Type: SEQUENCE OWNED BY; Schema: public; Owner: aetrix
--

ALTER SEQUENCE public.emby_items_id_seq OWNED BY public.emby_items.id;


--
-- Name: emby_items id; Type: DEFAULT; Schema: public; Owner: aetrix
--

ALTER TABLE ONLY public.emby_items ALTER COLUMN id SET DEFAULT nextval('public.emby_items_id_seq'::regclass);


--
-- Name: emby_items emby_items_pkey; Type: CONSTRAINT; Schema: public; Owner: aetrix
--

ALTER TABLE ONLY public.emby_items
    ADD CONSTRAINT emby_items_pkey PRIMARY KEY (id);


--
-- Name: idx_item_added; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_added ON public.emby_items USING btree (date_added, item_type);


--
-- Name: idx_item_aliases_trgm; Type: INDEX; Schema: public; Owner: aetrix
--



--
-- Name: idx_item_browse_sort; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_browse_sort ON public.emby_items USING btree (item_type, sort_name, id) WHERE ((is_hidden = false) AND (deleted_at IS NULL));


--
-- Name: idx_item_browse_sort_all; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_browse_sort_all ON public.emby_items USING btree (sort_name, id) WHERE ((is_hidden = false) AND (deleted_at IS NULL));


--
-- Name: idx_item_content_hash; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_content_hash ON public.emby_items USING btree (content_hash);


--
-- Name: idx_item_drive_file_id; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_drive_file_id ON public.emby_items USING btree (drive_file_id);


--
-- Name: idx_item_enrich; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_enrich ON public.emby_items USING btree (enrich_status, enrich_next_retry_at, enrich_priority);


--
-- Name: idx_item_enrich_claim_cover; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_enrich_claim_cover ON public.emby_items USING btree (enrich_status, enrich_next_retry_at) INCLUDE (series_id, date_added, library_id, id, enrich_priority, item_type, parent_id, repair_requested_at, metadata_locked, tmdb_id, imdb_id, external_ids) WHERE ((deleted_at IS NULL) AND (merged_into_id IS NULL));


--
-- Name: idx_item_enrich_claimed; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_enrich_claimed ON public.emby_items USING btree (enrich_claimed_at);


--
-- Name: idx_item_enrich_open_parent; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_enrich_open_parent ON public.emby_items USING btree (id) WHERE (((item_type)::text = ANY ((ARRAY['series'::character varying, 'season'::character varying])::text[])) AND ((enrich_status)::text = ANY ((ARRAY['pending'::character varying, 'enriching'::character varying])::text[])) AND (deleted_at IS NULL));


--
-- Name: idx_item_identity_gate; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_identity_gate ON public.emby_items USING btree (item_type, has_identity, library_id) WHERE (deleted_at IS NULL);


--
-- Name: idx_item_last_content_added; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_last_content_added ON public.emby_items USING btree (last_content_added_at);


--
-- Name: idx_item_lib_deleted; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_lib_deleted ON public.emby_items USING btree (library_id, deleted_at);


--
-- Name: idx_item_lib_type; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_lib_type ON public.emby_items USING btree (library_id, item_type);


--
-- Name: idx_item_merged_into_id; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_merged_into_id ON public.emby_items USING btree (merged_into_id);


--
-- Name: idx_item_name_trgm; Type: INDEX; Schema: public; Owner: aetrix
--



--
-- Name: idx_item_original_title_trgm; Type: INDEX; Schema: public; Owner: aetrix
--



--
-- Name: idx_item_parent; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_parent ON public.emby_items USING btree (parent_id);


--
-- Name: idx_item_pinyin_full_trgm; Type: INDEX; Schema: public; Owner: aetrix
--



--
-- Name: idx_item_pinyin_initials_trgm; Type: INDEX; Schema: public; Owner: aetrix
--



--
-- Name: idx_item_probe; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_probe ON public.emby_items USING btree (probe_status, probe_priority, id);


--
-- Name: idx_item_probe_claim; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_probe_claim ON public.emby_items USING btree (probe_status, probe_priority, id) INCLUDE (file_path, item_type, video_codec, duration_ticks, last_probed_at, probe_next_retry_at, library_id) WHERE (((probe_status)::text = 'pending'::text) AND (deleted_at IS NULL) AND (merged_into_id IS NULL));


--
-- Name: idx_item_probe_retry; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_probe_retry ON public.emby_items USING btree (probe_status, probe_next_retry_at);


--
--



--
-- Name: idx_item_series; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX idx_item_series ON public.emby_items USING btree (series_id);


--
-- Name: idx_item_sort_name_trgm; Type: INDEX; Schema: public; Owner: aetrix
--



--
-- Name: ix_emby_items_enrich_status; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX ix_emby_items_enrich_status ON public.emby_items USING btree (enrich_status);


--
-- Name: ix_emby_items_file_fingerprint; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX ix_emby_items_file_fingerprint ON public.emby_items USING btree (file_fingerprint);


--
-- Name: ix_emby_items_file_path; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX ix_emby_items_file_path ON public.emby_items USING btree (file_path);


--
-- Name: ix_emby_items_guid; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE UNIQUE INDEX ix_emby_items_guid ON public.emby_items USING btree (guid);


--
-- Name: ix_emby_items_tmdb_id; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX ix_emby_items_tmdb_id ON public.emby_items USING btree (tmdb_id);


--
-- Name: ix_emby_items_upstream_source_id; Type: INDEX; Schema: public; Owner: aetrix
--

CREATE INDEX ix_emby_items_upstream_source_id ON public.emby_items USING btree (upstream_source_id);


--


--


--


--


--
-- Name: TABLE emby_items; Type: ACL; Schema: public; Owner: aetrix
--



--
-- Name: SEQUENCE emby_items_id_seq; Type: ACL; Schema: public; Owner: aetrix
--



--
-- PostgreSQL database dump complete
--


