package biz

// 网页播放量测落库与门槛汇总单测（2026-12-31，包 A）：
//   - 纯函数：evaluatePlayerGate 门槛判定（样本不足/成功率/
//     首帧分位/首帧样本缺失）、parsePlayerAttemptFields 校验；
//   - 真库（MB_TEST_DATABASE_URL 门控，与 player_client_error_test
//     同 harness）：attempt 生命周期落库、终态先到先得、
//     legacy 诊断挂行不改状态、汇总计数与 gate/abandoned 剔除、
//     staff 门禁。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func f64p(v float64) *float64 { return &v }

func TestEvaluatePlayerGate(t *testing.T) {
	base := playerGateStats{
		Success: 100, Failure: 0, FirstFrameCount: 100,
		FirstFrameP50Ms: f64p(2000), FirstFrameP95Ms: f64p(6000),
	}
	cases := []struct {
		name    string
		mutate  func(*playerGateStats)
		wantOK  bool
		wantHas string // 期望出现在 reasons 里的原因（空 = 不查）
	}{
		{"all pass", func(s *playerGateStats) {}, true, ""},
		{"exactly 97 percent passes", func(s *playerGateStats) {
			s.Success, s.Failure, s.FirstFrameCount = 97, 3, 97
		}, true, ""},
		{"insufficient samples", func(s *playerGateStats) {
			s.Success, s.FirstFrameCount = 99, 99
		}, false, "insufficient_samples"},
		{"no samples at all", func(s *playerGateStats) {
			s.Success, s.FirstFrameCount = 0, 0
			s.FirstFrameP50Ms, s.FirstFrameP95Ms = nil, nil
		}, false, "insufficient_samples"},
		{"success rate below 97", func(s *playerGateStats) {
			s.Success, s.Failure, s.FirstFrameCount = 96, 4, 96
		}, false, "success_rate_below_threshold"},
		{"p50 above 4s", func(s *playerGateStats) {
			s.FirstFrameP50Ms = f64p(4001)
		}, false, "first_frame_p50_above_threshold"},
		{"p50 exactly 4s passes", func(s *playerGateStats) {
			s.FirstFrameP50Ms = f64p(4000)
		}, true, ""},
		{"p95 above 10s", func(s *playerGateStats) {
			s.FirstFrameP95Ms = f64p(10001)
		}, false, "first_frame_p95_above_threshold"},
		{"first frame samples missing", func(s *playerGateStats) {
			s.FirstFrameCount = 99 // 100 success 只有 99 个首帧样本
		}, false, "first_frame_samples_missing"},
		{"abandoned and gate do not dilute", func(s *playerGateStats) {
			s.Abandoned, s.GateBlocked, s.Incomplete = 500, 300, 50
		}, true, ""},
	}
	for _, tc := range cases {
		st := base
		tc.mutate(&st)
		eligible, rate, pass, reasons := evaluatePlayerGate(st)
		if pass != tc.wantOK {
			t.Errorf("%s: pass = %v, want %v (reasons=%v)", tc.name, pass, tc.wantOK, reasons)
		}
		if tc.wantHas != "" {
			found := false
			for _, r := range reasons {
				if r == tc.wantHas {
					found = true
				}
			}
			if !found {
				t.Errorf("%s: reasons = %v, want contains %q", tc.name, reasons, tc.wantHas)
			}
		}
		if tc.name == "all pass" && (eligible != 100 || rate == nil || *rate != 1) {
			t.Errorf("all pass: eligible=%d rate=%v", eligible, rate)
		}
		if tc.name == "no samples at all" && rate != nil {
			t.Errorf("no samples: rate = %v, want nil", *rate)
		}
	}
}

