package proto

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 本文件是 DV-40 的补移植：transfer_variant 的收回分享两钩子
// （revoke_user_copy_sharing / mark_share_revoke_pending），
// 由 drive_oauth._apply_refresh_failure 在凭据死亡时调用。
// 口径：只收 anyone-reader 权限，文件与变体行不动；成功行置
// share_revoked_at 并清 share_revoke_pending_at；全程不抛
// 异常，失败只记 stats。

const driveFilesURL = "https://www.googleapis.com/drive/v3/files"

type shareRevokeStats struct {
	Total        int
	Revoked      int
	AlreadyClean int
	Gone         int
	Errors       int
}

type userCopyRow struct {
	ID                   int64
	VariantFileID        *string
	ShareRevokedAt       *time.Time
	ShareRevokePendingAt *time.Time
}

// userCopyRows 对齐 _user_copy_rows：作用域硬边界
// owner_scope='user' + owner_ref=str(user_id) +
// variant_drive_id LIKE 'userdrive:%'，id 升序。
func (s *Server) userCopyRows(ctx context.Context, userID int64, rowIDs []int64) ([]userCopyRow, error) {
	q := `SELECT id, variant_file_id, share_revoked_at,
		share_revoke_pending_at FROM emby_transfer_variants
		WHERE owner_scope='user' AND owner_ref=$1
		  AND variant_drive_id LIKE 'userdrive:%'`
	args := []any{strconv.FormatInt(userID, 10)}
	if rowIDs != nil {
		q += ` AND id = ANY($2)`
		args = append(args, rowIDs)
	}
	q += ` ORDER BY id`
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []userCopyRow{}
	for rows.Next() {
		var r userCopyRow
		if err := rows.Scan(&r.ID, &r.VariantFileID, &r.ShareRevokedAt,
			&r.ShareRevokePendingAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// storedDriveToken 对齐 _stored_drive_token：只读已存未过期
// 令牌（留 60 秒余量），绝不刷新。
func (s *Server) storedDriveToken(ctx context.Context, b *byosBinding) string {
	_, tok, err := s.driveCredentialOf(ctx, b)
	if err != nil || tok == nil {
		return ""
	}
	if tok.AccessToken != "" && tok.ExpiresAt > time.Now().Unix()+60 {
		return tok.AccessToken
	}
	return ""
}

// driveShareRequest 是 remove_anyone_reader 的请求口（状态码 +
// 响应体；网络异常回 error）。
type driveShareRequest func(ctx context.Context, method, url string) (int, []byte, error)

func driveHTTPRequest(ctx context.Context, method, url, token string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, body, nil
}

// rawTokenShareClient 对齐 _RawTokenClient：裸令牌、无刷新。
type rawTokenShareClient struct{ token string }

func (c *rawTokenShareClient) request(ctx context.Context, method, url string) (int, []byte, error) {
	return driveHTTPRequest(ctx, method, url, c.token)
}

// userDriveShareClient 对齐 UserDriveApiClient 的请求口：固定
// 绑定令牌，401 时 force refresh 重取一次重试。
type userDriveShareClient struct {
	s     *Server
	b     *byosBinding
	token string
}

func (c *userDriveShareClient) request(ctx context.Context, method, url string) (int, []byte, error) {
	if c.token == "" {
		tok, err := c.s.getBindingDriveAccessTokenForce(ctx, c.b, false)
		if err != nil || tok == "" {
			return 0, nil, fmt.Errorf("用户 Drive 凭据不可用")
		}
		c.token = tok
	}
	status, body, err := driveHTTPRequest(ctx, method, url, c.token)
	if err == nil && status == 401 {
		tok, ferr := c.s.getBindingDriveAccessTokenForce(ctx, c.b, true)
		if ferr != nil || tok == "" {
			return 0, nil, fmt.Errorf("用户 Drive 凭据不可用")
		}
		c.token = tok
		status, body, err = driveHTTPRequest(ctx, method, url, c.token)
	}
	return status, body, err
}

type driveShareClient interface {
	request(ctx context.Context, method, url string) (int, []byte, error)
}

// removeAnyoneReader 对齐 DriveApiClient.remove_anyone_reader：
// 只删 type=="anyone" 的权限行；回 revoked / already_clean /
// gone；其余失败抛 error（调用方换下一个客户端或记 error）。
func removeAnyoneReader(ctx context.Context, client driveShareClient, fid string) (string, error) {
	status, body, err := client.request(ctx, http.MethodGet,
		driveFilesURL+"/"+fid+"/permissions?supportsAllDrives=true")
	if err != nil {
		return "", err
	}
	if status == 404 {
		return "gone", nil
	}
	if status != 200 {
		return "", fmt.Errorf("列文件权限失败：%d", status)
	}
	var parsed struct {
		Permissions []struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", err
	}
	anyoneIDs := []string{}
	for _, p := range parsed.Permissions {
		if p.Type == "anyone" && p.ID != "" {
			anyoneIDs = append(anyoneIDs, p.ID)
		}
	}
	if len(anyoneIDs) == 0 {
		return "already_clean", nil
	}
	for _, permID := range anyoneIDs {
		status, _, err := client.request(ctx, http.MethodDelete,
			driveFilesURL+"/"+fid+"/permissions/"+permID+
				"?supportsAllDrives=true")
		if err != nil {
			return "", err
		}
		if status != 200 && status != 204 && status != 404 {
			return "", fmt.Errorf("删 anyone 权限失败：%d", status)
		}
	}
	return "revoked", nil
}

// revokeUserCopySharing 对齐 revoke_user_copy_sharing：不提交
// （调用方口径为 pool 直写，与本仓其余 S7 写点一致）、永不
// 抛异常。
func (s *Server) revokeUserCopySharing(ctx context.Context, userID int64, binding *byosBinding, rowIDs []int64, allowRefresh bool) (stats shareRevokeStats) {
	defer func() { _ = recover() }()
	rows, err := s.userCopyRows(ctx, userID, rowIDs)
	if err != nil {
		s.log.Error("收回副本分享查行失败", "user", userID, "err", err)
		stats.Errors = 1
		return stats
	}
	stats.Total = len(rows)
	if len(rows) == 0 {
		return stats
	}
	var clients []driveShareClient
	func() {
		defer func() { _ = recover() }()
		if binding != nil {
			if allowRefresh {
				clients = []driveShareClient{&userDriveShareClient{s: s, b: binding}}
			} else if token := s.storedDriveToken(ctx, binding); token != "" {
				clients = []driveShareClient{&rawTokenShareClient{token: token}}
			}
		} else if allowRefresh {
			bindings, err := s.activeDriveBindings(ctx, userID)
			if err != nil {
				clients = nil
				return
			}
			for _, b := range bindings {
				bb := b
				clients = append(clients, &userDriveShareClient{s: s, b: &bb})
			}
		}
	}()
	if len(clients) == 0 {
		s.log.Error("收回副本分享无可用令牌（整批跳过）", "user", userID, "rows", len(rows))
		stats.Errors = len(rows)
		return stats
	}
	now := time.Now()
	for _, row := range rows {
		fid := ""
		if row.VariantFileID != nil {
			fid = strings.TrimSpace(*row.VariantFileID)
		}
		if fid == "" || strings.ContainsAny(fid, " /") {
			stats.Errors++
			continue
		}
		// 收回动作发起前先删缓存（与 Python 同口径）。
		s.copyPublicCacheDrop(ctx, userID, fid)
		outcome := ""
		for _, client := range clients {
			o, err := removeAnyoneReader(ctx, client, fid)
			if err == nil {
				outcome = o
				break
			}
			s.log.Warn("收回副本分享失败", "user", userID, "fid", fid, "err", err)
		}
		switch outcome {
		case "revoked":
			stats.Revoked++
		case "already_clean":
			stats.AlreadyClean++
		case "gone":
			stats.Gone++
		default:
			stats.Errors++
			continue
		}
		_, _ = s.pool.Exec(ctx, `UPDATE emby_transfer_variants
			SET share_revoked_at=$2, share_revoke_pending_at=NULL
			WHERE id=$1`, row.ID, now)
	}
	return stats
}

func (s *Server) activeDriveBindings(ctx context.Context, userID int64) ([]byosBinding, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, user_id, COALESCE(provider,''),
		COALESCE(status,''), credential_id, COALESCE(oauth_client,'')
		FROM user_storage_bindings
		WHERE user_id=$1 AND provider='drive' AND status='active'
		ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []byosBinding{}
	for rows.Next() {
		var b byosBinding
		if err := rows.Scan(&b.ID, &b.UserID, &b.Provider, &b.Status,
			&b.CredentialID, &b.OAuthClient); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// markShareRevokePending 对齐 mark_share_revoke_pending：未
// 收回且未登记的行置 pending=now；不抛异常，返回登记行数。
func (s *Server) markShareRevokePending(ctx context.Context, userID int64) (count int) {
	defer func() { _ = recover() }()
	rows, err := s.userCopyRows(ctx, userID, nil)
	if err != nil {
		s.log.Error("待收回登记失败", "user", userID, "err", err)
		return 0
	}
	now := time.Now()
	for _, row := range rows {
		if row.ShareRevokedAt == nil && row.ShareRevokePendingAt == nil {
			if _, err := s.pool.Exec(ctx, `UPDATE emby_transfer_variants
				SET share_revoke_pending_at=$2 WHERE id=$1`,
				row.ID, now); err != nil {
				s.log.Error("待收回登记失败", "user", userID, "err", err)
				return count
			}
			count++
		}
	}
	return count
}

// pendingShareRevokeRowIDs 对齐 pending_share_revoke_row_ids。
func (s *Server) pendingShareRevokeRowIDs(ctx context.Context, userID int64) []int64 {
	rows, err := s.userCopyRows(ctx, userID, nil)
	if err != nil {
		s.log.Error("待收回查行失败", "user", userID, "err", err)
		return []int64{}
	}
	out := []int64{}
	for _, row := range rows {
		if row.ShareRevokePendingAt != nil {
			out = append(out, row.ID)
		}
	}
	return out
}
