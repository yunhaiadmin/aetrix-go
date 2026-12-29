package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// 本文件是 serve_drive_relay_async 的移植：Drive 条目 SA 中继的凭据
// failover（401/403/429 换号、额度页同口径轮换、BYOS 单次直试）。

// DriveArgs 是 ServeDrive 的入参。
type DriveArgs struct {
	DriveID   string
	FileID    string
	MediaType string
	// AccessToken 非空 = BYOS 用户令牌腿：单次直试、不嗅探、不重试。
	AccessToken string
	// RotateOnQuota=false 时第一次撞额度页就抛 QuotaPageError。
	RotateOnQuota bool
	// MaxAttempts 是总尝试次数（含首次）；<=0 用配置值（默认 3）。
	MaxAttempts int
	// OnFinalURL 透传给 ServeMount 的同名钩子（S7 描述符落存）。
	OnFinalURL func(string)
	// Remux 标记本次取流来自网页 remux 引擎（透传给 MountArgs 与
	// scheduleDrivePrefetch，Phase 0 预读收窄与日志分类用）。
	Remux bool
}

// failoverStatuses 对齐 _RELAY_SA_FAILOVER_STATUSES。
var failoverStatuses = map[int]bool{401: true, 403: true, 429: true}

// saExcludeRedraws 对齐 _RELAY_SA_EXCLUDE_REDRAWS。
const saExcludeRedraws = 3

// logDriveOutcome 记 Drive 腿 failover 的 retry/final 行（批 12a）：
// 中间尝试 Warn、终局失败 Error、成功 Debug。只记尝试计数与
// 错误分类，永不记令牌与上游 URL。
func (rl *Relay) logDriveOutcome(ctx context.Context, args DriveArgs, attempt, total int, err error, final bool) {
	logArgs := []any{
		"leg", "drive",
		"attempt", attempt + 1,
		"max_attempts", total,
		"byos", args.AccessToken != "",
	}
	if rid := httpx.RequestIDFromContext(ctx); rid != "" {
		logArgs = append(logArgs, "request_id", rid)
	}
	log := rl.logger()
	if err == nil {
		logArgs = append(logArgs, "outcome", "served")
		log.Debug("relay drive served", logArgs...)
		return
	}
	kind, _ := classifyRelayError(err)
	logArgs = append(logArgs, "outcome", kind, "error_type", fmt.Sprintf("%T", err))
	var relayErr *RelayError
	if errors.As(err, &relayErr) {
		logArgs = append(logArgs, "upstream_status", relayErr.Status)
	}
	if final {
		log.Error("relay drive failed", logArgs...)
	} else {
		log.Warn("relay drive retry", logArgs...)
	}
}

// ServeDrive 对齐 serve_drive_relay_async + inner。成功出流后调度
// Drive 腿跨请求预读（SA 腿 fetcher 现取凭据、BYOS 用本次令牌）。
func (rl *Relay) ServeDrive(ctx context.Context, w http.ResponseWriter, r *http.Request, args DriveArgs) error {
	startURL := rl.cfg.DriveAPIMediaURL(rl.cfg.DriveUsercontentDownloadURL(args.FileID))
	identity := "drive:" + args.DriveID + ":" + args.FileID

	if args.AccessToken != "" {
		hdr := http.Header{"Authorization": []string{"Bearer " + args.AccessToken}}
		err := rl.ServeMount(ctx, w, r, MountArgs{
			UpstreamURL: startURL,
			Headers:     hdr,
			MediaType:   args.MediaType,
			OnFinalURL:  args.OnFinalURL,
			Remux:       args.Remux,
			Drive:       &DriveLeg{CacheKey: "", HotIdentity: identity},
			StartupStream: func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
				return rl.fetchDriveRangeStream(ctx, args.DriveID, args.FileID, args.AccessToken, start, end, onMeta, emit)
			},
		})
		if err == nil {
			rl.scheduleDrivePrefetch(args.DriveID, args.FileID, args.AccessToken, r, args.Remux)
		}
		return err
	}

	if rl.tokens == nil {
		err := &RelayError{Status: 503, Detail: "Drive 凭据不可用"}
		rl.logDriveOutcome(ctx, args, 0, 1, err, true)
		return err
	}
	total := args.MaxAttempts
	if total <= 0 {
		total = rl.cfg.SAFailoverMaxAttempts
	}
	tried := map[string]bool{}
	for attempt := 0; attempt < total; attempt++ {
		last := attempt == total-1
		token, terr := rl.tokens.Token(args.DriveID, attempt > 0)
		if terr != nil || token == "" {
			err := &RelayError{Status: 503, Detail: "Drive 凭据不可用"}
			rl.logDriveOutcome(ctx, args, attempt, total, err, true)
			return err
		}
		// 抽中已试 SA 时有界重抽（耗尽接受最后抽到的）。
		for redraw := 0; redraw < saExcludeRedraws; redraw++ {
			email := rl.tokens.EmailForToken(token)
			if email == "" || !tried[email] {
				break
			}
			nxt, nerr := rl.tokens.Token(args.DriveID, true)
			if nerr != nil || nxt == "" {
				break
			}
			token = nxt
		}
		hdr := http.Header{"Authorization": []string{"Bearer " + token}}
		err := rl.ServeMount(ctx, w, r, MountArgs{
			UpstreamURL:    startURL,
			Headers:        hdr,
			MediaType:      args.MediaType,
			OnFinalURL:     args.OnFinalURL,
			Remux:          args.Remux,
			SniffQuotaPage: true,
			Drive:          &DriveLeg{CacheKey: "relay:" + args.DriveID + ":" + args.FileID, HotIdentity: identity},
			// 中间尝试与终局由 logDriveOutcome 记，避免与
			// ServeMount outcome 双记。
			suppressOutcomeLog: true,
			StartupStream: func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
				return rl.fetchDriveRangeStream(ctx, args.DriveID, args.FileID, token, start, end, onMeta, emit)
			},
		})
		if err == nil {
			rl.logDriveOutcome(ctx, args, attempt, total, nil, true)
			rl.scheduleDrivePrefetch(args.DriveID, args.FileID, "", r, args.Remux)
			return nil
		}
		var quotaErr *QuotaPageError
		if errors.As(err, &quotaErr) {
			if last || !args.RotateOnQuota {
				rl.logDriveOutcome(ctx, args, attempt, total, err, true)
				return quotaErr
			}
			rl.logDriveOutcome(ctx, args, attempt, total, err, false)
			// 先记已试再冷却（失效清缓存后反查恒空，A-088）。
			email := rl.tokens.EmailForToken(token)
			if email != "" {
				tried[email] = true
			}
			rl.tokens.NoteCooldown(token, email, 429)
			continue
		}
		var relayErr *RelayError
		if errors.As(err, &relayErr) && failoverStatuses[relayErr.Status] && !last {
			rl.logDriveOutcome(ctx, args, attempt, total, err, false)
			email := rl.tokens.EmailForToken(token)
			if email != "" {
				tried[email] = true
			}
			if relayErr.Status == 401 {
				rl.tokens.NoteUnauthorized(startURL, token)
			} else {
				rl.tokens.NoteCooldown(token, email, relayErr.Status)
			}
			continue
		}
		rl.logDriveOutcome(ctx, args, attempt, total, err, true)
		return err
	}
	// 与 Python 一致：循环耗尽必在上面 return/raise，这行实际不可达，
	// 保留兜底形状。
	return &RelayError{Status: 502, Detail: "Drive 中继失败"}
}
