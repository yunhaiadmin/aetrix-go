package biz

import "context"

// searchgram.go — 搜索字元函数族（L-063）。
//
// 函数族唯一真源在本文件（searchGramFunctionDDLs），部署存档在
// deploy/migrations/20261205_l063_search_func_qualify.sql，两处 DDL
// 须一致（searchgram_test.go 校验）。
//
// 背景：aetrix_item_search_vec / aetrix_item_grams 体内曾调未限定的
// aetrix_item_grams / aetrix_grams_of。用户侧搜索正常（Go 会话
// search_path 含 public），但 autovacuum worker 的受限 search_path
// 下解析失败，emby_items 的自动 ANALYZE 自 2026-12-01 起连续失败
// （last_autoanalyze 停在 2026-12-01 23:23:58 UTC，
// n_mod_since_analyze 682,651），核心表统计信息陈旧。
//
// 修复：函数体内未限定调用改为 public 限定，函数头本身也写 public，
// 使 DDL 不依赖执行会话的 search_path。签名、返回值、其余函数体与
// 生产现状（pg_get_functiondef 回读）一致，只改两处调用限定；不改
// 索引、不改搜索查询。CREATE OR REPLACE 幂等，表达式索引
// idx_item_search_grams 不受影响、无需重建。
//
// 生效：biz 启动时 Bootstrap 调 ensureSearchGramFunctions 刷回仓库
// 版本（对齐 cedar database.py「每次启动 CREATE OR REPLACE 刷回」
// 口径）；失败只记日志不拦启动。readapi 服务是只读服务（不执行写
// SQL），故不在 readapi 侧做 ensure。

// searchGramFunctionDDLs 是搜索字元函数族的四条 DDL。顺序有依赖：
// aetrix_item_grams 调 aetrix_grams_of，aetrix_item_search_vec 调
// aetrix_item_grams，先建被调方。
var searchGramFunctionDDLs = []string{
	`CREATE OR REPLACE FUNCTION public.aetrix_grams_of(s text) RETURNS text
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
  run text;
  i int;
  grams text[] := '{}';
BEGIN
  IF s IS NULL THEN
    RETURN '';
  END IF;
  s := lower(s);
  FOR run IN SELECT m[1] FROM regexp_matches(s, '[[:alnum:]]+', 'g') AS m LOOP
    FOR i IN 1 .. char_length(run) LOOP
      grams := grams || substring(run, i, 1);
    END LOOP;
    FOR i IN 1 .. char_length(run) - 1 LOOP
      grams := grams || substring(run, i, 2);
    END LOOP;
  END LOOP;
  IF array_length(grams, 1) IS NULL THEN
    RETURN '';
  END IF;
  RETURN (SELECT string_agg(DISTINCT g, ' ') FROM unnest(grams) AS g);
END $$;`,
	`CREATE OR REPLACE FUNCTION public.aetrix_item_grams(
  p_name text, p_original_title text, p_sort_name text,
  p_aliases text, p_pinyin_full text, p_pinyin_initials text
) RETURNS text
LANGUAGE sql IMMUTABLE AS $$
  SELECT public.aetrix_grams_of(concat_ws(' ',
    coalesce(p_name, ''), coalesce(p_original_title, ''),
    coalesce(p_sort_name, ''), coalesce(p_aliases, ''),
    coalesce(p_pinyin_full, ''), coalesce(p_pinyin_initials, '')))
$$;`,
	`CREATE OR REPLACE FUNCTION public.aetrix_item_search_vec(
  p_name text, p_original_title text, p_sort_name text,
  p_aliases text, p_pinyin_full text, p_pinyin_initials text
) RETURNS tsvector
LANGUAGE sql IMMUTABLE AS $$
  SELECT to_tsvector('simple', public.aetrix_item_grams(
    p_name, p_original_title, p_sort_name,
    p_aliases, p_pinyin_full, p_pinyin_initials))
$$;`,
	`CREATE OR REPLACE FUNCTION public.aetrix_search_tsquery(variants text[])
RETURNS tsquery
LANGUAGE plpgsql IMMUTABLE AS $$
DECLARE
  v text;
  run text;
  i int;
  vq text;
  parts text[] := '{}';
  grams text[];
BEGIN
  IF variants IS NULL OR array_length(variants, 1) IS NULL THEN
    RETURN NULL;
  END IF;
  FOREACH v IN ARRAY variants LOOP
    v := lower(coalesce(v, ''));
    grams := '{}';
    FOR run IN SELECT m[1] FROM regexp_matches(v, '[[:alnum:]]+', 'g') AS m LOOP
      IF char_length(run) = 1 THEN
        grams := grams || run;
      ELSE
        FOR i IN 1 .. char_length(run) - 1 LOOP
          grams := grams || substring(run, i, 2);
        END LOOP;
      END IF;
    END LOOP;
    IF array_length(grams, 1) IS NULL THEN
      RETURN NULL;
    END IF;
    SELECT string_agg(g, ' & ') INTO vq
      FROM (SELECT DISTINCT g FROM unnest(grams) AS g) d;
    parts := parts || ('(' || vq || ')');
  END LOOP;
  RETURN to_tsquery('simple', array_to_string(parts, ' | '));
END $$;`,
}

// ensureSearchGramFunctions 幂等刷回搜索字元函数族（L-063：schema 限定
// 调用，autovacuum 受限 search_path 下可解析）。逐条执行，任一条失败
// 即返回错误；调用方只记日志不拦启动。
func (s *Server) ensureSearchGramFunctions(ctx context.Context) error {
	for _, ddl := range searchGramFunctionDDLs {
		if _, err := s.pool.Exec(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}
