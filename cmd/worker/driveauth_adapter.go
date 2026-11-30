package main

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/driveauth"
	"github.com/yunhaiadmin/aetrix-go/internal/workers"
	"github.com/yunhaiadmin/aetrix-go/internal/workers/probe"
)

// driveAuthAdapter 把 internal/driveauth.Pool（第 4 步 S0 凭据地基）
// 适配成 probe.DriveAuth 接口：SA 句柄经 Ref 不透明传递，driveauth
// 的类型化错误翻译成 probe 侧的 401/404/410 形态。
type driveAuthAdapter struct {
	pool *driveauth.Pool
}

// TokenForDrive 实现 probe.DriveAuth。
func (a driveAuthAdapter) TokenForDrive(ctx context.Context, driveID string, forceRefresh bool) (string, error) {
	return a.pool.TokenForDrive(ctx, driveID, forceRefresh)
}

// NextSharedSA 实现 probe.DriveAuth。
func (a driveAuthAdapter) NextSharedSA(ctx context.Context) (probe.DriveSA, bool) {
	sa := a.pool.NextSharedSA()
	if sa == nil {
		return probe.DriveSA{}, false
	}
	return probe.DriveSA{Email: sa.ClientEmail, Ref: sa}, true
}

// SAToken 实现 probe.DriveAuth。
func (a driveAuthAdapter) SAToken(ctx context.Context, sa probe.DriveSA, minRemaining float64) string {
	real, _ := sa.Ref.(*driveauth.SA)
	if real == nil {
		return ""
	}
	return a.pool.MintSAToken(ctx, real, minRemaining)
}

// RefreshSAToken 实现 probe.DriveAuth。
func (a driveAuthAdapter) RefreshSAToken(ctx context.Context, sa probe.DriveSA, minRemaining float64) string {
	real, _ := sa.Ref.(*driveauth.SA)
	if real == nil {
		return ""
	}
	return a.pool.RefreshSAToken(ctx, real, minRemaining)
}

// BearerToken 实现 probe.DriveAuth。
func (a driveAuthAdapter) BearerToken(ctx context.Context, affinityKey string) string {
	return a.pool.GetBearerToken(ctx, affinityKey)
}

// Headers 实现 probe.DriveAuth。
func (a driveAuthAdapter) Headers(ctx context.Context, rawURL, affinityKey string) map[string]string {
	return a.pool.Headers(ctx, rawURL, affinityKey)
}

// APIGet 实现 probe.DriveAuth（错误形态翻译）。
func (a driveAuthAdapter) APIGet(ctx context.Context, token, rawURL string, params map[string]string) (map[string]any, int, error) {
	data, retries, err := a.pool.APIGet(ctx, token, rawURL, params)
	if err != nil {
		var permErr *driveauth.PermissionError
		var nfErr *driveauth.NotFoundError
		var ptErr *driveauth.PageTokenExpiredError
		switch {
		case errors.As(err, &permErr):
			return data, retries, &probe.DrivePermissionError{Msg: permErr.Msg}
		case errors.As(err, &nfErr):
			return data, retries, &probe.DriveNotFoundError{DriveID: nfErr.DriveID}
		case errors.As(err, &ptErr):
			return data, retries, &probe.DrivePageTokenError{Msg: ptErr.Msg}
		}
	}
	return data, retries, err
}

// buildDriveAuth 建全进程共享的 SA 凭据池（横切只许一套）：PROBE /
// VARIANT_PROBE / DRIVE_CHANGES 任一点亮时建，probe 侧经适配器注入、
// drivechanges 直接用底层池；同时挂 premint 启动钩子（E2）与 Drive
// API QPS 配置来源（SystemConfig 的 drive_api_qps 键，30 秒节流在
// driveauth 内）。
// syscfg 用调用方给的任一 SysConfig（同一 DB 的 system_configs）。
func buildDriveAuth(ctx context.Context, getenv func(string) string, syscfg *workers.SysConfig) (probe.DriveAuth, *driveauth.Pool) {
	pool := driveauth.New(driveauth.ConfigFromEnv(getenv))
	if syscfg != nil {
		pool.SetQPSProvider(func() (float64, bool) {
			raw, err := syscfg.Get(ctx, "drive_api_qps", "")
			if err != nil {
				return 0, false
			}
			v, perr := strconv.ParseFloat(strings.TrimSpace(raw), 64)
			if perr != nil || v <= 0 {
				return 0, false
			}
			return v, true
		})
	}
	pool.StartPremintHook(ctx, driveauth.PremintEnvFromEnv(getenv))
	return driveAuthAdapter{pool: pool}, pool
}
