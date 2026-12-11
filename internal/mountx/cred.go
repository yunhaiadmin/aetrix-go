package mountx

import "context"

// 凭据钉死与 401 刷新续跑（工程攻坚批 15d 第二阶段）：
// changewatcher 与 probe 两份 pinListingCred/listPage 近逐字重复，
// 在此合一。凭据来源差异一律留在各包钩子里——SA 句柄类型
// （*driveauth.SA / probe.DriveSA）、取 token 的具体路径（缓存+
// Mint / SAToken 适配器）、错误类型（mountError / MountAuthError，
// 经 Wrap 注入）、404 形态（changewatcher 转包内信号、probe 原样
// 上抛，经 IsNotFound/NotFoundError 钩子，nil 即原样）。biz/proto/
// scan 三套无钉死逻辑（rc 单次列举 / 播放侧取 token），不接入。

// NoDriveCredMsg 是无可用凭据的统一文案（mount_drive 原文）。
const NoDriveCredMsg = "无可用 Drive 凭据：服务账号池为空，或个人盘授权已失效"

// DriveToken 是两包 token() 的共同形状：按盘取凭据，失败以 wrap
// 包装原文，空 token 报无凭据文案。wrap 决定错误类型（各包原
// 口径：changewatcher mountError、probe MountAuthError）。
func DriveToken(fetch func() (string, error), wrap func(msg string) error) (string, error) {
	tok, err := fetch()
	if err != nil {
		return "", wrap(err.Error())
	}
	if tok == "" {
		return "", wrap(NoDriveCredMsg)
	}
	return tok, nil
}

// PinHooks 是 PinListingCred 的各包凭据来源钩子。
type PinHooks[S any] struct {
	// Personal 个人盘：固定 OAuth，不轮换 SA。
	Personal bool
	// PersonalToken 个人盘取 token（各包 token(ctx,false)，错误已包装）。
	PersonalToken func(ctx context.Context) (string, error)
	// NextSA 共享盘轮换一个 SA（推进一次轮换）。
	NextSA func(ctx context.Context) (S, bool)
	// SAToken 为钉住的 SA 取长寿 token（minRemaining 恒
	// PinTokenMinRemaining）；具体路径各包自理。
	SAToken func(ctx context.Context, sa S, minRemaining float64) string
	// SAEmail 取 SA 邮箱（仅失败文案用）。
	SAEmail func(sa S) string
	// Wrap 构造各包的终态错误类型。
	Wrap func(msg string) error
}

// PinListingCred 对应 mount_drive._pin_listing_cred：单次列举钉住
// 同一凭据。回 (token, sa, pinned, err)；personal 时 pinned=false。
func PinListingCred[S any](ctx context.Context, h PinHooks[S]) (string, S, bool, error) {
	var zero S
	if h.Personal {
		tok, err := h.PersonalToken(ctx)
		return tok, zero, false, err
	}
	sa, ok := h.NextSA(ctx)
	if !ok {
		return "", zero, false, h.Wrap(NoDriveCredMsg)
	}
	tok := h.SAToken(ctx, sa, PinTokenMinRemaining)
	if tok == "" {
		return "", zero, false, h.Wrap("服务账号取 token 失败: " + h.SAEmail(sa))
	}
	return tok, sa, true, nil
}

// ListPageHooks 是 ListPage 的各包凭据/错误形态钩子。
type ListPageHooks[S any] struct {
	// APIGet 拉一页 files.list（参数面由调用方以 ListPageParams
	// 构造后闭包捕获）。
	APIGet func(ctx context.Context, token string) (map[string]any, error)
	// IsPermission 判 401 形态（driveauth.PermissionError /
	// probe.DrivePermissionError）。
	IsPermission func(err error) bool
	// IsNotFound/NotFoundError 判 404 并转换（changewatcher 转
	// 包内 notFoundError 信号）；IsNotFound 为 nil 时 404 原样
	// 上抛（probe 口径）。
	IsNotFound    func(err error) bool
	NotFoundError func() error
	// RefreshSA 同 SA 刷新 token（不推进轮换）。
	RefreshSA func(ctx context.Context, sa S, minRemaining float64) string
	// Token 按盘取凭据：force=false 补空 token、true 未钉住
	// 401 时强制刷新（各包 token()，错误已包装）。
	Token func(ctx context.Context, forceRefresh bool) (string, error)
	// Wrap 构造各包的终态错误类型。
	Wrap func(msg string) error
}

// ListPage 对应 mount_drive._list_page：一页 files.list；401 时按
// 钉住语义刷新一次续跑（同 SA 刷新 / 未钉住 force_refresh），
// 再 401 报凭据失效文案；其余失败原样上抛由 listAll 翻译。
// 回 (body, usedToken, err)：usedToken 只在续跑成功时换新，
// 失败时回原 token（分页后续页继续用钉住凭据）。
func ListPage[S any](ctx context.Context, token string, sa S, pinned bool, h ListPageHooks[S]) (map[string]any, string, error) {
	if token == "" {
		var err error
		token, err = h.Token(ctx, false)
		if err != nil {
			return nil, token, err
		}
	}
	body, err := h.APIGet(ctx, token)
	if err == nil {
		return body, token, nil
	}
	if !h.IsPermission(err) {
		if h.IsNotFound != nil && h.IsNotFound(err) {
			return nil, token, h.NotFoundError()
		}
		return nil, token, err
	}
	// 401：刷新凭据重试一次。
	if pinned {
		fresh := h.RefreshSA(ctx, sa, PinTokenMinRemaining)
		if fresh == "" {
			return nil, token, h.Wrap("Drive 凭据已失效（同 SA 刷新失败），请检查服务账号池")
		}
		body, err = h.APIGet(ctx, fresh)
		if err != nil {
			if h.IsPermission(err) {
				return nil, token, h.Wrap("Drive 凭据已失效（刷新后仍被拒绝），请检查服务账号池")
			}
			return nil, token, err
		}
		return body, fresh, nil
	}
	fresh, terr := h.Token(ctx, true)
	if terr != nil {
		return nil, token, terr
	}
	body, err = h.APIGet(ctx, fresh)
	if err != nil {
		if h.IsPermission(err) {
			return nil, token, h.Wrap("Drive 凭据已失效（刷新后仍被拒绝），请检查服务账号池或个人盘授权")
		}
		return nil, token, err
	}
	return body, fresh, nil
}
