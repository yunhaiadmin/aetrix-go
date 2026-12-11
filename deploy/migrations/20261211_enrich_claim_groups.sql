-- 批 4（工程攻坚）：enrich 认领增量组表。
-- 应用侧 ensureClaimGroupTable 为权威（建表/函数/触发器/回填均幂等），
-- 本文件为存档镜像，勿单独手工执行后与应用口径漂移。

CREATE TABLE IF NOT EXISTS enrich_claim_groups (
	gid bigint NOT NULL,
	library_id bigint NOT NULL,
	queue text NOT NULL,
	skip_episode boolean NOT NULL,
	ban_hold boolean NOT NULL,
	a_count bigint NOT NULL,
	a_max_priority bigint,
	a_max_date_added timestamptz,
	a_gate boolean NOT NULL,
	t_count bigint NOT NULL,
	t_max_priority bigint,
	t_max_date_added timestamptz,
	t_gate boolean NOT NULL,
	min_next_retry_at timestamptz,
	max_next_retry_at timestamptz,
	-- sort_* 是 A∪T 上界排序键（静态可索引）：取组先按它索引序
	-- 取候选池，再在 Go 按 due 精确键重排截断。
	sort_prio bigint GENERATED ALWAYS AS (GREATEST(a_max_priority, t_max_priority)) STORED,
	sort_date timestamptz GENERATED ALWAYS AS (GREATEST(a_max_date_added, t_max_date_added)) STORED,
	PRIMARY KEY (gid, library_id, queue, skip_episode, ban_hold)
);
CREATE INDEX IF NOT EXISTS idx_enrich_claim_groups_variant
	ON enrich_claim_groups (queue, skip_episode, ban_hold,
		sort_prio DESC NULLS FIRST, sort_date DESC NULLS FIRST)
	INCLUDE (gid, library_id, a_count, a_max_priority, a_max_date_added,
	         a_gate, t_count, t_max_priority, t_max_date_added, t_gate,
	         min_next_retry_at, max_next_retry_at);

CREATE OR REPLACE FUNCTION enrich_claim_groups_sync_ins() RETURNS trigger AS $fn$
DECLARE
	gids bigint[];
	g bigint;
