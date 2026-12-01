package proto

// S5 决策级对拍·Go 侧导出（与 harness/s5_gate_export.py 同构）：
// 仅在 S5_GATEPROBE_OUT 给定时运行（需 DATABASE_URL/SECRET_KEY/
// REDIS_URL 指向对拍夹具），把逐格判定写成 JSON 供驱动深比。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
	"github.com/yunhaiadmin/aetrix-go/internal/playsign"
	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

func gateOutcomeOK(v any) map[string]any { return map[string]any{"ok": true, "value": v} }

func gateOutcomeErr(ge *gateError) map[string]any {
	if ge == nil {
		return gateOutcomeOK("ok")
	}
	return map[string]any{"ok": false, "status": ge.Status, "detail": ge.Detail}
}

func TestS5GateProbe(t *testing.T) {
	outPath := os.Getenv("S5_GATEPROBE_OUT")
	if outPath == "" {
		t.Skip("S5_GATEPROBE_OUT not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	s := New(pool, cfg)
	secret := []byte(os.Getenv("SECRET_KEY"))
	const guid = "s5-501"
	const fixedExp = 1893456000

	now := time.Now().Unix()
	expValid := now + 4500
	signFor := func(uid int64, exp int64) string {
		sign, _ := playsign.Issue(secret, uid, guid, exp-now, now)
		return sign
	}
	expExpired := now - 100
	signExpired := signFor(102, expExpired)
	signQuery := func(uid, exp int64, sign string) map[string]string {
		return map[string]string{"uid": strconv.FormatInt(uid, 10),
			"exp": strconv.FormatInt(exp, 10), "sign": sign}
	}

	out := map[string]any{
		"users": map[string]any{}, "transfer_raise": map[string]any{},
		"vectors": map[string]any{}, "play_user": map[string]any{},
	}
	users := []int64{101, 102, 103, 104, 105, 106, 107, 108, 109, 110,
		111, 112, 113, 114, 2}
	for _, uid := range users {
		row := s.userByID(ctx, uid)
		if row == nil {
			t.Fatalf("user %d missing", uid)
		}
		user := &readapi.User{ID: row.ID, IsActive: row.IsActive,
			IsStaff: row.IsStaff, ParentUserID: row.ParentUserID}
		cell := map[string]any{}
		cell["can_play"] = gateOutcomeOK(s.canPlay(ctx, user))
		cell["ensure1"] = gateOutcomeErr(s.ensurePlaybackAllowed(ctx, user))
		cell["gate2_none"] = gateOutcomeErr(
			s.ensureBindingPlaybackAllowedForItem(ctx, user, nil, guid))
		states := map[string]map[string]string{
			"none":       nil,
			"valid-self": signQuery(uid, expValid, signFor(uid, expValid)),
			"valid-102":  signQuery(102, expValid, signFor(102, expValid)),
			"forged":     signQuery(102, expValid, "00000000000000000000000000000000"),
			"expired":    signQuery(102, expExpired, signExpired),
			"baduid":     {"uid": "abc", "exp": strconv.FormatInt(expValid, 10), "sign": signFor(102, expValid)},
		}
		for name, q := range states {
			cell["gate2_"+name] = gateOutcomeErr(
				s.ensureBindingPlaybackAllowedForItem(ctx, user, q, guid))
		}
		out["users"].(map[string]any)[strconv.FormatInt(uid, 10)] = cell
	}

	for _, verdict := range []string{"proceed", "preparing", "failed",
		"error", "serve_115_copy"} {
		for _, d := range []struct {
			tag, text string
		}{{"nodetail", ""}, {"detail", "自定义说明"}} {
			out["transfer_raise"].(map[string]any)[verdict+"-"+d.tag] =
				gateOutcomeErr(raiseForTransferGate(verdict, d.text))
		}
	}

	fixedSign, _ := playsign.Issue(secret, 102, guid, fixedExp-(fixedExp-4500), fixedExp-4500)
	out["vectors"] = map[string]any{
		"fixed_sign": fixedSign,
		"verify_fixed": playsign.Verify(secret, "102", guid,
			strconv.Itoa(fixedExp), fixedSign, now),
		"verify_wrong_item": playsign.Verify(secret, "102", "s5-502",
			strconv.Itoa(fixedExp), fixedSign, now),
		"verify_forged": playsign.Verify(secret, "102", guid,
			strconv.Itoa(fixedExp), "ffffffffffffffffffffffffffffffff", now),
		"verify_expired": playsign.Verify(secret, "102", guid,
			strconv.FormatInt(expExpired, 10), signExpired, now),
	}

	pu := func(query map[string]string, token string) map[string]any {
		url := "/emby/Items/" + guid + "/PlaybackInfo"
		if len(query) > 0 {
			url += "?"
			first := true
			for k, v := range query {
				if !first {
					url += "&"
				}
				first = false
				url += fmt.Sprintf("%s=%s", k, v)
			}
		}
		r := httptest.NewRequest("GET", url, nil)
		if token != "" {
			r.Header.Set("X-Emby-Token", token)
		}
		u, status, detail := s.getPlayUser(ctx, r, guid)
		if u != nil {
			return gateOutcomeOK(u.ID)
		}
		return map[string]any{"ok": false, "status": status, "detail": detail}
	}
	out["play_user"] = map[string]any{
		"token-102": pu(nil, "proto-token-s5-102"),
		"token-none": pu(nil, ""),
		"sign-valid-notoken": pu(signQuery(102, expValid,
			signFor(102, expValid)), ""),
		"sign-forged": pu(signQuery(102, expValid,
			"00000000000000000000000000000000"), ""),
		"sign-expired": pu(signQuery(102, expExpired, signExpired), ""),
		"sign-uid-missing": pu(signQuery(99999, expValid,
			signFor(99999, expValid)), ""),
		"sign-hotlink-off-token": pu(nil, "proto-token-s5-102"),
	}

	data, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
