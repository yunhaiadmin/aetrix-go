-- /Items/Counts 物化聚合（2026-12-11 工程攻坚批 6b）：
-- 旧口径每请求两次全表现算（生产实测约 297ms+159ms），
-- 改触发器增量维护 item_counts_agg / item_counts_groups。
-- 仓内无迁移运行器，表/函数/触发器由 biz Bootstrap 调
-- countsagg.Ensure 幂等建回（表新建时同事务锁表回填），
-- 本文件为存档、两处同步。绝不要直接对生产库执行：
-- 只随 PR 链部署。

CREATE TABLE IF NOT EXISTS item_counts_agg (
	library_key bigint NOT NULL,
	item_type text NOT NULL,
	is_deleted boolean NOT NULL,
	has_identity boolean NOT NULL,
	n bigint NOT NULL,
	PRIMARY KEY (library_key, item_type, is_deleted, has_identity)
);
CREATE TABLE IF NOT EXISTS item_counts_groups (
	library_id bigint NOT NULL,
	item_type text NOT NULL,
	src text NOT NULL,
	grp_key text NOT NULL,
	is_deleted boolean NOT NULL,
	has_identity boolean NOT NULL,
	n bigint NOT NULL,
	PRIMARY KEY (library_id, item_type, src, grp_key, is_deleted, has_identity)
);

CREATE OR REPLACE FUNCTION item_counts_sync_ins() RETURNS trigger AS $fn$
BEGIN
	BEGIN

	WITH d AS (SELECT COALESCE(r.library_id, -1) AS library_key,
		COALESCE(r.item_type, '') AS item_type,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, 1 AS n
	FROM new_rows r WHERE r.is_hidden = false),
	g AS (SELECT library_key, item_type, is_deleted, has_identity, SUM(n) AS dn
		FROM d GROUP BY 1, 2, 3, 4)
	INSERT INTO item_counts_agg (library_key, item_type, is_deleted, has_identity, n)
	SELECT library_key, item_type, is_deleted, has_identity, dn FROM g WHERE dn <> 0
	ON CONFLICT (library_key, item_type, is_deleted, has_identity)
	DO UPDATE SET n = item_counts_agg.n + EXCLUDED.n;
	WITH d AS (SELECT r.library_id, r.item_type, src, grp_key,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, 1 AS n
	FROM (
		SELECT r.*,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN 'tmdb' ELSE 'imdb' END AS src,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN TRIM(r.tmdb_id) ELSE TRIM(r.imdb_id) END AS grp_key
		FROM new_rows r
		WHERE r.is_hidden = false
		  AND r.item_type IN ('movie', 'series')
		  AND r.library_id IS NOT NULL
	) r WHERE grp_key IS NOT NULL AND grp_key <> ''),
	g AS (SELECT library_id, item_type, src, grp_key, is_deleted, has_identity, SUM(n) AS dn
		FROM d GROUP BY 1, 2, 3, 4, 5, 6),
	u AS (INSERT INTO item_counts_groups
		(library_id, item_type, src, grp_key, is_deleted, has_identity, n)
		SELECT library_id, item_type, src, grp_key, is_deleted, has_identity, dn
		FROM g WHERE dn <> 0
		ON CONFLICT (library_id, item_type, src, grp_key, is_deleted, has_identity)
		DO UPDATE SET n = item_counts_groups.n + EXCLUDED.n
		RETURNING library_id, item_type, src, grp_key, is_deleted, has_identity)
	DELETE FROM item_counts_groups t USING u
	WHERE t.library_id = u.library_id AND t.item_type = u.item_type
	  AND t.src = u.src AND t.grp_key = u.grp_key
	  AND t.is_deleted = u.is_deleted AND t.has_identity = u.has_identity
	  AND t.n <= 0;
	EXCEPTION WHEN OTHERS THEN
		RAISE WARNING 'item counts agg sync failed: %', SQLERRM;
	END;
	RETURN NULL;
