package main

// 操作流解析与重放凭据（G9b 驱动自签扩展，设计稿 §4.2/§10 裁定）。
//
// G9a 捕获行格式：{method, path, body, content_type, user_id, ts}。
// 不落原始 Authorization：门户 access JWT 只有 120 分钟时效，存原文
// 会把重放节奏绑死在凭据时效上、且活凭据落盘是无谓风险面。改为
// 重放时按 user_id 现签：签名不新写第二套——直接用 internal/webauth
// 的 CreateAccessToken（门户/管理端签发同一实现，与 Python
// security.create_access_token 逐字对齐），声称 {sub, tv, username}
// 与真实门户令牌同形；tv 取**影子库** web_users.token_version
// 当前值（biz 校验口径即与影子库行比对，重放中途有改密类 op 改了
// tv 时逐 op 现查天然跟随）。
//
// 判定序：
//  1. op 自带 authorization（S7 夹具行，整头值含 "Bearer " 前缀）
//     → 原样使用，向后兼容；
//  2. user_id 非空 → 自签；影子库查无此人（播种后新注册等）→
//     无凭据重放并由调用方记一行 WARN，差异会经全表 diff 暴露，
//     不静默吞；
//  3. 都无（易支付 notify/return 等无站内凭据面）→ 不带头，
//     按 body 原文重放（影子库含同一商户 key，验签自洽）。

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// op 是一行操作流记录。UserID/Ts 为 G9b 新增（G9a 捕获侧已在写）：
// UserID 为 nil 表示无站内归属（回调查不到订单时留空）；Ts 是
// UTC ISO-8601 捕获时刻，仅作时序/水位依据，不参与重放判定。
type op struct {
	Method        string `json:"method"`
	Path          string `json:"path"`
	Body          string `json:"body"`
	Authorization string `json:"authorization"`
	ContentType   string `json:"content_type"`
	UserID        *int64 `json:"user_id"`
	Ts            string `json:"ts"`
}

// parseOps 读 JSONL 操作流（空行跳过，单行上限 1MiB，与原驱动
// 逐行口径一致）。
func parseOps(r io.Reader) ([]op, error) {
	ops := []op{}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var o op
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			return nil, fmt.Errorf("操作流解析失败: %w", err)
		}
		ops = append(ops, o)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("操作流读取失败: %w", err)
	}
	return ops, nil
}

// userInfo 是自签所需的影子库用户行子集。
type userInfo struct {
	Username     string
	TokenVersion int64
}

// userLookupFunc 按 user_id 查影子库用户行；ok=false 表示查无此人。
type userLookupFunc func(ctx context.Context, userID int64) (userInfo, bool, error)

// shadowUserLookup 用影子库连接池实现 userLookupFunc。
func shadowUserLookup(pool *pgxpool.Pool) userLookupFunc {
	return func(ctx context.Context, userID int64) (userInfo, bool, error) {
		var info userInfo
		err := pool.QueryRow(ctx,
			`SELECT username, coalesce(token_version, 0)
			   FROM web_users WHERE id = $1`, userID).
			Scan(&info.Username, &info.TokenVersion)
		if err == pgx.ErrNoRows {
			return userInfo{}, false, nil
		}
		if err != nil {
			return userInfo{}, false, err
		}
		return info, true, nil
	}
}

// authorizationFor 决定一条 op 重放时携带的 Authorization 头值
// （判定序见文件头）。missing=true 表示 user_id 非空但影子库查无
// 此人——此时返回空头无凭据重放，调用方须记 WARN。secret 只进
// 签名、不出现在任何返回值与日志里。
func authorizationFor(ctx context.Context, o op, secret []byte,
	lookup userLookupFunc, accessMinutes int) (header string, missing bool, err error) {
	if o.Authorization != "" {
		return o.Authorization, false, nil
	}
	if o.UserID == nil {
		return "", false, nil
	}
	info, ok, err := lookup(ctx, *o.UserID)
	if err != nil {
		return "", false, fmt.Errorf("自签查用户 %d 失败: %w", *o.UserID, err)
	}
	if !ok {
		return "", true, nil
	}
	token := webauth.CreateAccessToken(secret, *o.UserID,
		map[string]any{"username": info.Username},
		info.TokenVersion, "", accessMinutes)
	return "Bearer " + token, false, nil
}
