package scan

// L-053 回归：真 Postgres 复现 2026-12-03 03:00 波的 guid 撞键。
//
// 根因（生产取证 14/14，见 goal-45 台账 L-053）：合并后重复剧集行
// 令 root 系列下无季、子行下有季是常态；processEpisode 把 series
// 解析到 merged root 后，ensureSeasonRow 在 root 下查不到季行，
// 于是 INSERT 季行——其 guid 在子行下早已存在，必撞 23505。
// 旧守卫（INSERT 撞键后在同一事务里 LoadItemByGUID 重查）在真库
// 跑不通：Postgres 里语句一撞错整个事务即死，重查必报
// "current transaction is aborted"，批处理照样中止（#65 的 fake
// tx 不模拟事务中止，所以当时测不出）。
//
// 本测试用真 Postgres（本机 postgres:16，DSN 见 L053_PG_DSN）
// 按 03:00 波形态复现：串行来源、预存行、root 下无季/子行下有季
// （含软删季行）、大批量改名更新。先红（未修复撞 23505 且中止
// 枚举），再绿（修复后复用既有季行、整批提交）。
// 无本地真库时 Skip（CI 无本地 PG，不阻塞全量）。

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// l053pgPool 连本地真 Postgres；连不上就 Skip。
func l053pgPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("L053_PG_DSN")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@127.0.0.1:5432/aetrix_l053?sslmode=disable"
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Skipf("建 PG 连接池失败（无本地真库）: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		t.Skipf("无本地真 Postgres（L053_PG_DSN=%s）: %v", dsn, err)
	}
	return pool
}

