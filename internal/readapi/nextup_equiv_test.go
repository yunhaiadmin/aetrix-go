package readapi

// NextUp 主分支对拍（工程攻坚批 6a，真库，MB_TEST_DATABASE_URL 门控）：
// 主分支改单查询下推前后，返回的集序与 TotalRecordCount 必须逐项一致。
// 场景一次钉住：
//   - 按每剧最近播放时间倒序；无 last_played_at 的剧排最后；
//     时间相同按 series_id 升序（旧实现 stable sort 口径）；
//   - dismissal 恰为下一集的剧整条剔除；
//   - 看完门：下一集已开看未看完的剧整条剔除、不顺延；
//   - 全集看完的剧不出现；未碰过的剧不出现；
//   - 下一集挑选跳过 hidden / merged / announced 集，跨季按
//     (season, episode, id) 序；
//   - 分页：limit/start 切片、TotalRecordCount 为过滤后总数。
// 用户定版语义（2026-12-09/10）：只有看完才推下一集、显示海报卡，
// 本对拍只钉集序与计数，DTO 形状由既有测试覆盖。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// nextUpEquivSeed 在 gate 测试的甲/乙两剧之外再铺六剧并写播放数据：
//   - 甲剧 100：E1 看完 → E2，最近播放 2026-12-08
//   - 乙剧 200：未碰 → 不出现
//   - 丙剧 300：E1 看完 → E2，最近播放 2026-12-10（最新，排第一）
//   - 丁剧 400：E1 看完、下一集 E2，dismissal 指向 E2 → 剔除
//   - 戊剧 500：E1 看完、E2 看一半 → 看完门剔除
//   - 己剧 600：全集看完 → 不出现
//   - 庚剧 700：E1 看完，S1E2 hidden、S1E3 merged、S1E4 announced，
//     下一集应为 S2E1（705）；最近播放与甲剧同刻（并列按 series_id 升序）
//   - 辛剧 800：E1 看完 → E2，last_played_at 为 NULL → 排最后
//
// 期望全序：[g-c-e2, g-a-e2, g-g-s2e1, g-h-e2]，total=4。
func nextUpEquivSeed(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	stmts := []string{
		`INSERT INTO emby_items (id, guid, library_id, item_type, name, sort_name, series_id, season_number, episode_number, file_path, has_identity, is_announced, is_hidden, merged_into_id, tmdb_id) VALUES
			(300,'g-series-c',10,'series','丙剧','丙剧',NULL,NULL,NULL,NULL,true,false,false,NULL,'300'),
			(301,'g-c-e1',10,'episode','第1集','丙剧',300,1,1,'/mnt/x/c1.mkv',true,false,false,NULL,NULL),
			(302,'g-c-e2',10,'episode','第2集','丙剧',300,1,2,'/mnt/x/c2.mkv',true,false,false,NULL,NULL),
			(400,'g-series-d',10,'series','丁剧','丁剧',NULL,NULL,NULL,NULL,true,false,false,NULL,'400'),
			(401,'g-d-e1',10,'episode','第1集','丁剧',400,1,1,'/mnt/x/d1.mkv',true,false,false,NULL,NULL),
			(402,'g-d-e2',10,'episode','第2集','丁剧',400,1,2,'/mnt/x/d2.mkv',true,false,false,NULL,NULL),
			(500,'g-series-e',10,'series','戊剧','戊剧',NULL,NULL,NULL,NULL,true,false,false,NULL,'500'),
			(501,'g-e-e1',10,'episode','第1集','戊剧',500,1,1,'/mnt/x/e1.mkv',true,false,false,NULL,NULL),
			(502,'g-e-e2',10,'episode','第2集','戊剧',500,1,2,'/mnt/x/e2.mkv',true,false,false,NULL,NULL),
			(503,'g-e-e3',10,'episode','第3集','戊剧',500,1,3,'/mnt/x/e3.mkv',true,false,false,NULL,NULL),
			(600,'g-series-f',10,'series','己剧','己剧',NULL,NULL,NULL,NULL,true,false,false,NULL,'600'),
			(601,'g-f-e1',10,'episode','第1集','己剧',600,1,1,'/mnt/x/f1.mkv',true,false,false,NULL,NULL),
			(602,'g-f-e2',10,'episode','第2集','己剧',600,1,2,'/mnt/x/f2.mkv',true,false,false,NULL,NULL),
			(700,'g-series-g',10,'series','庚剧','庚剧',NULL,NULL,NULL,NULL,true,false,false,NULL,'700'),
			(701,'g-g-e1',10,'episode','第1集','庚剧',700,1,1,'/mnt/x/g1.mkv',true,false,false,NULL,NULL),
			(702,'g-g-e2',10,'episode','第2集','庚剧',700,1,2,'/mnt/x/g2.mkv',true,false,true,NULL,NULL),
			(703,'g-g-e3',10,'episode','第3集','庚剧',700,1,3,'/mnt/x/g3.mkv',true,false,false,701,NULL),
			(704,'g-g-e4',10,'episode','第4集','庚剧',700,1,4,'/mnt/x/g4.mkv',true,true,false,NULL,NULL),
			(705,'g-g-s2e1',10,'episode','第1集','庚剧',700,2,1,'/mnt/x/g5.mkv',true,false,false,NULL,NULL),
			(800,'g-series-h',10,'series','辛剧','辛剧',NULL,NULL,NULL,NULL,true,false,false,NULL,'800'),
			(801,'g-h-e1',10,'episode','第1集','辛剧',800,1,1,'/mnt/x/h1.mkv',true,false,false,NULL,NULL),
			(802,'g-h-e2',10,'episode','第2集','辛剧',800,1,2,'/mnt/x/h2.mkv',true,false,false,NULL,NULL)`,
		// 播放数据：(id, item_id, position, play_count, played, last_played_at)
		`INSERT INTO emby_user_media_data (id, user_id, item_id, playback_position_ticks, play_count, played, last_played_at) VALUES
			(1, 1, 101, 0, 1, true,  '2026-12-08T20:00:00+08'),
			(2, 1, 301, 0, 1, true,  '2026-12-10T20:00:00+08'),
			(3, 1, 401, 0, 1, true,  '2026-12-09T20:00:00+08'),
			(4, 1, 501, 0, 1, true,  '2026-12-09T21:00:00+08'),
			(5, 1, 502, 100000000, 0, false, '2026-12-09T22:00:00+08'),
			(6, 1, 601, 0, 1, true,  '2026-12-07T20:00:00+08'),
			(7, 1, 602, 0, 1, true,  '2026-12-07T21:00:00+08'),
			(8, 1, 701, 0, 1, true,  '2026-12-08T20:00:00+08'),
			(9, 1, 801, 0, 1, true,  NULL)`,
		`INSERT INTO user_nextup_dismissals (user_id, series_id, dismissed_episode_guid)
		 VALUES (1, 400, 'g-d-e2')`,
	}
	for i, q := range stmts {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("equiv seed %d: %v", i, err)
		}
	}
}