BEGIN
	BEGIN
		
		SELECT ARRAY(SELECT DISTINCT gg FROM (
			SELECT COALESCE(series_id, id) AS gg FROM new_rows
			UNION
			SELECT COALESCE(e.series_id, e.id) FROM emby_items e
			WHERE e.parent_id IN (SELECT id FROM new_rows)
		) s ORDER BY gg) INTO gids;
		IF gids IS NOT NULL THEN
			FOREACH g IN ARRAY gids LOOP
				PERFORM pg_advisory_xact_lock(hashtextextended('enrich_claim_group:' || g::text, 0));
				DELETE FROM enrich_claim_groups WHERE gid = g;
				INSERT INTO enrich_claim_groups 
		SELECT COALESCE(m.series_id, m.id), COALESCE(m.library_id, 0),
		       v.queue, v.skip_episode, v.ban_hold,
		       COUNT(*) FILTER (WHERE m.always_due),
		       MAX(m.enrich_priority) FILTER (WHERE m.always_due),
		       MAX(m.date_added) FILTER (WHERE m.always_due),
		       COALESCE(BOOL_OR(m.is_gate) FILTER (WHERE m.always_due), false),
		       COUNT(*) FILTER (WHERE NOT m.always_due),
		       MAX(m.enrich_priority) FILTER (WHERE NOT m.always_due),
		       MAX(m.date_added) FILTER (WHERE NOT m.always_due),
		       COALESCE(BOOL_OR(m.is_gate) FILTER (WHERE NOT m.always_due), false),
		       MIN(m.enrich_next_retry_at) FILTER (WHERE NOT m.always_due),
		       MAX(m.enrich_next_retry_at) FILTER (WHERE NOT m.always_due)
		FROM (
			SELECT emby_items.*,
			       (enrich_next_retry_at IS NULL OR repair_requested_at IS NOT NULL) AS always_due,
			       item_type IN ('series','season') AS is_gate,
			       ((tmdb_id IS NULL OR trim(tmdb_id, E' \t\n\r\f\v')='') AND (imdb_id IS NULL OR trim(imdb_id, E' \t\n\r\f\v')='') AND (external_ids IS NULL OR NOT (((external_ids LIKE '%"tmdb": "%' OR external_ids LIKE '%"tmdb":"%') AND NOT (external_ids LIKE '%"tmdb": ""%' OR external_ids LIKE '%"tmdb":""%')) OR ((external_ids LIKE '%"imdb": "%' OR external_ids LIKE '%"imdb":"%') AND NOT (external_ids LIKE '%"imdb": ""%' OR external_ids LIKE '%"imdb":""%')) OR ((external_ids LIKE '%"douban": "%' OR external_ids LIKE '%"douban":"%') AND NOT (external_ids LIKE '%"douban": ""%' OR external_ids LIKE '%"douban":""%')) OR ((external_ids LIKE '%"bangumi": "%' OR external_ids LIKE '%"bangumi":"%') AND NOT (external_ids LIKE '%"bangumi": ""%' OR external_ids LIKE '%"bangumi":""%')) OR ((external_ids LIKE '%"anilist": "%' OR external_ids LIKE '%"anilist":"%') AND NOT (external_ids LIKE '%"anilist": ""%' OR external_ids LIKE '%"anilist":""%')) OR ((external_ids LIKE '%"tvmaze": "%' OR external_ids LIKE '%"tvmaze":"%') AND NOT (external_ids LIKE '%"tvmaze": ""%' OR external_ids LIKE '%"tvmaze":""%')) OR ((external_ids LIKE '%"tvdb": "%' OR external_ids LIKE '%"tvdb":"%') AND NOT (external_ids LIKE '%"tvdb": ""%' OR external_ids LIKE '%"tvdb":""%'))))) AS is_identify
			FROM emby_items
			WHERE (series_id = g OR (series_id IS NULL AND id = g))
			  AND enrich_status='pending'
			  AND metadata_locked IS NOT TRUE
			  AND is_announced IS NOT TRUE
			  AND merged_into_id IS NULL
			  AND (item_type<>'episode' OR (
	NOT EXISTS (SELECT 1 FROM emby_items s WHERE s.id=emby_items.series_id
		AND s.deleted_at IS NULL AND s.merged_into_id IS NULL
		AND s.enrich_status IN ('pending','enriching'))
	AND NOT EXISTS (SELECT 1 FROM emby_items p WHERE p.id=emby_items.parent_id
		AND p.item_type='season'
		AND p.deleted_at IS NULL AND p.merged_into_id IS NULL
		AND p.enrich_status IN ('pending','enriching'))))
		) m
		CROSS JOIN (VALUES ('',false,false),('',false,true),('',true,false),('',true,true),('identify',false,false),('identify',false,true),('identify',true,false),('identify',true,true),('fill',false,false),('fill',false,true),('fill',true,false),('fill',true,true)) AS v(queue, skip_episode, ban_hold)
		WHERE (v.queue='fill' OR m.manual_unbound IS NOT TRUE)
		  AND (NOT v.skip_episode OR m.item_type<>'episode')
		  AND (NOT v.ban_hold OR m.enrich_priority<>-20)
		  AND (v.queue='' OR (v.queue='identify') = m.is_identify)
		GROUP BY COALESCE(m.series_id, m.id), COALESCE(m.library_id, 0),
		         v.queue, v.skip_episode, v.ban_hold;
			END LOOP;
		END IF;
	EXCEPTION WHEN OTHERS THEN
		RAISE WARNING 'enrich claim groups sync failed: %', SQLERRM;
	END;
	RETURN NULL;