// l053resetSchema 重建 emby_items（生产 pg_dump 结构，见 testdata）。
func l053resetSchema(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS emby_items CASCADE`); err != nil {
		t.Fatalf("DROP emby_items 失败: %v", err)
	}
	ddl, err := os.ReadFile("testdata/l053_emby_items_schema.sql")
	if err != nil {
		t.Fatalf("读 testdata schema 失败: %v", err)
	}
	if _, err := pool.Exec(ctx, string(ddl)); err != nil {
		t.Fatalf("建 emby_items 失败: %v", err)
	}
}

// l053seedItem 用 Store.InsertItem 插一行（走与扫描相同的默认值）。
func l053seedItem(t *testing.T, pool *pgxpool.Pool, it *Item) *Item {
	t.Helper()
	st := &Store{Pool: pool}
	ctx := context.Background()
	if _, err := st.InsertItem(ctx, pool, it); err != nil {
		t.Fatalf("seed InsertItem(%s %s) 失败: %v", it.ItemType, it.GUID, err)
	}
	row, err := st.LoadItemByID(ctx, pool, it.ID)
	if err != nil || row == nil {
		t.Fatalf("seed 后回查 id=%d 失败: %v", it.ID, err)
	}
	return row
}

// l053context 构造最小 ScanContext（只走 emitBatch 写路径）。
func l053context(pool *pgxpool.Pool, libID int64) *ScanContext {
	return NewScanContext(context.Background(), &Store{Pool: pool}, pool,
		&Library{ID: libID}, &Snapshot{LibraryID: libID}, NewScanStats(), Config{}, nil)
}

func TestL053SeasonInsertCollisionRealPG(t *testing.T) {
	pool := l053pgPool(t)
	defer pool.Close()
	ctx := context.Background()
	st := &Store{Pool: pool}
	done := strPtr("done")

	t.Run("renamed=false/root下无季", func(t *testing.T) {
		l053resetSchema(t, pool)
		mount1 := int64(1)
		seriesDir := "mount://1/MoviePilot/剧集/动漫/欢迎来到实力至上主义的教室 (2017)"
		epPath := seriesDir + "/Season 2/欢迎来到实力至上主义的教室 - S02E03 - 第 3 集 - 1080p WEB-DL x264 AAC - ADWeb.mkv"
		seriesGUID := ItemGUID(seriesDir)
		seasonGUID := ItemGUID(seriesGUID + ":S02")
		epGUID := ItemGUID(epPath)
		// 自检：推导出的 guid 必须与生产实测一致（取证表 culprit 1）。
		if seriesGUID != "03e98af868015c38e67e303073733093" {
			t.Fatalf("SeriesGUID 推导与生产不符: %s", seriesGUID)
		}
		if seasonGUID != "f26877708da7240bcdc033bd30ab278d" {
			t.Fatalf("SeasonGUID 推导与生产不符: %s", seasonGUID)
		}
		if epGUID != "15bc8ff41f0d6456bd2600305d8034fd" {
			t.Fatalf("episode GUID 推导与生产不符: %s", epGUID)
		}

		// root 系列（名与子行不同：生产实测 "欢迎来到实力至上主义教室"）。
		root := l053seedItem(t, pool, &Item{
			GUID: "b9468ff41f411a56f1f1ac3d4a3f66c0", LibraryID: 1, ItemType: "series",
			Name: "欢迎来到实力至上主义教室", ProductionYear: intPtr(2017),
			ProbeStatus: done, EnrichStatus: strPtr(EnrichPending),
		})
		// 子行：guid 即 SeriesGUID，已合并进 root。
		child := l053seedItem(t, pool, &Item{
			GUID: seriesGUID, LibraryID: 1, ItemType: "series",
			Name: "欢迎来到实力至上主义的教室", ProductionYear: intPtr(2017),
			MergedIntoID: &root.ID, ProbeStatus: done, EnrichStatus: strPtr(EnrichPending),
		})
		// 季行：guid 即 SeasonGUID，挂在子行下（root 下无此季）。
		season := l053seedItem(t, pool, &Item{
			GUID: seasonGUID, LibraryID: 1, ItemType: "season", Name: "第 2 季",
			ParentID: &child.ID, SeriesID: &child.ID, SeasonNumber: intPtr(2),
			ProbeStatus: done, EnrichStatus: strPtr(EnrichPending),
		})
		ep := l053seedItem(t, pool, &Item{
			GUID: epGUID, LibraryID: 1, ItemType: "episode", Name: "第 3 集",
			FilePath: &epPath, SeriesID: &root.ID, ParentID: &season.ID,
			SeasonNumber: intPtr(2), EpisodeNumber: intPtr(3),
			DriveFileID: strPtr("1oAkZGcKxSo6DBVhrUPput0_xtdZJsmAF"),
			ProbeStatus: done, EnrichStatus: done,
		})
		before, err := st.LoadItemByID(ctx, pool, ep.ID)
		if err != nil {
			t.Fatalf("回查剧集行失败: %v", err)
		}
		beforeMod := *before.DateModified

		sc := l053context(pool, 1)
		p := &Pending{
			SF: &ScanFile{Path: epPath, Name: "欢迎来到实力至上主义的教室 - S02E03 - 第 3 集 - 1080p WEB-DL x264 AAC - ADWeb.mkv",
				DirRel:  "/MoviePilot/剧集/动漫/欢迎来到实力至上主义的教室 (2017)/Season 2",
				MountID: &mount1, Size: 1234567, DriveFileID: "1oAkZGcKxSo6DBVhrUPput0_xtdZJsmAF"},
			GUID: epGUID,
			Parsed: Parsed{Name: "欢迎来到实力至上主义的教室",
				Season: intPtr(2), Episode: intPtr(3), Year: intPtr(2017)},
			ItemType: "episode", Item: ep,
			SeriesGUID: seriesGUID, SeasonGUID: seasonGUID,
			SeriesName: "欢迎来到实力至上主义的教室",
		}
		if err := sc.emitBatch([]*Pending{p}); err != nil {
			t.Fatalf("emitBatch 应成功（季行复用、整批提交），实得错误: %v", err)
		}
		// 同 guid 季行仍只有 1 行（未重复插入），剧集行已写回提交。
		var nSeason, nSeries int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM emby_items WHERE guid=$1`, seasonGUID).Scan(&nSeason); err != nil {
			t.Fatalf("数季行失败: %v", err)
		}
		if nSeason != 1 {
			t.Errorf("SeasonGUID 行数 = %d，应为 1（复用、未重复插入）", nSeason)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM emby_items WHERE guid=$1`, seriesGUID).Scan(&nSeries); err != nil {
			t.Fatalf("数剧集行失败: %v", err)
		}
		if nSeries != 1 {
			t.Errorf("SeriesGUID 行数 = %d，应为 1", nSeries)
		}
		after, err := st.LoadItemByID(ctx, pool, ep.ID)
		if err != nil {
			t.Fatalf("回查剧集行失败: %v", err)
		}
		if after.DateModified == nil || !after.DateModified.After(beforeMod) {
			t.Errorf("剧集行 date_modified 未推进（批处理未提交写回）")
		}
		if after.SeriesID == nil || *after.SeriesID != root.ID {
			t.Errorf("剧集行 series_id = %v，应为 root %d", after.SeriesID, root.ID)
		}
		if after.ParentID == nil || *after.ParentID != season.ID {
			t.Errorf("剧集行 parent_id = %v，应为复用的季行 %d", after.ParentID, season.ID)
		}
		if got := sc.Stats.Get("guid_collision_reused"); got < 1 {
			t.Errorf("guid_collision_reused = %d，应 >= 1（季行 INSERT 撞键后复用）", got)
		}
	})

	t.Run("renamed=true/软删季行复用", func(t *testing.T) {
		l053resetSchema(t, pool)
		mount1 := int64(1)
		seriesDir := "mount://1/nastool/剧集/国产剧/欢乐颂 (2016)"
		newPath := seriesDir + "/Season 5/欢乐颂 - S05E02 - 第2集 - 2160p WEB-DL.mkv"
		oldPath := "mount://2/gs/nastool/剧集/国产剧/欢乐颂 (2016)/Season 5/欢乐颂 - S05E02 - 第2集 - 2160p WEB-DL.mkv"
		seriesGUID := ItemGUID(seriesDir)
		seasonGUID := ItemGUID(seriesGUID + ":S05")
		newGUID := ItemGUID(newPath)
		oldGUID := ItemGUID(oldPath)
		// 自检：推导出的 guid 必须与生产实测一致（取证表 culprit 5/7）。
		if newGUID != "7219409517034c3cdb31fb832e2f443d" {
			t.Fatalf("新 guid 推导与生产不符: %s", newGUID)
		}
		if oldGUID != "d2ff128ae885236e01b0d6a2c86060ea" {
			t.Fatalf("旧 guid 推导与生产不符: %s", oldGUID)
		}

		root := l053seedItem(t, pool, &Item{
			GUID: "2b82bf3ab996c0760af67d991c690de2", LibraryID: 2, ItemType: "series",
			Name: "欢乐颂 (2016)", ProductionYear: intPtr(2016),
			ProbeStatus: done, EnrichStatus: strPtr(EnrichPending),
		})
		child := l053seedItem(t, pool, &Item{
			GUID: seriesGUID, LibraryID: 2, ItemType: "series",
			Name: "欢乐颂", ProductionYear: intPtr(2016),
			MergedIntoID: &root.ID, ProbeStatus: done, EnrichStatus: strPtr(EnrichPending),
		})
		// 季行：guid 即 SeasonGUID，挂在子行下、已软删（生产实测 385880）。
		now := time.Now()
		seasonDel := l053seedItem(t, pool, &Item{
			GUID: seasonGUID, LibraryID: 2, ItemType: "season", Name: "第 5 季",
			ParentID: &child.ID, SeriesID: &child.ID, SeasonNumber: intPtr(5),
			DeletedAt: &now, ProbeStatus: done, EnrichStatus: strPtr(EnrichPending),
		})
		// 旧剧集行（mount://2 副本，改名识别已挂到新路径 pending 上）。
		ep := l053seedItem(t, pool, &Item{
			GUID: oldGUID, LibraryID: 2, ItemType: "episode", Name: "第 2 集",
			FilePath: &oldPath, SeriesID: &root.ID, ParentID: &seasonDel.ID,
			SeasonNumber: intPtr(5), EpisodeNumber: intPtr(2),
			DriveFileID: strPtr("1VaCsieJ4gDt4hpcuY2zmAAhzfQ3pByYL"),
			ProbeStatus: done, EnrichStatus: done,
		})

		sc := l053context(pool, 2)
		p := &Pending{
			SF: &ScanFile{Path: newPath, Name: "欢乐颂 - S05E02 - 第2集 - 2160p WEB-DL.mkv",
				DirRel:  "/nastool/剧集/国产剧/欢乐颂 (2016)/Season 5",
				MountID: &mount1, Size: 2345678, DriveFileID: "1VaCsieJ4gDt4hpcuY2zmAAhzfQ3pByYL"},
			GUID:     newGUID,
			Parsed:   Parsed{Name: "欢乐颂", Season: intPtr(5), Episode: intPtr(2), Year: intPtr(2016)},
			ItemType: "episode", Item: ep, Renamed: true,
			SeriesGUID: seriesGUID, SeasonGUID: seasonGUID, SeriesName: "欢乐颂",
		}
		if err := sc.emitBatch([]*Pending{p}); err != nil {
			t.Fatalf("emitBatch 应成功（软删季行复用 + 改名写回），实得错误: %v", err)
		}
		after, err := st.LoadItemByID(ctx, pool, ep.ID)
		if err != nil {
			t.Fatalf("回查剧集行失败: %v", err)
		}
		if after.GUID != newGUID {
			t.Errorf("改名后 guid = %s，应为新 guid %s", after.GUID, newGUID)
		}
		var nSeason int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM emby_items WHERE guid=$1`, seasonGUID).Scan(&nSeason); err != nil {
			t.Fatalf("数季行失败: %v", err)
		}
		if nSeason != 1 {
			t.Errorf("SeasonGUID 行数 = %d，应为 1（复用软删季行、未重复插入）", nSeason)
		}
		if after.ParentID == nil || *after.ParentID != seasonDel.ID {
			t.Errorf("剧集行 parent_id = %v，应为复用的软删季行 %d", after.ParentID, seasonDel.ID)
		}
		if got := sc.Stats.Get("renamed_updated"); got < 1 {
			t.Errorf("renamed_updated = %d，应 >= 1", got)
		}
	})
}