END;
$fn$ LANGUAGE plpgsql;
CREATE OR REPLACE FUNCTION item_counts_sync_upd() RETURNS trigger AS $fn$
BEGIN
	BEGIN

	WITH d AS (SELECT COALESCE(r.library_id, -1) AS library_key,
		COALESCE(r.item_type, '') AS item_type,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, -1 AS n
	FROM (SELECT o.* FROM old_rows o LEFT JOIN new_rows n ON n.id = o.id
		WHERE n.id IS NULL OR (o.item_type IS DISTINCT FROM n.item_type OR o.library_id IS DISTINCT FROM n.library_id OR o.is_hidden IS DISTINCT FROM n.is_hidden OR o.deleted_at IS DISTINCT FROM n.deleted_at OR o.has_identity IS DISTINCT FROM n.has_identity OR o.tmdb_id IS DISTINCT FROM n.tmdb_id OR o.imdb_id IS DISTINCT FROM n.imdb_id)) r WHERE r.is_hidden = false UNION ALL SELECT COALESCE(r.library_id, -1) AS library_key,
		COALESCE(r.item_type, '') AS item_type,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, 1 AS n
	FROM (SELECT n.* FROM new_rows n LEFT JOIN old_rows o ON o.id = n.id
		WHERE o.id IS NULL OR (o.item_type IS DISTINCT FROM n.item_type OR o.library_id IS DISTINCT FROM n.library_id OR o.is_hidden IS DISTINCT FROM n.is_hidden OR o.deleted_at IS DISTINCT FROM n.deleted_at OR o.has_identity IS DISTINCT FROM n.has_identity OR o.tmdb_id IS DISTINCT FROM n.tmdb_id OR o.imdb_id IS DISTINCT FROM n.imdb_id)) r WHERE r.is_hidden = false),
	g AS (SELECT library_key, item_type, is_deleted, has_identity, SUM(n) AS dn
		FROM d GROUP BY 1, 2, 3, 4)
	INSERT INTO item_counts_agg (library_key, item_type, is_deleted, has_identity, n)
	SELECT library_key, item_type, is_deleted, has_identity, dn FROM g WHERE dn <> 0
	ON CONFLICT (library_key, item_type, is_deleted, has_identity)
	DO UPDATE SET n = item_counts_agg.n + EXCLUDED.n;
	WITH d AS (SELECT r.library_id, r.item_type, src, grp_key,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, -1 AS n
	FROM (
		SELECT r.*,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN 'tmdb' ELSE 'imdb' END AS src,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN TRIM(r.tmdb_id) ELSE TRIM(r.imdb_id) END AS grp_key
		FROM (SELECT o.* FROM old_rows o LEFT JOIN new_rows n ON n.id = o.id
		WHERE n.id IS NULL OR (o.item_type IS DISTINCT FROM n.item_type OR o.library_id IS DISTINCT FROM n.library_id OR o.is_hidden IS DISTINCT FROM n.is_hidden OR o.deleted_at IS DISTINCT FROM n.deleted_at OR o.has_identity IS DISTINCT FROM n.has_identity OR o.tmdb_id IS DISTINCT FROM n.tmdb_id OR o.imdb_id IS DISTINCT FROM n.imdb_id)) r
		WHERE r.is_hidden = false
		  AND r.item_type IN ('movie', 'series')
		  AND r.library_id IS NOT NULL
	) r WHERE grp_key IS NOT NULL AND grp_key <> '' UNION ALL SELECT r.library_id, r.item_type, src, grp_key,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, 1 AS n
	FROM (
		SELECT r.*,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN 'tmdb' ELSE 'imdb' END AS src,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN TRIM(r.tmdb_id) ELSE TRIM(r.imdb_id) END AS grp_key
		FROM (SELECT n.* FROM new_rows n LEFT JOIN old_rows o ON o.id = n.id
		WHERE o.id IS NULL OR (o.item_type IS DISTINCT FROM n.item_type OR o.library_id IS DISTINCT FROM n.library_id OR o.is_hidden IS DISTINCT FROM n.is_hidden OR o.deleted_at IS DISTINCT FROM n.deleted_at OR o.has_identity IS DISTINCT FROM n.has_identity OR o.tmdb_id IS DISTINCT FROM n.tmdb_id OR o.imdb_id IS DISTINCT FROM n.imdb_id)) r
		WHERE r.is_hidden = false
		  AND r.item_type IN ('movie', 'series')
		  AND r.library_id IS NOT NULL
	) r WHERE grp_key IS NOT NULL AND grp_key <> ''),
	g AS (SELECT library_id, item_type, src, grp_key, is_deleted, has_identity, SUM(n) AS dn
		FROM d GROUP BY 1, 2, 3, 4, 5, 6),
	u AS (INSERT INTO item_counts_groups
		(library_id, item_type, src, grp_key, is_deleted, has_identity, n)
		SELECT library_id, item_type, src, grp_key, is_deleted, has_identity, dn
		FROM g WHERE dn <> 0
		ON CONFLICT (library_id, item_type, src, grp_key, is_deleted, has_identity)
		DO UPDATE SET n = item_counts_groups.n + EXCLUDED.n
		RETURNING library_id, item_type, src, grp_key, is_deleted, has_identity)
	DELETE FROM item_counts_groups t USING u
	WHERE t.library_id = u.library_id AND t.item_type = u.item_type
	  AND t.src = u.src AND t.grp_key = u.grp_key
	  AND t.is_deleted = u.is_deleted AND t.has_identity = u.has_identity
	  AND t.n <= 0;
	EXCEPTION WHEN OTHERS THEN
		RAISE WARNING 'item counts agg sync failed: %', SQLERRM;
	END;
	RETURN NULL;
