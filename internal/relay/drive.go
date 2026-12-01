package relay

import (
	"context"
	"errors"
	"net/http"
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
}

// failoverStatuses 对齐 _RELAY_SA_FAILOVER_STATUSES。
var failoverStatuses = map[int]bool{401: true, 403: true, 429: true}

// saExcludeRedraws 对齐 _RELAY_SA_EXCLUDE_REDRAWS。
const saExcludeRedraws = 3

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
			Drive:       &DriveLeg{CacheKey: "", HotIdentity: identity},
			StartupStream: func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
				return rl.fetchDriveRangeStream(ctx, args.DriveID, args.FileID, args.AccessToken, start, end, onMeta, emit)
			},
		})
		if err == nil {
			rl.scheduleDrivePrefetch(args.DriveID, args.FileID, args.AccessToken, r)
		}
		return err
	}

	if rl.tokens == nil {
		return &RelayError{Status: 503, Detail: "Drive 凭据不可用"}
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
			return &RelayError{Status: 503, Detail: "Drive 凭据不可用"}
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
			SniffQuotaPage: true,
			Drive:          &DriveLeg{CacheKey: "relay:" + args.DriveID + ":" + args.FileID, HotIdentity: identity},
			StartupStream: func(ctx context.Context, start, end int64, onMeta func(m StreamMeta) bool, emit func(idx int64, seg []byte) bool) bool {
				return rl.fetchDriveRangeStream(ctx, args.DriveID, args.FileID, token, start, end, onMeta, emit)
			},
		})
		if err == nil {
			rl.scheduleDrivePrefetch(args.DriveID, args.FileID, "", r)
			return nil
		}
		var quotaErr *QuotaPageError
		if errors.As(err, &quotaErr) {
			if last || !args.RotateOnQuota {
				return quotaErr
			}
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
		return err
	}
	// 与 Python 一致：循环耗尽必在上面 return/raise，这行实际不可达，
	// 保留兜底形状。
	return &RelayError{Status: 502, Detail: "Drive 中继失败"}
}