func TestParsePlayerAttemptFields(t *testing.T) {
	parse := func(body string, required bool) (playerAttemptInput, bool) {
		m, ok := playerErrParseBody([]byte(body))
		if !ok {
			t.Fatalf("body parse: %s", body)
		}
		return parsePlayerAttemptFields(m, required)
	}
	// 合法全字段
	in, ok := parse(`{"attemptId":"abc12345-XYZ_9","firstFrameMs":1234.6,"audioOk":true,"frameSource":"rvfc"}`, true)
	if !ok || in.AttemptID != "abc12345-XYZ_9" || in.FirstFrameMs == nil || *in.FirstFrameMs != 1235 ||
		in.AudioOK == nil || !*in.AudioOK || in.FrameSource != "rvfc" {
		t.Fatalf("valid fields: %+v ok=%v", in, ok)
	}
	// audioOk null = 未知，不报错
	in, ok = parse(`{"attemptId":"abc12345","audioOk":null}`, true)
	if !ok || in.AudioOK != nil {
		t.Fatalf("audioOk null: %+v ok=%v", in, ok)
	}
	// prewarmHit 三态：true/false 进对照，缺省/null = 未知
	in, ok = parse(`{"attemptId":"abc12345","prewarmHit":true}`, true)
	if !ok || in.PrewarmHit == nil || !*in.PrewarmHit {
		t.Fatalf("prewarmHit true: %+v ok=%v", in, ok)
	}
	in, ok = parse(`{"attemptId":"abc12345","prewarmHit":false}`, true)
	if !ok || in.PrewarmHit == nil || *in.PrewarmHit {
		t.Fatalf("prewarmHit false: %+v ok=%v", in, ok)
	}
	in, ok = parse(`{"attemptId":"abc12345","prewarmHit":null}`, true)
	if !ok || in.PrewarmHit != nil {
		t.Fatalf("prewarmHit null: %+v ok=%v", in, ok)
	}
	// firstFrameMs 夹值
	in, ok = parse(`{"attemptId":"abc12345","firstFrameMs":-5}`, true)
	if !ok || in.FirstFrameMs == nil || *in.FirstFrameMs != 0 {
		t.Fatalf("firstFrameMs clamp low: %+v ok=%v", in, ok)
	}
	bad := []struct {
		name     string
		body     string
		required bool
	}{
		{"missing attemptId required", `{}`, true},
		{"short attemptId", `{"attemptId":"abc"}`, true},
		{"attemptId bad chars", `{"attemptId":"abc 12345!"}`, true},
		{"attemptId bad chars legacy", `{"attemptId":"abc 12345!"}`, false},
		{"firstFrameMs string", `{"attemptId":"abc12345","firstFrameMs":"12"}`, true},
		{"audioOk string", `{"attemptId":"abc12345","audioOk":"yes"}`, true},
		{"prewarmHit string", `{"attemptId":"abc12345","prewarmHit":"yes"}`, true},
		{"frameSource not whitelisted", `{"attemptId":"abc12345","frameSource":"poster"}`, true},
	}
	for _, tc := range bad {
		if _, ok := parse(tc.body, tc.required); ok {
			t.Errorf("%s: ok = true, want false", tc.name)
		}
	}
	// legacy 无 attemptId 放行
	if in, ok := parse(`{}`, false); !ok || in.AttemptID != "" {
		t.Errorf("legacy empty: %+v ok=%v", in, ok)
	}
}

