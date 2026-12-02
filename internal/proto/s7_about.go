package proto

// S7 · 用户盘配额探针（Drive about.get，fields=storageQuota）：
// 对齐 transfer_variant.DriveApiClient.about_storage。biz 额度
// 驾驶舱（quota_dashboard._user_disks_section）逐行调用——
// Python 侧构造 UserDriveApiClient(db, binding) 后调
// about_storage("myDrive:<user_id>")；myDrive 标记只用于触发
// personal 分支判断，about 本身是账号级配额、与 drive_id
// 无关，故 Go 侧不需要该标记。
//
// 凭据与请求全程复用本包既有实现（横切只许一套）：令牌走
// getBindingDriveAccessTokenForce（解封/刷新/落态与转存链
// 同一条路径），HTTP 走 userDriveShareClient（401 时 force
// refresh 重取一次重试，与 UserDriveApiClient._request 同
// 款）。DV-80 此前 biz 侧无此探针、驾驶舱整行硬编码 unknown。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/mountcreds"
)

// DriveQuota 对齐 about_storage 的返回 {limit, usage, free}：
// 字节整数；解析不到的数为 nil（limit 为 nil 表示不限量/
// 测不到上限），free 仅在 limit 与 usage 都测得时为
// limit-usage，否则 nil。
type DriveQuota struct {
	Limit *int64
	Usage *int64
	Free  *int64
}

const driveAboutURL = "https://www.googleapis.com/drive/v3/about?fields=storageQuota"

// userDriveAboutQuota 对齐 about_storage 本体：非 200 一律
// 抛错（Python 侧 _Retriable，调用方按 quota_unknown 逐行
// 降级）；200 时解析 storageQuota。
func (s *Server) userDriveAboutQuota(ctx context.Context, b *byosBinding) (*DriveQuota, error) {
	client := &userDriveShareClient{s: s, b: b}
	status, body, err := client.request(ctx, http.MethodGet, driveAboutURL)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("about 配额查询失败：%d", status)
	}
	return parseAboutQuota(body)
}

// parseAboutQuota 解析 about.get 响应体：storageQuota 缺失
// 按空 dict 处理（Python `(resp.json() or {}).get(
// "storageQuota") or {}`），三数各走 _to_int 口径（解析不
// 到 → nil）；响应非 JSON 抛错（Python resp.json() 同样抛）。
func parseAboutQuota(body []byte) (*DriveQuota, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var parsed map[string]any
	if err := dec.Decode(&parsed); err != nil {
		return nil, fmt.Errorf("about 配额响应非 JSON：%w", err)
	}
	rawQuota := parsed["storageQuota"]
	quota, isMap := rawQuota.(map[string]any)
	if rawQuota != nil && !isMap {
		// Python 侧 quota.get(...) 对非 dict 直接抛错，逐行降级。
		return nil, fmt.Errorf("about 配额响应 storageQuota 非对象")
	}
	limit := quotaIntPtr(quota["limit"])
	usage := quotaIntPtr(quota["usage"])
	var free *int64
	if limit != nil && usage != nil {
		f := *limit - *usage
		free = &f
	}
	return &DriveQuota{Limit: limit, Usage: usage, Free: free}, nil
}

// quotaIntPtr 对齐 _to_int：int() 成功给值，失败（None/非数
// 字串/对象等）给 nil。
func quotaIntPtr(v any) *int64 {
	n, err := pyIntCoerce(v)
	if err != nil {
		return nil
	}
	return &n
}

// BindingAboutQuota 是 userDriveAboutQuota 的跨包入口（biz
// 额度驾驶舱 DV-80）：biz 进程没有 proto.Server 实例，按
// pool＋SECRET_KEY 组一个只带凭据口的轻量壳（s7.creds 与
// proto.New 同源 mountcreds.FromEnv），走与 proto 进程完全
// 相同的令牌/请求代码路径，不另起第二套凭据读取。刷新失败
// 的落态钩子只依赖 pool/log/creds（缓存口在无 redis 时自动
// 空转），轻量壳下行为与完整 Server 一致。绑定行不存在回
// error，调用方逐行降级。
func BindingAboutQuota(ctx context.Context, pool *pgxpool.Pool, secretKey string, bindingID int64) (*DriveQuota, error) {
	log := slog.Default().With("service", "proto")
	srv := &Server{pool: pool, log: log}
	srv.s7 = &s7Fields{creds: mountcreds.FromEnv(secretKey, os.Getenv, log)}
	var b byosBinding
	err := pool.QueryRow(ctx, `SELECT id, user_id, COALESCE(provider,''),
		COALESCE(status,''), credential_id, COALESCE(oauth_client,'')
		FROM user_storage_bindings WHERE id=$1`, bindingID).
		Scan(&b.ID, &b.UserID, &b.Provider, &b.Status, &b.CredentialID, &b.OAuthClient)
	if err != nil {
		return nil, fmt.Errorf("绑定行不存在：%w", err)
	}
	return srv.userDriveAboutQuota(ctx, &b)
}