END;
$fn$ LANGUAGE plpgsql;
CREATE OR REPLACE FUNCTION item_counts_sync_del() RETURNS trigger AS $fn$
BEGIN
	BEGIN

	WITH d AS (SELECT COALESCE(r.library_id, -1) AS library_key,
		COALESCE(r.item_type, '') AS item_type,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, -1 AS n
	FROM old_rows r WHERE r.is_hidden = false),
	g AS (SELECT library_key, item_type, is_deleted, has_identity, SUM(n) AS dn
		FROM d GROUP BY 1, 2, 3, 4)
	INSERT INTO item_counts_agg (library_key, item_type, is_deleted, has_identity, n)
	SELECT library_key, item_type, is_deleted, has_identity, dn FROM g WHERE dn <> 0
	ON CONFLICT (library_key, item_type, is_deleted, has_identity)
	DO UPDATE SET n = item_counts_agg.n + EXCLUDED.n;
	WITH d AS (SELECT r.library_id, r.item_type, src, grp_key,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, -1 AS n
	FROM (
		SELECT r.*,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN 'tmdb' ELSE 'imdb' END AS src,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN TRIM(r.tmdb_id) ELSE TRIM(r.imdb_id) END AS grp_key
		FROM old_rows r
		WHERE r.is_hidden = false
		  AND r.item_type IN ('movie', 'series')
		  AND r.library_id IS NOT NULL
	) r WHERE grp_key IS NOT NULL AND grp_key <> ''),
	g AS (SELECT library_id, item_type, src, grp_key, is_deleted, has_identity, SUM(n) AS dn
		FROM d GROUP BY 1, 2, 3, 4, 5, 6),
	u AS (INSERT INTO item_counts_groups
		(library_id, item_type, src, grp_key, is_deleted, has_identity, n)
		SELECT library_id, item_type, src, grp_key, is_deleted, has_identity, dn
		FROM g WHERE dn <> 0
		ON CONFLICT (library_id, item_type, src, grp_key, is_deleted, has_identity)
		DO UPDATE SET n = item_counts_groups.n + EXCLUDED.n
		RETURNING library_id, item_type, src, grp_key, is_deleted, has_identity)
	DELETE FROM item_counts_groups t USING u
	WHERE t.library_id = u.library_id AND t.item_type = u.item_type
	  AND t.src = u.src AND t.grp_key = u.grp_key
	  AND t.is_deleted = u.is_deleted AND t.has_identity = u.has_identity
	  AND t.n <= 0;
	EXCEPTION WHEN OTHERS THEN
		RAISE WARNING 'item counts agg sync failed: %', SQLERRM;
	END;
	RETURN NULL;
END;
$fn$ LANGUAGE plpgsql;
CREATE OR REPLACE FUNCTION item_counts_rebuild() RETURNS void AS $fn$
BEGIN
	DELETE FROM item_counts_agg;
	DELETE FROM item_counts_groups;
	INSERT INTO item_counts_agg (library_key, item_type, is_deleted, has_identity, n)
	SELECT library_key, item_type, is_deleted, has_identity, COUNT(*)
	FROM (SELECT COALESCE(r.library_id, -1) AS library_key,
		COALESCE(r.item_type, '') AS item_type,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, 1 AS n
	FROM emby_items r WHERE r.is_hidden = false) s
	GROUP BY 1, 2, 3, 4;
	INSERT INTO item_counts_groups
		(library_id, item_type, src, grp_key, is_deleted, has_identity, n)
	SELECT library_id, item_type, src, grp_key, is_deleted, has_identity, COUNT(*)
	FROM (SELECT r.library_id, r.item_type, src, grp_key,
		r.deleted_at IS NOT NULL AS is_deleted,
		r.has_identity IS TRUE AS has_identity, 1 AS n
	FROM (
		SELECT r.*,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN 'tmdb' ELSE 'imdb' END AS src,
			CASE WHEN r.tmdb_id IS NOT NULL AND TRIM(r.tmdb_id) <> ''
				THEN TRIM(r.tmdb_id) ELSE TRIM(r.imdb_id) END AS grp_key
		FROM emby_items r
		WHERE r.is_hidden = false
		  AND r.item_type IN ('movie', 'series')
		  AND r.library_id IS NOT NULL
	) r WHERE grp_key IS NOT NULL AND grp_key <> '') s
	GROUP BY 1, 2, 3, 4, 5, 6;
END;
$fn$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_item_counts_ins ON emby_items;
DROP TRIGGER IF EXISTS trg_item_counts_upd ON emby_items;
DROP TRIGGER IF EXISTS trg_item_counts_del ON emby_items;
CREATE TRIGGER trg_item_counts_ins
	AFTER INSERT ON emby_items
	REFERENCING NEW TABLE AS new_rows
	FOR EACH STATEMENT EXECUTE FUNCTION item_counts_sync_ins();
CREATE TRIGGER trg_item_counts_upd
	AFTER UPDATE ON emby_items
	REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
	FOR EACH STATEMENT EXECUTE FUNCTION item_counts_sync_upd();
CREATE TRIGGER trg_item_counts_del
	AFTER DELETE ON emby_items
	REFERENCING OLD TABLE AS old_rows
	FOR EACH STATEMENT EXECUTE FUNCTION item_counts_sync_del();