// playerGateTestServer 真库装配：复用 playerErrTestPool 的
// web_users，再把 user1 提 staff、清量测表。
func playerGateTestServer(t *testing.T) (*Server, context.Context) {
	t.Helper()
	pool := playerErrTestPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		UPDATE web_users SET is_staff = true WHERE id = 1;
		DROP TABLE IF EXISTS web_player_attempts;`); err != nil {
		t.Fatalf("setup gate: %v", err)
	}
	s, _ := playerErrTestServer(t, pool)
	return s, ctx
}

func postAttempt(t *testing.T, s *Server, uid int64, body string) int {
	t.Helper()
	rec := postPlayerClientError(t, s, body, http.Header{
		"Authorization": []string{"Bearer " + playerErrToken(uid)},
	})
	return rec.Code
}

func TestPlayerAttemptLifecycleAndSummary(t *testing.T) {
	s, ctx := playerGateTestServer(t)

	// attempt A：started（管线 unknown）→ legacy 回落诊断 → success
	if code := postAttempt(t, s, 2, `{"pipeline":"unknown","event":"attempt_started","attemptId":"attempt-a-0001","itemId":"42"}`); code != 204 {
		t.Fatalf("started status = %d", code)
	}
	if code := postAttempt(t, s, 2, `{"pipeline":"remux","event":"remux_fallback","attemptId":"attempt-a-0001","itemId":"42","reason":"remux 起播失败回落","elapsedMs":3000}`); code != 204 {
		t.Fatalf("legacy attach status = %d", code)
	}
	if code := postAttempt(t, s, 2, `{"pipeline":"softdecode","event":"success","attemptId":"attempt-a-0001","itemId":"42","mediaSourceId":"ms-1","elapsedMs":5200,"firstFrameMs":2100,"audioOk":true,"frameSource":"soft_first_video"}`); code != 204 {
		t.Fatalf("success status = %d", code)
	}
	// 终态先到先得：迟到的 failure / started 不许覆盖 success
	if code := postAttempt(t, s, 2, `{"pipeline":"softdecode","event":"failure","attemptId":"attempt-a-0001","reason":"迟到终态"}`); code != 204 {
		t.Fatalf("late failure status = %d", code)
	}
	if code := postAttempt(t, s, 2, `{"pipeline":"unknown","event":"attempt_started","attemptId":"attempt-a-0001","itemId":"42"}`); code != 204 {
		t.Fatalf("late started status = %d", code)
	}
	// attempt B：failure；C：abandoned；D：gate_blocked；E：只 started
	postAttempt(t, s, 2, `{"pipeline":"unknown","event":"attempt_started","attemptId":"attempt-b-0002","itemId":"43"}`)
	postAttempt(t, s, 2, `{"pipeline":"native","event":"failure","attemptId":"attempt-b-0002","itemId":"43","reason":"phase_error","elapsedMs":31000}`)
	postAttempt(t, s, 2, `{"pipeline":"unknown","event":"attempt_started","attemptId":"attempt-c-0003","itemId":"44"}`)
	postAttempt(t, s, 2, `{"pipeline":"unknown","event":"abandoned","attemptId":"attempt-c-0003","itemId":"44","reason":"unmounted"}`)
	postAttempt(t, s, 2, `{"pipeline":"unknown","event":"attempt_started","attemptId":"attempt-d-0004","itemId":"45"}`)
	postAttempt(t, s, 2, `{"pipeline":"unknown","event":"gate_blocked","attemptId":"attempt-d-0004","itemId":"45","reason":"http_403"}`)
	postAttempt(t, s, 2, `{"pipeline":"unknown","event":"attempt_started","attemptId":"attempt-e-0005","itemId":"46"}`)

	// 行级断言：A 的终态/管线/首帧/诊断挂行
	var status, pipeline, lastReason, frameSource string
	var firstFrame *int64
	var audioOK *bool
	err := s.pool.QueryRow(ctx, `
		SELECT status, pipeline, last_reason, frame_source, first_frame_ms, audio_ok
		FROM web_player_attempts WHERE user_id = 2 AND attempt_id = 'attempt-a-0001'`).
		Scan(&status, &pipeline, &lastReason, &frameSource, &firstFrame, &audioOK)
	if err != nil {
		t.Fatalf("read attempt A: %v", err)
	}
	if status != "success" || pipeline != "softdecode" || frameSource != "soft_first_video" ||
		firstFrame == nil || *firstFrame != 2100 || audioOK == nil || !*audioOK {
		t.Errorf("attempt A = status=%s pipeline=%s frame=%s ff=%v audio=%v",
			status, pipeline, frameSource, firstFrame, audioOK)
	}
	if !strings.Contains(lastReason, "迟到终态") && !strings.Contains(lastReason, "回落") {
		t.Errorf("attempt A last_reason = %q, want diagnostic attached", lastReason)
	}

	// 汇总：eligible = success+failure = 2，abandoned/gate/incomplete 单列
	summary, err := s.playerGateSummary(ctx)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	want := map[string]int64{
		"attempts_total": 5, "attempts_eligible": 2, "success": 1,
		"failure": 1, "abandoned": 1, "gate_blocked": 1, "incomplete": 1,
		"first_frame_samples": 1,
	}
	for k, v := range want {
		if got, _ := summary[k].(int64); got != v {
			t.Errorf("summary[%s] = %v, want %d", k, summary[k], v)
		}
	}
	if rate, _ := summary["success_rate"].(*float64); rate == nil || *rate != 0.5 {
		t.Errorf("success_rate = %v, want 0.5", summary["success_rate"])
	}
	if p50, _ := summary["first_frame_p50_ms"].(*float64); p50 == nil || *p50 != 2100 {
		t.Errorf("p50 = %v, want 2100", summary["first_frame_p50_ms"])
	}
	if summary["gate_pass"] != false {
		t.Errorf("gate_pass = %v, want false (样本不足)", summary["gate_pass"])
	}
	reasons, _ := summary["gate_reasons"].([]string)
	if len(reasons) == 0 || reasons[0] != "insufficient_samples" {
		t.Errorf("gate_reasons = %v, want insufficient_samples first", reasons)
	}
}

func TestPlayerGateSummaryStaffGateAndValidation(t *testing.T) {
	s, _ := playerGateTestServer(t)

	// 非 staff 查汇总 → 403；staff → 200 + gate_pass 字段
	rec := postPlayerClientError(t, s, `{"query":"web_player_gate"}`, http.Header{
		"Authorization": []string{"Bearer " + playerErrToken(2)},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-staff summary status = %d, want 403", rec.Code)
	}
	rec = postPlayerClientError(t, s, `{"query":"web_player_gate"}`, http.Header{
		"Authorization": []string{"Bearer " + playerErrToken(1)},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("staff summary status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("summary json: %v", err)
	}
	if out["gate_pass"] != false || out["attempts_eligible"] != float64(0) {
		t.Errorf("empty summary = gate_pass:%v eligible:%v, want false/0（样本不足=未过）",
			out["gate_pass"], out["attempts_eligible"])
	}
	if out["success_rate"] != nil {
		t.Errorf("empty success_rate = %v, want null", out["success_rate"])
	}

	// 量测事件缺 attemptId → 400；legacy 用 unknown 管线 → 400；
	// 量测事件用 unknown 管线 → 204
	if code := postAttempt(t, s, 2, `{"pipeline":"native","event":"success"}`); code != 400 {
		t.Errorf("success without attemptId status = %d, want 400", code)
	}
	if code := postAttempt(t, s, 2, `{"pipeline":"unknown","event":"media_error","reason":"x"}`); code != 400 {
		t.Errorf("legacy unknown pipeline status = %d, want 400", code)
	}
	if code := postAttempt(t, s, 2, fmt.Sprintf(
		`{"pipeline":"unknown","event":"attempt_started","attemptId":"attempt-f-0006"}`)); code != 204 {
		t.Errorf("attempt_started unknown pipeline status = %d, want 204", code)
	}
}