END;
$fn$ LANGUAGE plpgsql;
CREATE OR REPLACE FUNCTION enrich_claim_groups_sync_upd() RETURNS trigger AS $fn$
DECLARE
	gids bigint[];
	g bigint;
BEGIN
	BEGIN
		
		WITH changed AS (
			SELECT n.id, COALESCE(n.series_id, n.id) AS gg
			FROM new_rows n LEFT JOIN old_rows o ON o.id = n.id
			WHERE o.id IS NULL OR (o.enrich_status, o. metadata_locked, o. is_announced, o. manual_unbound, o. 		merged_into_id, o. deleted_at, o. item_type, o. series_id, o. parent_id, o. 		library_id, o. tmdb_id, o. imdb_id, o. external_ids, o. enrich_priority, o. 		enrich_next_retry_at, o. repair_requested_at, o. date_added) IS DISTINCT FROM (n.enrich_status, n. metadata_locked, n. is_announced, n. manual_unbound, n. 		merged_into_id, n. deleted_at, n. item_type, n. series_id, n. parent_id, n. 		library_id, n. tmdb_id, n. imdb_id, n. external_ids, n. enrich_priority, n. 		enrich_next_retry_at, n. repair_requested_at, n. date_added)
			UNION
			SELECT o.id, COALESCE(o.series_id, o.id)
			FROM old_rows o LEFT JOIN new_rows n ON n.id = o.id
			WHERE n.id IS NULL OR (o.enrich_status, o. metadata_locked, o. is_announced, o. manual_unbound, o. 		merged_into_id, o. deleted_at, o. item_type, o. series_id, o. parent_id, o. 		library_id, o. tmdb_id, o. imdb_id, o. external_ids, o. enrich_priority, o. 		enrich_next_retry_at, o. repair_requested_at, o. date_added) IS DISTINCT FROM (n.enrich_status, n. metadata_locked, n. is_announced, n. manual_unbound, n. 		merged_into_id, n. deleted_at, n. item_type, n. series_id, n. parent_id, n. 		library_id, n. tmdb_id, n. imdb_id, n. external_ids, n. enrich_priority, n. 		enrich_next_retry_at, n. repair_requested_at, n. date_added)
		)
		SELECT ARRAY(SELECT DISTINCT gg FROM (
			SELECT gg FROM changed
			UNION
			SELECT COALESCE(e.series_id, e.id) FROM emby_items e
			WHERE e.parent_id IN (SELECT id FROM changed)
		) s ORDER BY gg) INTO gids;
		IF gids IS NOT NULL THEN
			FOREACH g IN ARRAY gids LOOP
				PERFORM pg_advisory_xact_lock(hashtextextended('enrich_claim_group:' || g::text, 0));
				DELETE FROM enrich_claim_groups WHERE gid = g;
				INSERT INTO enrich_claim_groups 
		SELECT COALESCE(m.series_id, m.id), COALESCE(m.library_id, 0),
		       v.queue, v.skip_episode, v.ban_hold,
		       COUNT(*) FILTER (WHERE m.always_due),
		       MAX(m.enrich_priority) FILTER (WHERE m.always_due),
		       MAX(m.date_added) FILTER (WHERE m.always_due),
		       COALESCE(BOOL_OR(m.is_gate) FILTER (WHERE m.always_due), false),
		       COUNT(*) FILTER (WHERE NOT m.always_due),
		       MAX(m.enrich_priority) FILTER (WHERE NOT m.always_due),
		       MAX(m.date_added) FILTER (WHERE NOT m.always_due),
		       COALESCE(BOOL_OR(m.is_gate) FILTER (WHERE NOT m.always_due), false),
		       MIN(m.enrich_next_retry_at) FILTER (WHERE NOT m.always_due),
		       MAX(m.enrich_next_retry_at) FILTER (WHERE NOT m.always_due)
		FROM (
			SELECT emby_items.*,
			       (enrich_next_retry_at IS NULL OR repair_requested_at IS NOT NULL) AS always_due,
			       item_type IN ('series','season') AS is_gate,
			       ((tmdb_id IS NULL OR trim(tmdb_id, E' \t\n\r\f\v')='') AND (imdb_id IS NULL OR trim(imdb_id, E' \t\n\r\f\v')='') AND (external_ids IS NULL OR NOT (((external_ids LIKE '%"tmdb": "%' OR external_ids LIKE '%"tmdb":"%') AND NOT (external_ids LIKE '%"tmdb": ""%' OR external_ids LIKE '%"tmdb":""%')) OR ((external_ids LIKE '%"imdb": "%' OR external_ids LIKE '%"imdb":"%') AND NOT (external_ids LIKE '%"imdb": ""%' OR external_ids LIKE '%"imdb":""%')) OR ((external_ids LIKE '%"douban": "%' OR external_ids LIKE '%"douban":"%') AND NOT (external_ids LIKE '%"douban": ""%' OR external_ids LIKE '%"douban":""%')) OR ((external_ids LIKE '%"bangumi": "%' OR external_ids LIKE '%"bangumi":"%') AND NOT (external_ids LIKE '%"bangumi": ""%' OR external_ids LIKE '%"bangumi":""%')) OR ((external_ids LIKE '%"anilist": "%' OR external_ids LIKE '%"anilist":"%') AND NOT (external_ids LIKE '%"anilist": ""%' OR external_ids LIKE '%"anilist":""%')) OR ((external_ids LIKE '%"tvmaze": "%' OR external_ids LIKE '%"tvmaze":"%') AND NOT (external_ids LIKE '%"tvmaze": ""%' OR external_ids LIKE '%"tvmaze":""%')) OR ((external_ids LIKE '%"tvdb": "%' OR external_ids LIKE '%"tvdb":"%') AND NOT (external_ids LIKE '%"tvdb": ""%' OR external_ids LIKE '%"tvdb":""%'))))) AS is_identify
			FROM emby_items
			WHERE (series_id = g OR (series_id IS NULL AND id = g))
			  AND enrich_status='pending'
			  AND metadata_locked IS NOT TRUE
			  AND is_announced IS NOT TRUE
			  AND merged_into_id IS NULL
			  AND (item_type<>'episode' OR (
	NOT EXISTS (SELECT 1 FROM emby_items s WHERE s.id=emby_items.series_id
		AND s.deleted_at IS NULL AND s.merged_into_id IS NULL
		AND s.enrich_status IN ('pending','enriching'))
	AND NOT EXISTS (SELECT 1 FROM emby_items p WHERE p.id=emby_items.parent_id
		AND p.item_type='season'
		AND p.deleted_at IS NULL AND p.merged_into_id IS NULL
		AND p.enrich_status IN ('pending','enriching'))))
		) m
		CROSS JOIN (VALUES ('',false,false),('',false,true),('',true,false),('',true,true),('identify',false,false),('identify',false,true),('identify',true,false),('identify',true,true),('fill',false,false),('fill',false,true),('fill',true,false),('fill',true,true)) AS v(queue, skip_episode, ban_hold)
		WHERE (v.queue='fill' OR m.manual_unbound IS NOT TRUE)
		  AND (NOT v.skip_episode OR m.item_type<>'episode')
		  AND (NOT v.ban_hold OR m.enrich_priority<>-20)
		  AND (v.queue='' OR (v.queue='identify') = m.is_identify)
		GROUP BY COALESCE(m.series_id, m.id), COALESCE(m.library_id, 0),
		         v.queue, v.skip_episode, v.ban_hold;
			END LOOP;
		END IF;
	EXCEPTION WHEN OTHERS THEN
		RAISE WARNING 'enrich claim groups sync failed: %', SQLERRM;
	END;
	RETURN NULL;