// TestL053SavepointRecoverySemantics 机制验证：Postgres 里裸 23505
// 会中止整个事务（后续语句报 current transaction is aborted），
// 而 SAVEPOINT + ROLLBACK TO 能复活事务——修复所依赖的语义。
// （#65 的 fake tx 不模拟这一层，所以当时测不出守卫失效。）
func TestL053SavepointRecoverySemantics(t *testing.T) {
	pool := l053pgPool(t)
	defer pool.Close()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DROP TABLE IF EXISTS l053_mech`); err != nil {
		t.Fatalf("DROP l053_mech 失败: %v", err)
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE l053_mech (id integer GENERATED ALWAYS AS IDENTITY PRIMARY KEY, guid varchar(32) NOT NULL, UNIQUE (guid))`); err != nil {
		t.Fatalf("建 l053_mech 失败: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO l053_mech (guid) VALUES ('holder-guid-l053')`); err != nil {
		t.Fatalf("seed holder 失败: %v", err)
	}

	// 裸 23505：事务死，后续 SELECT 亦败。
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin 失败: %v", err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO l053_mech (guid) VALUES ('holder-guid-l053')`)
	if err == nil || !strings.Contains(err.Error(), "23505") {
		_ = tx.Rollback(ctx)
		t.Fatalf("裸 INSERT 应撞 23505，实得: %v", err)
	}
	var one int
	err = tx.QueryRow(ctx, `SELECT 1`).Scan(&one)
	_ = tx.Rollback(ctx)
	if err == nil || !strings.Contains(err.Error(), "current transaction is aborted") {
		t.Fatalf("撞错后事务内再查应报 aborted，实得: %v", err)
	}

	// 保存点：23505 后 ROLLBACK TO，事务复活、重查命中持有者。
	tx2, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin 失败: %v", err)
	}
	defer tx2.Rollback(ctx)
	if _, err := tx2.Exec(ctx, `SAVEPOINT sp_l053_mech`); err != nil {
		t.Fatalf("SAVEPOINT 失败: %v", err)
	}
	_, err = tx2.Exec(ctx, `INSERT INTO l053_mech (guid) VALUES ('holder-guid-l053')`)
	if err == nil || !strings.Contains(err.Error(), "23505") {
		t.Fatalf("保存点内 INSERT 应撞 23505，实得: %v", err)
	}
	if _, err := tx2.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_l053_mech`); err != nil {
		t.Fatalf("ROLLBACK TO 失败: %v", err)
	}
	var holderID int
	if err := tx2.QueryRow(ctx, `SELECT id FROM l053_mech WHERE guid=$1`, "holder-guid-l053").Scan(&holderID); err != nil {
		t.Fatalf("回滚到保存点后重查应命中持有者，实得: %v", err)
	}
	if holderID == 0 {
		t.Fatalf("持有者 id 不应为 0")
	}
	if err := tx2.Commit(ctx); err != nil {
		t.Fatalf("复活后的事务应能提交: %v", err)
	}
}