func nextUpCallPaged(t *testing.T, s *Server, token string, limit, start int) nextUpResp {
	t.Helper()
	url := fmt.Sprintf("/emby/Shows/NextUp?Limit=%d&StartIndex=%d", limit, start)
	req := httptest.NewRequest("GET", url, nil)
	req.Header.Set("X-Emby-Token", token)
	rec := httptest.NewRecorder()
	s.handleNextUp(rec, req, nil)
	if rec.Code != 200 {
		t.Fatalf("NextUp paged = %d %s", rec.Code, rec.Body.String())
	}
	var out nextUpResp
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	return out
}

func TestNextUpMainBranchEquivalence(t *testing.T) {
	s, pool, token := nextUpGateSetup(t)
	nextUpEquivSeed(t, pool)

	out := nextUpCall(t, s, token, "")
	want := []string{"g-c-e2", "g-a-e2", "g-g-s2e1", "g-h-e2"}
	if out.TotalRecordCount != int64(len(want)) || !equalStrs(nextUpIDs(out), want) {
		t.Fatalf("全序：want total=%d ids=%v，got total=%d ids=%v",
			len(want), want, out.TotalRecordCount, nextUpIDs(out))
	}

	// 分页：第二页 2 条，total 仍为过滤后总数。
	page := nextUpCallPaged(t, s, token, 2, 2)
	if page.TotalRecordCount != 4 || !equalStrs(nextUpIDs(page), []string{"g-g-s2e1", "g-h-e2"}) {
		t.Fatalf("分页：want total=4 ids=[g-g-s2e1 g-h-e2]，got total=%d ids=%v",
			page.TotalRecordCount, nextUpIDs(page))
	}

	// 越界页：空 Items、total 不变。
	past := nextUpCallPaged(t, s, token, 2, 10)
	if past.TotalRecordCount != 4 || len(past.Items) != 0 {
		t.Fatalf("越界页：want total=4 ids=[]，got total=%d ids=%v",
			past.TotalRecordCount, nextUpIDs(past))
	}
}

// phase2 身份门开时：series 行无身份的剧整条剔除（旧实现按 series
// 行 identityClauseSQL 过滤候选剧，单查询 EXISTS 口径一致）。
func TestNextUpMainBranchPhase2IdentityGate(t *testing.T) {
	s, pool, token := nextUpGateSetup(t)
	nextUpEquivSeed(t, pool)
	s.gateShelf = true
	s.gatePhase2 = true
	if _, err := pool.Exec(context.Background(),
		`UPDATE emby_items SET has_identity = false WHERE id = 100`); err != nil {
		t.Fatalf("unbind series: %v", err)
	}
	out := nextUpCall(t, s, token, "")
	want := []string{"g-c-e2", "g-g-s2e1", "g-h-e2"}
	if out.TotalRecordCount != int64(len(want)) || !equalStrs(nextUpIDs(out), want) {
		t.Fatalf("phase2 门：want total=%d ids=%v，got total=%d ids=%v",
			len(want), want, out.TotalRecordCount, nextUpIDs(out))
	}
}