END;
$fn$ LANGUAGE plpgsql;
CREATE OR REPLACE FUNCTION enrich_claim_groups_sync_del() RETURNS trigger AS $fn$
DECLARE
	gids bigint[];
	g bigint;
BEGIN
	BEGIN
		
		SELECT ARRAY(SELECT DISTINCT gg FROM (
			SELECT COALESCE(series_id, id) AS gg FROM old_rows
			UNION
			SELECT COALESCE(e.series_id, e.id) FROM emby_items e
			WHERE e.parent_id IN (SELECT id FROM old_rows)
		) s ORDER BY gg) INTO gids;
		IF gids IS NOT NULL THEN
			FOREACH g IN ARRAY gids LOOP
				PERFORM pg_advisory_xact_lock(hashtextextended('enrich_claim_group:' || g::text, 0));
				DELETE FROM enrich_claim_groups WHERE gid = g;
				INSERT INTO enrich_claim_groups 
		SELECT COALESCE(m.series_id, m.id), COALESCE(m.library_id, 0),
		       v.queue, v.skip_episode, v.ban_hold,
		       COUNT(*) FILTER (WHERE m.always_due),
		       MAX(m.enrich_priority) FILTER (WHERE m.always_due),
		       MAX(m.date_added) FILTER (WHERE m.always_due),
		       COALESCE(BOOL_OR(m.is_gate) FILTER (WHERE m.always_due), false),
		       COUNT(*) FILTER (WHERE NOT m.always_due),
		       MAX(m.enrich_priority) FILTER (WHERE NOT m.always_due),
		       MAX(m.date_added) FILTER (WHERE NOT m.always_due),
		       COALESCE(BOOL_OR(m.is_gate) FILTER (WHERE NOT m.always_due), false),
		       MIN(m.enrich_next_retry_at) FILTER (WHERE NOT m.always_due),
		       MAX(m.enrich_next_retry_at) FILTER (WHERE NOT m.always_due)
		FROM (
			SELECT emby_items.*,
			       (enrich_next_retry_at IS NULL OR repair_requested_at IS NOT NULL) AS always_due,
			       item_type IN ('series','season') AS is_gate,
			       ((tmdb_id IS NULL OR trim(tmdb_id, E' \t\n\r\f\v')='') AND (imdb_id IS NULL OR trim(imdb_id, E' \t\n\r\f\v')='') AND (external_ids IS NULL OR NOT (((external_ids LIKE '%"tmdb": "%' OR external_ids LIKE '%"tmdb":"%') AND NOT (external_ids LIKE '%"tmdb": ""%' OR external_ids LIKE '%"tmdb":""%')) OR ((external_ids LIKE '%"imdb": "%' OR external_ids LIKE '%"imdb":"%') AND NOT (external_ids LIKE '%"imdb": ""%' OR external_ids LIKE '%"imdb":""%')) OR ((external_ids LIKE '%"douban": "%' OR external_ids LIKE '%"douban":"%') AND NOT (external_ids LIKE '%"douban": ""%' OR external_ids LIKE '%"douban":""%')) OR ((external_ids LIKE '%"bangumi": "%' OR external_ids LIKE '%"bangumi":"%') AND NOT (external_ids LIKE '%"bangumi": ""%' OR external_ids LIKE '%"bangumi":""%')) OR ((external_ids LIKE '%"anilist": "%' OR external_ids LIKE '%"anilist":"%') AND NOT (external_ids LIKE '%"anilist": ""%' OR external_ids LIKE '%"anilist":""%')) OR ((external_ids LIKE '%"tvmaze": "%' OR external_ids LIKE '%"tvmaze":"%') AND NOT (external_ids LIKE '%"tvmaze": ""%' OR external_ids LIKE '%"tvmaze":""%')) OR ((external_ids LIKE '%"tvdb": "%' OR external_ids LIKE '%"tvdb":"%') AND NOT (external_ids LIKE '%"tvdb": ""%' OR external_ids LIKE '%"tvdb":""%'))))) AS is_identify
			FROM emby_items
			WHERE (series_id = g OR (series_id IS NULL AND id = g))
			  AND enrich_status='pending'
			  AND metadata_locked IS NOT TRUE
			  AND is_announced IS NOT TRUE
			  AND merged_into_id IS NULL
			  AND (item_type<>'episode' OR (
	NOT EXISTS (SELECT 1 FROM emby_items s WHERE s.id=emby_items.series_id
		AND s.deleted_at IS NULL AND s.merged_into_id IS NULL
		AND s.enrich_status IN ('pending','enriching'))
	AND NOT EXISTS (SELECT 1 FROM emby_items p WHERE p.id=emby_items.parent_id
		AND p.item_type='season'
		AND p.deleted_at IS NULL AND p.merged_into_id IS NULL
		AND p.enrich_status IN ('pending','enriching'))))
		) m
		CROSS JOIN (VALUES ('',false,false),('',false,true),('',true,false),('',true,true),('identify',false,false),('identify',false,true),('identify',true,false),('identify',true,true),('fill',false,false),('fill',false,true),('fill',true,false),('fill',true,true)) AS v(queue, skip_episode, ban_hold)
		WHERE (v.queue='fill' OR m.manual_unbound IS NOT TRUE)
		  AND (NOT v.skip_episode OR m.item_type<>'episode')
		  AND (NOT v.ban_hold OR m.enrich_priority<>-20)
		  AND (v.queue='' OR (v.queue='identify') = m.is_identify)
		GROUP BY COALESCE(m.series_id, m.id), COALESCE(m.library_id, 0),
		         v.queue, v.skip_episode, v.ban_hold;
			END LOOP;
		END IF;
	EXCEPTION WHEN OTHERS THEN
		RAISE WARNING 'enrich claim groups sync failed: %', SQLERRM;
	END;
	RETURN NULL;
