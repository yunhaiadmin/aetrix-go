package biz

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/acctsec"
	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

// 账号安全域（internal/biz/acctsec）的 biz 适配层：*Server 上的历史
// 方法名保留为薄转发（portal / tg / securitysvc / census / admin* 调用
// 零改动），错误类型用同义别名；实际 SQL、状态与协议实现都在子包。

type acctSecError = acctsec.Error

func toAcctsecUser(u *fullUser) *acctsec.User {
	if u == nil {
		return nil
	}
	return &acctsec.User{
		ID:           u.ID,
		Username:     u.Username,
		Email:        u.Email,
		PasswordHash: u.PasswordHash,
		IsActive:     u.IsActive,
		CreatedAt:    u.CreatedAt,
	}
}

func (s *Server) totpEnabledFor(ctx context.Context, userID int64) (bool, error) {
	return s.acctsec.TotpEnabledFor(ctx, userID)
}

func (s *Server) totpVerifyLogin(ctx context.Context, userID int64, code string) (bool, error) {
	return s.acctsec.TotpVerifyLogin(ctx, userID, code)
}

func (s *Server) listPasskeys(ctx context.Context, userID int64) ([]*acctsec.Passkey, error) {
	return s.acctsec.ListPasskeys(ctx, userID)
}

func (s *Server) passkeyAuthenticationOptions(ctx context.Context, r *http.Request, user *fullUser) (*PyObj, string, error) {
	return s.acctsec.PasskeyAuthenticationOptions(ctx, r, toAcctsecUser(user))
}

func (s *Server) passkeyVerifyLoginAssertion(ctx context.Context, r *http.Request, user *fullUser, credential *PyObj, challengeToken string) error {
	return s.acctsec.PasskeyVerifyLoginAssertion(ctx, r, toAcctsecUser(user), credential, challengeToken)
}

func (s *Server) passkeyMaxPerUser(ctx context.Context) int64 {
	return s.acctsec.PasskeyMaxPerUser(ctx)
}

func (s *Server) listPlatformAPIKeys(ctx context.Context, userID int64) ([]*acctsec.PlatformKey, error) {
	return s.acctsec.ListPlatformAPIKeys(ctx, userID)
}

func (s *Server) revokePlatformAPIKey(ctx context.Context, userID, keyRowID int64) (bool, error) {
	return s.acctsec.RevokePlatformAPIKey(ctx, userID, keyRowID)
}

func (s *Server) consumeReauthToken(ctx context.Context, userID int64, fid, raw string) (bool, error) {
	return s.acctsec.ConsumeReauthToken(ctx, userID, fid, raw)
}

func (s *Server) currentAccessFid(r *http.Request) string {
	return s.acctsec.CurrentAccessFid(r)
}

func (s *Server) ensureUserReauthTokens(ctx context.Context) error {
	return s.acctsec.EnsureUserReauthTokens(ctx)
}

// acctSecDetail 把服务层错误写成 detail：acctSecError / pyValueError
// 的原文即 Python str(exc)；其余 500。
func (s *Server) acctSecDetail(w http.ResponseWriter, err error) {
	var ae *acctSecError
	if errors.As(err, &ae) {
		writeDetail(w, 400, ae.Msg)
		return
	}
	var pv *pyValueError
	if errors.As(err, &pv) {
		writeDetail(w, 400, pv.msg)
		return
	}
	s.log.Error("biz: account security internal error", "err", err)
	writeCodedError(w, http.StatusInternalServerError, "account_security_internal_error", "内部错误")
}

// acctsecRateGuard 对齐 _rate_guard：acctsec:{action}:{uid} 滑窗，超限 429。
func (s *Server) acctsecRateGuard(w http.ResponseWriter, userID int64, action string, limit int) bool {
	if limit <= 0 {
		limit = 10
	}
	ok, _ := s.limiter.Check("acctsec:"+action+":"+itoa64(userID), limit, 60)
	if !ok {
		writeDetail(w, 429, "操作过于频繁，请稍后再试")
		return true
	}
	return false
}

func sealSecret(plaintext, secretKey string) (string, error) {
	return acctsec.SealSecret(plaintext, secretKey)
}

func unsealSecret(stored, secretKey string) (string, error) {
	return acctsec.UnsealSecret(stored, secretKey)
}

func (s *Server) secretTrimmed() string {
	return strings.TrimSpace(string(s.secret))
}

func maskEmail(email string) string { return acctsec.MaskEmail(email) }

func tokenURLSafe(n int) (string, error) { return acctsec.TokenURLSafe(n) }

func strOrNil(p *string) any { return acctsec.StrOrNil(p) }

func isoOrNil(t *time.Time) any { return acctsec.IsoOrNil(t) }

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

func nowNaive() time.Time { return webauth.NowWall() }

func parsePyFloat(raw string) (float64, error) { return acctsec.ParsePyFloat(raw) }
