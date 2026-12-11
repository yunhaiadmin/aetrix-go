package mountx

import (
	"context"
	"errors"
	"testing"
)

// 凭据钉死等价对拍：个人盘固定 OAuth、共享盘轮换钉 SA、无 SA /
// 取 token 失败文案——与 changewatcher/probe 原 pinListingCred 逐项
// 同口径（错误类型由各包 Wrap 决定，此处以 *Error 为例）。
func TestPinListingCred(t *testing.T) {
	ctx := context.Background()
	wrap := func(msg string) error { return &Error{Msg: msg} }

	// 个人盘：走 PersonalToken，不轮换 SA。
	tok, _, pinned, err := PinListingCred[string](ctx, PinHooks[string]{
		Personal:      true,
		PersonalToken: func(context.Context) (string, error) { return "oauth-tok", nil },
		NextSA:        func(context.Context) (string, bool) { t.Fatal("personal must not rotate"); return "", false },
		Wrap:          wrap,
	})
	if err != nil || tok != "oauth-tok" || pinned {
		t.Fatalf("personal: tok=%q pinned=%v err=%v", tok, pinned, err)
	}

	// 个人盘取 token 失败：错误原样透传（各包 token() 已包装）。
	sentinel := &AuthError{Msg: "oauth dead"}
	_, _, _, err = PinListingCred[string](ctx, PinHooks[string]{
		Personal:      true,
		PersonalToken: func(context.Context) (string, error) { return "", sentinel },
		Wrap:          wrap,
	})
	if err != sentinel {
		t.Fatalf("personal err passthrough: %v", err)
	}

	// 共享盘：轮换一个 SA，SAToken 带 PinTokenMinRemaining。
	var gotMin float64
	tok, sa, pinned, err := PinListingCred[string](ctx, PinHooks[string]{
		NextSA: func(context.Context) (string, bool) { return "sa@x", true },
		SAToken: func(_ context.Context, sa string, min float64) string {
			gotMin = min
			return "tok-" + sa
		},
		SAEmail: func(sa string) string { return sa },
		Wrap:    wrap,
	})
	if err != nil || tok != "tok-sa@x" || sa != "sa@x" || !pinned || gotMin != PinTokenMinRemaining {
		t.Fatalf("shared: tok=%q sa=%q pinned=%v min=%v err=%v", tok, sa, pinned, gotMin, err)
	}

	// 无可用 SA → 无凭据文案。
	_, _, _, err = PinListingCred[string](ctx, PinHooks[string]{
		NextSA: func(context.Context) (string, bool) { return "", false },
		Wrap:   wrap,
	})
	var me *Error
	if !errors.As(err, &me) || me.Msg != "无可用 Drive 凭据：服务账号池为空，或个人盘授权已失效" {
		t.Fatalf("no sa: %v", err)
	}

	// SA 取 token 失败 → 带 email 文案。
	_, _, _, err = PinListingCred[string](ctx, PinHooks[string]{
		NextSA:  func(context.Context) (string, bool) { return "sa@x", true },
		SAToken: func(context.Context, string, float64) string { return "" },
		SAEmail: func(sa string) string { return sa },
		Wrap:    wrap,
	})
	if !errors.As(err, &me) || me.Msg != "服务账号取 token 失败: sa@x" {
		t.Fatalf("mint fail: %v", err)
	}
}

// token() 等价对拍：取凭据失败包装原文、空 token 无凭据文案。
func TestDriveToken(t *testing.T) {
	wrap := func(msg string) error { return &AuthError{Msg: msg} }
	tok, err := DriveToken(func() (string, error) { return "t", nil }, wrap)
	if err != nil || tok != "t" {
		t.Fatalf("ok: %q %v", tok, err)
	}
	_, err = DriveToken(func() (string, error) { return "", errors.New("pool %s dead") }, wrap)
	var ae *AuthError
	if !errors.As(err, &ae) || ae.Msg != "pool %s dead" {
		t.Fatalf("err wrap: %v", err)
	}
	_, err = DriveToken(func() (string, error) { return "", nil }, wrap)
	if !errors.As(err, &ae) || ae.Msg != "无可用 Drive 凭据：服务账号池为空，或个人盘授权已失效" {
		t.Fatalf("empty: %v", err)
	}
}

var errPerm = errors.New("permission")
var errNotFound = errors.New("notfound")

func listHooks(calls *[]string, results []error) ListPageHooks[string] {
	i := 0
	return ListPageHooks[string]{
		APIGet: func(_ context.Context, token string) (map[string]any, error) {
			*calls = append(*calls, "get:"+token)
			err := results[i]
			i++
			if err != nil {
				return nil, err
			}
			return map[string]any{"files": []any{}}, nil
		},
		IsPermission: func(err error) bool { return errors.Is(err, errPerm) },
		RefreshSA: func(_ context.Context, sa string, min float64) string {
			*calls = append(*calls, "refresh:"+sa)
			if min != PinTokenMinRemaining {
				panic("min remaining drift")
			}
			return "fresh"
		},
		Token: func(_ context.Context, force bool) (string, error) {
			if force {
				*calls = append(*calls, "force")
				return "forced", nil
			}
			*calls = append(*calls, "fill")
			return "filled", nil
		},
		Wrap: func(msg string) error { return &Error{Msg: msg} },
	}
}