END;
$fn$ LANGUAGE plpgsql;
CREATE OR REPLACE FUNCTION enrich_claim_groups_rebuild() RETURNS void AS $fn$
BEGIN
	DELETE FROM enrich_claim_groups;
	INSERT INTO enrich_claim_groups 
		SELECT COALESCE(m.series_id, m.id), COALESCE(m.library_id, 0),
		       v.queue, v.skip_episode, v.ban_hold,
		       COUNT(*) FILTER (WHERE m.always_due),
		       MAX(m.enrich_priority) FILTER (WHERE m.always_due),
		       MAX(m.date_added) FILTER (WHERE m.always_due),
		       COALESCE(BOOL_OR(m.is_gate) FILTER (WHERE m.always_due), false),
		       COUNT(*) FILTER (WHERE NOT m.always_due),
		       MAX(m.enrich_priority) FILTER (WHERE NOT m.always_due),
		       MAX(m.date_added) FILTER (WHERE NOT m.always_due),
		       COALESCE(BOOL_OR(m.is_gate) FILTER (WHERE NOT m.always_due), false),
		       MIN(m.enrich_next_retry_at) FILTER (WHERE NOT m.always_due),
		       MAX(m.enrich_next_retry_at) FILTER (WHERE NOT m.always_due)
		FROM (
			SELECT emby_items.*,
			       (enrich_next_retry_at IS NULL OR repair_requested_at IS NOT NULL) AS always_due,
			       item_type IN ('series','season') AS is_gate,
			       ((tmdb_id IS NULL OR trim(tmdb_id, E' \t\n\r\f\v')='') AND (imdb_id IS NULL OR trim(imdb_id, E' \t\n\r\f\v')='') AND (external_ids IS NULL OR NOT (((external_ids LIKE '%"tmdb": "%' OR external_ids LIKE '%"tmdb":"%') AND NOT (external_ids LIKE '%"tmdb": ""%' OR external_ids LIKE '%"tmdb":""%')) OR ((external_ids LIKE '%"imdb": "%' OR external_ids LIKE '%"imdb":"%') AND NOT (external_ids LIKE '%"imdb": ""%' OR external_ids LIKE '%"imdb":""%')) OR ((external_ids LIKE '%"douban": "%' OR external_ids LIKE '%"douban":"%') AND NOT (external_ids LIKE '%"douban": ""%' OR external_ids LIKE '%"douban":""%')) OR ((external_ids LIKE '%"bangumi": "%' OR external_ids LIKE '%"bangumi":"%') AND NOT (external_ids LIKE '%"bangumi": ""%' OR external_ids LIKE '%"bangumi":""%')) OR ((external_ids LIKE '%"anilist": "%' OR external_ids LIKE '%"anilist":"%') AND NOT (external_ids LIKE '%"anilist": ""%' OR external_ids LIKE '%"anilist":""%')) OR ((external_ids LIKE '%"tvmaze": "%' OR external_ids LIKE '%"tvmaze":"%') AND NOT (external_ids LIKE '%"tvmaze": ""%' OR external_ids LIKE '%"tvmaze":""%')) OR ((external_ids LIKE '%"tvdb": "%' OR external_ids LIKE '%"tvdb":"%') AND NOT (external_ids LIKE '%"tvdb": ""%' OR external_ids LIKE '%"tvdb":""%'))))) AS is_identify
			FROM emby_items
			WHERE TRUE
			  AND enrich_status='pending'
			  AND metadata_locked IS NOT TRUE
			  AND is_announced IS NOT TRUE
			  AND merged_into_id IS NULL
			  AND (item_type<>'episode' OR (
	NOT EXISTS (SELECT 1 FROM emby_items s WHERE s.id=emby_items.series_id
		AND s.deleted_at IS NULL AND s.merged_into_id IS NULL
		AND s.enrich_status IN ('pending','enriching'))
	AND NOT EXISTS (SELECT 1 FROM emby_items p WHERE p.id=emby_items.parent_id
		AND p.item_type='season'
		AND p.deleted_at IS NULL AND p.merged_into_id IS NULL
		AND p.enrich_status IN ('pending','enriching'))))
		) m
		CROSS JOIN (VALUES ('',false,false),('',false,true),('',true,false),('',true,true),('identify',false,false),('identify',false,true),('identify',true,false),('identify',true,true),('fill',false,false),('fill',false,true),('fill',true,false),('fill',true,true)) AS v(queue, skip_episode, ban_hold)
		WHERE (v.queue='fill' OR m.manual_unbound IS NOT TRUE)
		  AND (NOT v.skip_episode OR m.item_type<>'episode')
		  AND (NOT v.ban_hold OR m.enrich_priority<>-20)
		  AND (v.queue='' OR (v.queue='identify') = m.is_identify)
		GROUP BY COALESCE(m.series_id, m.id), COALESCE(m.library_id, 0),
		         v.queue, v.skip_episode, v.ban_hold;
END;
$fn$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_enrich_claim_groups_ins ON emby_items;
DROP TRIGGER IF EXISTS trg_enrich_claim_groups_upd ON emby_items;
DROP TRIGGER IF EXISTS trg_enrich_claim_groups_del ON emby_items;
CREATE TRIGGER trg_enrich_claim_groups_ins
	AFTER INSERT ON emby_items
	REFERENCING NEW TABLE AS new_rows
	FOR EACH STATEMENT EXECUTE FUNCTION enrich_claim_groups_sync_ins();
CREATE TRIGGER trg_enrich_claim_groups_upd
	AFTER UPDATE ON emby_items
	REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
	FOR EACH STATEMENT EXECUTE FUNCTION enrich_claim_groups_sync_upd();
CREATE TRIGGER trg_enrich_claim_groups_del
	AFTER DELETE ON emby_items
	REFERENCING OLD TABLE AS old_rows
	FOR EACH STATEMENT EXECUTE FUNCTION enrich_claim_groups_sync_del();
SELECT enrich_claim_groups_rebuild();