// listPage 401 续跑等价对拍：同 SA 刷新 / 未钉住 force_refresh /
// 刷新失败与再 401 文案 / 非 401 原样上抛 / usedToken 只在成功时换新。
func TestListPageRefresh(t *testing.T) {
	ctx := context.Background()

	// 首试成功：不刷新。
	var calls []string
	body, used, err := ListPage(ctx, "tok", "sa@x", true, listHooks(&calls, []error{nil}))
	if err != nil || body == nil || used != "tok" || len(calls) != 1 {
		t.Fatalf("ok: used=%q calls=%v err=%v", used, calls, err)
	}

	// token 为空先补取（force=false）。
	calls = nil
	_, used, err = ListPage(ctx, "", "", false, listHooks(&calls, []error{nil}))
	if err != nil || used != "filled" || calls[0] != "fill" || calls[1] != "get:filled" {
		t.Fatalf("fill: used=%q calls=%v err=%v", used, calls, err)
	}

	// 钉住 SA 401 → 同 SA 刷新续跑成功，usedToken 换 fresh。
	calls = nil
	_, used, err = ListPage(ctx, "tok", "sa@x", true, listHooks(&calls, []error{errPerm, nil}))
	if err != nil || used != "fresh" || calls[1] != "refresh:sa@x" || calls[2] != "get:fresh" {
		t.Fatalf("sa refresh: used=%q calls=%v err=%v", used, calls, err)
	}

	// 未钉住 401 → force_refresh 续跑。
	calls = nil
	_, used, err = ListPage(ctx, "tok", "", false, listHooks(&calls, []error{errPerm, nil}))
	if err != nil || used != "forced" || calls[1] != "force" {
		t.Fatalf("force refresh: used=%q calls=%v err=%v", used, calls, err)
	}

	// 非 401 原样上抛，usedToken 不变。
	calls = nil
	boom := errors.New("boom")
	_, used, err = ListPage(ctx, "tok", "sa@x", true, listHooks(&calls, []error{boom}))
	if err != boom || used != "tok" {
		t.Fatalf("raw: used=%q err=%v", used, err)
	}

	// 刷新后仍 401（钉住 / 未钉住两文案）。
	var me *Error
	calls = nil
	_, used, err = ListPage(ctx, "tok", "sa@x", true, listHooks(&calls, []error{errPerm, errPerm}))
	if !errors.As(err, &me) || me.Msg != "Drive 凭据已失效（刷新后仍被拒绝），请检查服务账号池" || used != "tok" {
		t.Fatalf("still perm sa: used=%q err=%v", used, err)
	}
	calls = nil
	_, used, err = ListPage(ctx, "tok", "", false, listHooks(&calls, []error{errPerm, errPerm}))
	if !errors.As(err, &me) || me.Msg != "Drive 凭据已失效（刷新后仍被拒绝），请检查服务账号池或个人盘授权" || used != "tok" {
		t.Fatalf("still perm personal: used=%q err=%v", used, err)
	}

	// 同 SA 刷新失败（fresh 为空）。
	h := listHooks(&calls, []error{errPerm})
	h.RefreshSA = func(context.Context, string, float64) string { return "" }
	_, used, err = ListPage(ctx, "tok", "sa@x", true, h)
	if !errors.As(err, &me) || me.Msg != "Drive 凭据已失效（同 SA 刷新失败），请检查服务账号池" || used != "tok" {
		t.Fatalf("refresh fail: used=%q err=%v", used, err)
	}

	// 刷新后非 401 原样上抛、usedToken 不变。
	calls = nil
	_, used, err = ListPage(ctx, "tok", "sa@x", true, listHooks(&calls, []error{errPerm, boom}))
	if err != boom || used != "tok" {
		t.Fatalf("second raw: used=%q err=%v", used, err)
	}
}

// changewatcher 面 NotFound 转换钩子：首试 404 转包内信号；
// 无钩子（probe 面）原样上抛；刷新后 404 不转换（两包原口径）。
func TestListPageNotFoundHook(t *testing.T) {
	ctx := context.Background()
	var calls []string
	h := listHooks(&calls, []error{errNotFound})
	h.IsNotFound = func(err error) bool { return errors.Is(err, errNotFound) }
	converted := errors.New("converted")
	h.NotFoundError = func() error { return converted }
	_, _, err := ListPage(ctx, "tok", "sa@x", true, h)
	if err != converted {
		t.Fatalf("convert: %v", err)
	}

	calls = nil
	_, _, err = ListPage(ctx, "tok", "sa@x", true, listHooks(&calls, []error{errNotFound}))
	if err != errNotFound {
		t.Fatalf("raw notfound: %v", err)
	}

	calls = nil
	h = listHooks(&calls, []error{errPerm, errNotFound})
	h.IsNotFound = func(err error) bool { return errors.Is(err, errNotFound) }
	h.NotFoundError = func() error { return converted }
	_, _, err = ListPage(ctx, "tok", "sa@x", true, h)
	if err != errNotFound {
		t.Fatalf("second notfound raw: %v", err)
	}
}
