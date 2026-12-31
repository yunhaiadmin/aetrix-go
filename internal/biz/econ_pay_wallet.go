package biz

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
	"github.com/yunhaiadmin/aetrix-go/internal/notify"
	"github.com/yunhaiadmin/aetrix-go/internal/safego"
)

// 本文件是第 6 步 S7 的钱包侧支付面（api/wallet.py）：充值下单 /
// 充值回调、余额买订阅、钱包兑换码、礼品卡生成。签名与履约走
// econ_pay.go 的唯一实现，钱包写账走 econ_ledger.go 的
// walletApply，卡码核销走 econ_codes.go 的 redeemCode。

// expireStaleTopupOrders 全局清扫超期 pending 充值单（全部
// 支付方式，含 wxpay/加密）：旧口径只在用户下新单时扫自己名下
// 的单，不再下单的用户弃单永不过期（生产 3 笔 wxpay 卡
// 16-21 天）。有效期与建单口径同一配置 topup_order_expire_
// minutes（缺省 30 分钟，0/负数=永不过期）。已过期单迟到回调
// 仍可入账（topupNotifyCore 状态门只拦 paid/refunded/closed），
// 资金不误伤。返回本轮过期笔数。
func (s *Server) expireStaleTopupOrders(ctx context.Context) int64 {
	if s.pool == nil {
		return 0
	}
	expireMin := s.topupOrderExpireMinutes(ctx)
	if expireMin <= 0 {
		return 0
	}
	cutoff := shanghaiNowNaive().Add(-time.Duration(expireMin) * time.Minute)
	tag, err := s.pool.Exec(ctx,
		`UPDATE wallet_topup_orders SET status = 'expired'
		 WHERE status = 'pending' AND created_at < $1`, cutoff)
	if err != nil {
		s.log.Warn("biz: expire stale topup orders sweep failed", "error", err)
		return 0
	}
	if n := tag.RowsAffected(); n > 0 {
		s.log.Info("biz: expired stale topup orders", "count", n)
		return n
	}
	return 0
}

// startTopupOrderSweeper 随任务角色启动：启动后先扫一轮清存量，
// 之后每 10 分钟一轮。
func (s *Server) startTopupOrderSweeper(ctx context.Context) {
	safego.Go(s.log, "topup-order-sweeper", func() {
		for {
			safego.Run(s.log, "topup-order-sweep", func() {
				s.expireStaleTopupOrders(ctx)
			})
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Minute):
			}
		}
	})
}

// writeDetailCode 输出 {detail, code} 形（WalletError 转 400 口径）。
func writeDetailCode(w http.ResponseWriter, status int, detail, code string) {
	out := newPyObj()
	out.Set("detail", detail)
	out.Set("code", code)
	writeJSON(w, status, out)
}

// writeDetailErrCode 输出 {detail, error_code, code} 形（核销
// 端点口径；批 11c 并表：error_code 保留给既有消费方，code
// 同值与全站信封词表对齐）。
func writeDetailErrCode(w http.ResponseWriter, status int, detail, errorCode string) {
	out := newPyObj()
	out.Set("detail", detail)
	if errorCode != "" {
		out.Set("error_code", errorCode)
		out.Set("code", errorCode)
	}
	writeJSON(w, status, out)
}

// computeTopup 对齐 wallet_topup.compute_topup。
func computeTopup(amountUsdFen int64, rateText string, feePct int64) (int64, int64, int64, error) {
	return computeTopupBp(amountUsdFen, rateText, feePct*100)
}

// computeTopupBp 是与 computeTopup 同一公式的基点版（1bp = 0.01%）：
// withFee = amountUsdFen × rate × (10000 + feeBp) / 10000，ROUND_HALF_UP
// 取整到分。整数百分比 feePct 与 feeBp=feePct*100 逐分等价；小数费率
// （如 5.5% = 550bp）全程 big.Rat 有理数运算，无浮点误差。
func computeTopupBp(amountUsdFen int64, rateText string, feeBp int64) (int64, int64, int64, error) {
	rate, ok := ratParse(rateText)
	if !ok || rate == nil || rate.Sign() <= 0 {
		return 0, 0, 0, &walletErr{msg: "汇率异常，请稍后再试", code: "bad_rate"}
	}
	if feeBp < 0 {
		feeBp = 0
	}
	usd := new(big.Rat).SetInt64(amountUsdFen)
	base := ratQuantize(new(big.Rat).Mul(usd, rate), 0)
	withFee := new(big.Rat).Mul(usd, rate)
	withFee.Mul(withFee, new(big.Rat).SetFrac64(10000+feeBp, 10000))
	cny := ratQuantize(withFee, 0)
	cnyFen := ratToInt64(cny)
	feeFen := cnyFen - ratToInt64(base)
	return cnyFen, feeFen, amountUsdFen, nil
}

func ratToInt64(r *big.Rat) int64 {
	return new(big.Int).Quo(r.Num(), r.Denom()).Int64()
}

// ---------- 充值赠金（2026-12-11 双十二，配置驱动） ----------
//
// 口径：赠金＝充值美元本金 × wallet_topup_bonus_pct%，美分
// 四舍五入（half up）；活动窗口 [bonus_start, bonus_end) 按
// 上海墙钟文本判定，空界＝不限，非法时间 fail-closed 不送；
// 下单时快照 bonus_pct_snapshot/bonus_usd_fen 定死，付款时
// 按快照发（期内下单、期后付款照送）。赠金独立列、独立流水
// kind=topup_bonus，绝不进 credit_usd_fen——福利门槛
// （sum credit_usd_fen）与邀请返利（paid_amount=amount_usd_fen）
// 只认实际支付本金。手续费口径不变：赠金不抵手续费、手续费
// 不吃赠金。缺省 0%＝关闭，行为与现在完全一致。

// topupBonusFen 算赠金美分（half up 取整）。
func topupBonusFen(amountUsdFen, pct int64) int64 {
	if amountUsdFen <= 0 || pct <= 0 {
		return 0
	}
	return (amountUsdFen/100)*pct + ((amountUsdFen%100)*pct+50)/100
}

// parseBonusTime 解析活动窗口配置文本（上海墙钟 naive，与
// shanghaiNowNaive 同口径）；空串返回零值＋true（不限界）。
func parseBonusTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, true
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05", "2006-01-02 15:04",
		"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02",
	} {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// topupBonusActivePct 返回 now 时刻生效的赠金百分比（0＝不送）。
func topupBonusActivePct(cfg walletCfg, now time.Time) int64 {
	if cfg.TopupBonusPct <= 0 {
		return 0
	}
	start, ok := parseBonusTime(cfg.TopupBonusStart)
	if !ok {
		return 0
	}
	end, ok := parseBonusTime(cfg.TopupBonusEnd)
	if !ok {
		return 0
	}
	if !start.IsZero() && now.Before(start) {
		return 0
	}
	if !end.IsZero() && !now.Before(end) {
		return 0
	}
	return cfg.TopupBonusPct
}

// topupBonusIdemKey 赠金流水幂等键：订单号派生哈希（订单号最长
// 可达 62 字符，直接拼后缀会超账本 64 字符上限）。
func topupBonusIdemKey(orderNo string) string {
	sum := sha256.Sum256([]byte(orderNo))
	return "topup-bonus:" + hex.EncodeToString(sum[:])[:48]
}

// ensureTopupBonusColumns 幂等建赠金快照列与手续费基点快照列（与
// ensureTvdbIDColumn 同口径：启动时 Bootstrap 建回，另在下单/回调/查单
// 入口懒建兜底——测试自建旧表、或启动 ensure 失败时不至于整面 500）。
// fee_bp_snapshot 可空：历史订单为 NULL，读侧按 fee_pct_snapshot*100
// 回退（旧整数百分比语义不变），新订单写精确基点（550 = 5.5%）。
// 存档见 deploy/migrations/20261211_topup_bonus.sql 与
// deploy/migrations/20261227_topup_fee_bp.sql，两处同步。
func (s *Server) ensureTopupBonusColumns(ctx context.Context) error {
	s.topupBonusColsMu.Lock()
	defer s.topupBonusColsMu.Unlock()
	if s.topupBonusColsOK {
		return nil
	}
	// 表尚不存在时不报错也不记成功：下游查询按原口径失败
	// （fail-closed 门禁的日志/状态码不变），表建好后下次再建列。
	var tableExists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT to_regclass('wallet_topup_orders') IS NOT NULL`).Scan(&tableExists); err != nil {
		return err
	}
	if !tableExists {
		return nil
	}
	if _, err := dbx.EnsureColumns(ctx, s.pool, "wallet_topup_orders",
		[]string{"bonus_pct_snapshot", "bonus_usd_fen", "fee_bp_snapshot"},
		`ALTER TABLE wallet_topup_orders
		 ADD COLUMN IF NOT EXISTS bonus_pct_snapshot bigint NOT NULL DEFAULT 0,
		 ADD COLUMN IF NOT EXISTS bonus_usd_fen bigint NOT NULL DEFAULT 0,
		 ADD COLUMN IF NOT EXISTS fee_bp_snapshot bigint`); err != nil {
		return err
	}
	s.topupBonusColsOK = true
	return nil
}

// newTopupOrderNo 对齐 _new_topup_order_no（WT 前缀）。
func newTopupOrderNo() string {
	id := newOrderID()
	return "WT" + id[2:]
}

// hTopupCreate POST /api/user/wallet/topup/orders
func (s *Server) hTopupCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	if err := s.ensureTopupBonusColumns(ctx); err != nil {
		s.log.Error("biz: topup bonus columns ensure failed", "err", err)
		writeInternalError(w, "topup_create_topup_bonus_columns_ensure_failed")
		return
	}
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	if full := s.fullUserByIDOpt(ctx, u.ID); full != nil {
		if herr := forbidSubAccount(full); herr != nil {
			writeDetail(w, herr.Status, herr.Detail)
			return
		}
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("amount_usd", 0, 16),
		defStrField("payment_method", "alipay", 0, -1),
		defStrField("idempotency_key", "", 0, 60),
	})
	if !ok {
		return
	}
	method, _ := fields["payment_method"].(string)
	idemKey, _ := fields["idempotency_key"].(string)
	idemKey = strings.TrimSpace(idemKey)
	// 法币三路固定；数字货币方式＝管理员在 crypto_pay_options
	// 里启用的「资产.网络」type（配置驱动，代码不写死币种）。
	isCrypto := false
	for _, opt := range s.cryptoPayOptions(ctx) {
		if opt.Type == method {
			isCrypto = true
			break
		}
	}
	if method != "alipay" && method != "wxpay" && method != "qqpay" && !isCrypto {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "payment_method"},
			msg: "不支持的支付方式",
			typ: "value_error"}})
		return
	}
	if allowed, _ := s.limiter.Check(fmt.Sprintf("wallet_topup_order:%d", u.ID), 10, 60); !allowed {
		writeDetail(w, http.StatusTooManyRequests, "下单过于频繁，请稍后再试")
		return
	}
	// 幂等回放（批 10 第 6 项）：带 idempotency_key 的重试先查原单——
	// 回放不是新下单，不走新建门禁（金额下限/待付上限只在新建路径查）；
	// 同键并发在创建段由 topupOrderFlight 合并为一次执行。
	var idemOrderNo string
	if idemKey != "" {
		idemOrderNo = "WT" + idemKey
		existing, err := s.topupOrderByNo(ctx, s.pool, idemOrderNo)
		if err != nil {
			writeInternalError(w, "topup_create_topup_order_by_no_failed")
			return
		}
		if existing != nil {
			if existing.UserID != u.ID {
				writeDetail(w, http.StatusBadRequest, "确认标识已被占用，请重新操作")
				return
			}
			writeJSON(w, http.StatusOK, topupOrderResponse(existing))
			return
		}
	}
	if !u.IsActive {
		writeDetail(w, http.StatusForbidden, "账号已被禁用，请联系管理员")
		return
	}
	cfg := s.walletConfig(ctx, s.pool)
	if !cfg.Enabled {
		writeDetail(w, http.StatusForbidden, "钱包功能暂未开启")
		return
	}
	gateway, pid, key, siteURL := s.payConfig(ctx)
	if isCrypto {
		// 数字货币走自建网关（EPUSDT/GM Pay），三键独立配置。
		gateway, pid, key = s.cryptoPayConfig(ctx)
	}
	if gateway == "" || pid == "" || key == "" {
		writeDetail(w, http.StatusServiceUnavailable, "支付通道未配置，请联系管理员")
		return
	}
	if method == "qqpay" &&
		strings.ToLower(strings.TrimSpace(s.ecfg(ctx, "payment_qqpay_enabled", "false"))) != "true" {
		writeDetail(w, http.StatusBadRequest, "QQ 钱包暂未开启，请选择其他支付方式")
		return
	}
	amountRaw, _ := fields["amount_usd"].(string)
	dollars, parseOK := ratParse(strings.TrimSpace(amountRaw))
	if !parseOK || dollars == nil {
		writeDetail(w, http.StatusBadRequest, "金额格式不正确")
		return
	}
	dollarsText := ratFormat(ratQuantize(dollars, 2), 2)
	if ratQuantize(dollars, 2).Cmp(dollars) != 0 {
		writeDetail(w, http.StatusBadRequest, "金额最多保留两位小数")
		return
	}
	amountUsdFen := ratToInt64(new(big.Rat).Mul(dollars, new(big.Rat).SetInt64(100)))
	if amountUsdFen < cfg.MinTopupAmount {
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("单次充值至少 $%s", fenToUSDText(cfg.MinTopupAmount)))
		return
	}
	if cfg.TopupMaxAmount > 0 && amountUsdFen > cfg.TopupMaxAmount {
		if isCrypto {
			writeDetail(w, http.StatusBadRequest,
				fmt.Sprintf("单笔充值不能超过 $%s", fenToUSDText(cfg.TopupMaxAmount)))
			return
		}
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("法币单笔充值不能超过 $%s", fenToUSDText(cfg.TopupMaxAmount)))
		return
	}
	// L-068：上限判定前先过期超期 pending 单——此前 pending
	// 永不过期、无取消入口，弃单攒满上限即永久 429 锁死
	// 充值（2026-12-11 站长实际发生）。过期只动仍 pending
	// 的行；已过期单迟到回调仍走 topupNotifyCore 入账
	// （其状态门只拦 paid/refunded/closed），资金不误伤。
	// 扫荡失败与计数失败同口径 fail-closed（L-066）。
	if expireMin := s.topupOrderExpireMinutes(ctx); expireMin > 0 {
		cutoff := shanghaiNowNaive().Add(-time.Duration(expireMin) * time.Minute)
		if _, err := s.pool.Exec(ctx,
			`UPDATE wallet_topup_orders SET status = 'expired'
			 WHERE user_id = $1 AND status = 'pending'
			   AND created_at < $2`, u.ID, cutoff); err != nil {
			s.log.Error("biz: expire stale topup orders failed", "err", err, "user_id", u.ID)
			writeInternalError(w, "topup_create_expire_stale_topup_orders_failed")
			return
		}
	}
	if maxPending := s.maxPendingOrders(ctx); maxPending > 0 {
		var pending int64
		if err := s.pool.QueryRow(ctx,
			`SELECT count(*) FROM wallet_topup_orders
			 WHERE user_id = $1 AND status = 'pending'`, u.ID).Scan(&pending); err != nil {
			// L-066：计数门禁 fail-closed，计数失败不得按 0 放行。
			s.log.Error("biz: pending topup order count failed", "err", err, "user_id", u.ID)
			writeInternalError(w, "topup_create_pending_topup_order_count_failed")
			return
		}
		if pending >= maxPending {
			writeDetail(w, http.StatusTooManyRequests,
				fmt.Sprintf("待支付订单过多（%d 笔），请先完成支付，或等旧订单过期后再下单", pending))
			return
		}
	}
	orderNo := newTopupOrderNo()
	if idemOrderNo != "" {
		// 幂等键派生单号（与 hPaySubscription 的 "WB"+key 同约定）：
		// 同键重试按单号查到原单回放；order_no 唯一索引兜底库外竞态。
		orderNo = idemOrderNo
	}
	var cnyFen, creditFen int64
	var rate, payURL string
	feeBp := int64(0)
	if isCrypto {
		// 数字货币免手续费（2026-12-06 用户亲令）：下单 money
		// 恒为充值美元额（两位小数）——USDT 与美元 1:1；其余
		// 资产由网关按下单时实时价折算并锁定币额，我方不自算
		// 币价。fee 快照记 0、rate 快照记 "1"；amount_cny_fen
		// 列复用作美元应付额快照，notify 按此逐分对账（不按
		// 币额对账）。type 即订单的「资产.网络」配置值，统一
		// 拼装、无币种专属分支；走网关 EPay 兼容面 submit.php，
		// 签名与回调验签共用 yipaySign/yipayVerify 唯一实现，
		// 只是换网关 key。
		cnyFen = amountUsdFen
		creditFen = amountUsdFen
		rate = "1"
		feeBp = 0
		payURL = buildPayURL(gateway, [][2]string{
			{"pid", pid}, {"type", method}, {"out_trade_no", orderNo},
			{"notify_url", siteURL + "/api/user/wallet/topup/notify/crypto"},
			{"return_url", siteURL + "/wallet?topup=1"},
			{"name", "钱包充值"}, {"money", fenToYuanText(cnyFen)},
		}, key)
	} else {
		var err error
		rate, err = s.topupEffectiveRate(ctx, s.pool)
		if err != nil {
			writeInternalError(w, "topup_create_topup_effective_rate_failed")
			return
		}
		// 按本次下单的支付方式取费率：渠道专属配置优先，未配置回退
		// 全局 wallet_topup_fee_pct（基点整数，5.5% = 550bp）。
		feeBp = cfg.topupFeeBpFor(method, false)
		var cerr error
		cnyFen, _, creditFen, cerr = computeTopupBp(amountUsdFen, rate, feeBp)
		if cerr != nil {
			if we, isWE := cerr.(*walletErr); isWE {
				writeDetailCode(w, http.StatusBadRequest, we.msg, we.code)
				return
			}
			writeInternalError(w, "topup_create_compute_topup_failed")
			return
		}
		payURL = buildPayURL(gateway, [][2]string{
			{"pid", pid}, {"type", method}, {"out_trade_no", orderNo},
			{"notify_url", siteURL + "/api/user/wallet/topup/notify"},
			{"return_url", siteURL + "/wallet?topup=1"},
			{"name", "钱包充值"}, {"money", fenToYuanText(cnyFen)},
		}, key)
	}
	// 旧整数快照列保留兼容（整数费率精确、小数费率四舍五入近似），
	// 权威精确值写 fee_bp_snapshot（基点）。
	feeSnapshot := legacyFeePctSnapshot(feeBp)
	cnyText := fenToYuanText(cnyFen)
	now := shanghaiNowNaive()
	// 赠金下单快照（活动窗口按下单时刻判定，付款时按快照发）。
	bonusPct := topupBonusActivePct(cfg, now)
	bonusFen := topupBonusFen(amountUsdFen, bonusPct)
	if idemKey != "" {
		// 同键并发合并为一次创建（批 10 第 6 项）：首个请求建单，
		// 后到的共享同一结果；任一时刻库里同键只有一单。
		v, ferr, _ := s.topupOrderFlight.Do(
			fmt.Sprintf("topup-order:%d:%s", u.ID, idemKey),
			func() (any, error) {
				return s.createTopupOrderOrReplay(ctx, u.ID, orderNo,
					amountUsdFen, cnyFen, creditFen, rate, feeSnapshot, feeBp,
					bonusPct, bonusFen, method, payURL, now)
			})
		if ferr != nil {
			if errors.Is(ferr, errTopupIdemKeyTaken) {
				writeDetail(w, http.StatusBadRequest, "确认标识已被占用，请重新操作")
				return
			}
			s.log.Error("biz: topup order create failed", "err", ferr, "user_id", u.ID)
			writeInternalError(w, "topup_create_topup_order_create_failed")
			return
		}
		writeJSON(w, http.StatusOK, v.(*PyObj))
		return
	}
	_, err := s.pool.Exec(ctx,
		`INSERT INTO wallet_topup_orders
		 (order_no, user_id, amount_usd_fen, amount_cny_fen,
		  credit_usd_fen, rate_snapshot, fee_pct_snapshot, fee_bp_snapshot,
		  bonus_pct_snapshot, bonus_usd_fen,
		  payment_method, status, payment_url, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6::numeric, $7, $8, $9, $10,
		  $11, 'pending', $12, $13)`,
		orderNo, u.ID, amountUsdFen, cnyFen, creditFen, rate,
		feeSnapshot, feeBp, bonusPct, bonusFen, method, payURL, now)
	if err != nil {
		writeInternalError(w, "topup_create_insert_wallet_topup_orders_failed")
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("order_no", orderNo)
	out.Set("amount_usd", dollarsText)
	out.Set("amount_usd_fen", amountUsdFen)
	out.Set("amount_cny", cnyText)
	out.Set("amount_cny_fen", cnyFen)
	out.Set("credit_usd", fenToYuanText(creditFen))
	out.Set("bonus_pct", bonusPct)
	out.Set("bonus_usd", fenToYuanText(bonusFen))
	out.Set("bonus_usd_fen", bonusFen)
	out.Set("rate", decNormalizeF(rate))
	out.Set("fee_pct", feeBpJSON(feeBp))
	out.Set("fee_bp", feeBp)
	out.Set("pay_url", payURL)
	out.Set("message", "订单已创建，正在跳转支付")
	writeJSON(w, http.StatusOK, out)
}

// fenToYuanText 是 fen/100 的两位小数文本（f"{Decimal(fen)/100:.2f}"）。
func fenToYuanText(fen int64) string {
	return ratFormat(new(big.Rat).SetFrac64(fen, 100), 2)
}

// ---------- 充值回调 ----------

type topupOrderRow struct {
	ID             int64
	OrderNo        string
	UserID         int64
	AmountUsdFen   int64
	AmountCnyFen   int64
	CreditUsdFen   int64
	Status         string
	PaymentMethod  string
	RateSnapshot   string
	FeePctSnapshot int64
	// FeeBpSnapshot 是手续费权威快照（基点）：新订单取 fee_bp_snapshot；
	// 历史订单该列为 NULL，回退 fee_pct_snapshot*100（旧整数语义）。
	FeeBpSnapshot int64
	BonusPct      int64
	BonusUsdFen   int64
	PaymentURL    string
}

func (s *Server) topupOrderByNo(ctx context.Context, q bizcfg.Querier, orderNo string) (*topupOrderRow, error) {
	o := &topupOrderRow{}
	// status 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
	var status *string
	var method *string
	var rateSnap *string
	var feePct *int64
	var feeBp *int64
	var bonusPct *int64
	var bonusFen *int64
	var payURL *string
	err := q.QueryRow(ctx,
		`SELECT id, order_no, user_id, amount_usd_fen, amount_cny_fen,
		 credit_usd_fen, status, payment_method, rate_snapshot,
		 fee_pct_snapshot, fee_bp_snapshot, COALESCE(bonus_pct_snapshot, 0),
		 COALESCE(bonus_usd_fen, 0), payment_url FROM wallet_topup_orders
		 WHERE order_no = $1`, orderNo).Scan(&o.ID, &o.OrderNo, &o.UserID,
		&o.AmountUsdFen, &o.AmountCnyFen, &o.CreditUsdFen, &status, &method,
		&rateSnap, &feePct, &feeBp, &bonusPct, &bonusFen, &payURL)
	if status != nil {
		o.Status = *status
	}
	if method != nil {
		o.PaymentMethod = *method
	}
	if rateSnap != nil {
		o.RateSnapshot = *rateSnap
	}
	if feePct != nil {
		o.FeePctSnapshot = *feePct
	}
	if feeBp != nil {
		o.FeeBpSnapshot = *feeBp
	} else {
		// 历史订单（无基点列）：旧整数百分比 × 100 还原为基点。
		o.FeeBpSnapshot = o.FeePctSnapshot * 100
	}
	if bonusPct != nil {
		o.BonusPct = *bonusPct
	}
	if bonusFen != nil {
		o.BonusUsdFen = *bonusFen
	}
	if payURL != nil {
		o.PaymentURL = *payURL
	}
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return o, nil
}

// errTopupIdemKeyTaken：充值幂等键已被另一用户占用（与
// hPaySubscription 的 "确认标识已被占用" 同口径）。
var errTopupIdemKeyTaken = errors.New("topup idempotency key taken by another user")

// topupOrderResponse 把充值订单行拼成 hTopupCreate 的成功响应体
// （新建与回放共用同一形态，字段与新建路径逐项一致）。
func topupOrderResponse(o *topupOrderRow) *PyObj {
	out := newPyObj()
	out.Set("ok", true)
	out.Set("order_no", o.OrderNo)
	out.Set("amount_usd", fenToYuanText(o.AmountUsdFen))
	out.Set("amount_usd_fen", o.AmountUsdFen)
	out.Set("amount_cny", fenToYuanText(o.AmountCnyFen))
	out.Set("amount_cny_fen", o.AmountCnyFen)
	out.Set("credit_usd", fenToYuanText(o.CreditUsdFen))
	out.Set("bonus_pct", o.BonusPct)
	out.Set("bonus_usd", fenToYuanText(o.BonusUsdFen))
	out.Set("bonus_usd_fen", o.BonusUsdFen)
	out.Set("rate", decNormalizeF(o.RateSnapshot))
	out.Set("fee_pct", feeBpJSON(o.FeeBpSnapshot))
	out.Set("fee_bp", o.FeeBpSnapshot)
	out.Set("pay_url", o.PaymentURL)
	out.Set("message", "订单已创建，正在跳转支付")
	return out
}

// createTopupOrderOrReplay 是充值下单的幂等创建段（批 10 第 6 项）：
// 同一用户同一 idempotency_key 只建一单。orderNo 由 key 派生
// （"WT"+key，与 hPaySubscription 的 "WB"+key 同约定），先按
// orderNo 查已存在订单、命中则回放原单，未命中才 INSERT。
// order_no 在库里有唯一索引（ix_wallet_topup_orders_order_no）：
// 同键并发在进程内由 topupOrderFlight 合并为一次执行；库外竞态
// （多进程/重试）撞唯一冲突时重查回放，不把 500 抛给客户端。
func (s *Server) createTopupOrderOrReplay(ctx context.Context, userID int64,
	orderNo string, amountUsdFen, cnyFen, creditFen int64, rate string,
	feePct, feeBp, bonusPct, bonusFen int64, method, payURL string,
	now time.Time) (*PyObj, error) {
	existing, err := s.topupOrderByNo(ctx, s.pool, orderNo)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.UserID != userID {
			return nil, errTopupIdemKeyTaken
		}
		return topupOrderResponse(existing), nil
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO wallet_topup_orders
		 (order_no, user_id, amount_usd_fen, amount_cny_fen,
		  credit_usd_fen, rate_snapshot, fee_pct_snapshot, fee_bp_snapshot,
		  bonus_pct_snapshot, bonus_usd_fen,
		  payment_method, status, payment_url, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6::numeric, $7, $8, $9, $10,
		  $11, 'pending', $12, $13)`,
		orderNo, userID, amountUsdFen, cnyFen, creditFen, rate,
		feePct, feeBp, bonusPct, bonusFen, method, payURL, now)
	if err != nil {
		if isUniqueViolation(err, nil) {
			existing, err2 := s.topupOrderByNo(ctx, s.pool, orderNo)
			if err2 == nil && existing != nil {
				if existing.UserID != userID {
					return nil, errTopupIdemKeyTaken
				}
				return topupOrderResponse(existing), nil
			}
		}
		return nil, err
	}
	return topupOrderResponse(&topupOrderRow{
		OrderNo: orderNo, UserID: userID,
		AmountUsdFen: amountUsdFen, AmountCnyFen: cnyFen,
		CreditUsdFen: creditFen, Status: "pending",
		PaymentMethod: method, RateSnapshot: rate,
		FeePctSnapshot: feePct, FeeBpSnapshot: feeBp, BonusPct: bonusPct,
		BonusUsdFen: bonusFen, PaymentURL: payURL,
	}), nil
}

// hTopupNotify GET+POST /api/user/wallet/topup/notify
func (s *Server) hTopupNotify(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	_, _, key, _ := s.payConfig(r.Context())
	s.topupNotifyHandle(w, r, key, false)
}

// hTopupNotifyCrypto GET+POST /api/user/wallet/topup/notify/crypto：
// 数字货币网关回调入口，验签换网关 key，入账与幂等仍走
// topupNotifyCore（viaCrypto=true 时核心强制订单通道为数字
// 货币，防跨通道回调串单）。
func (s *Server) hTopupNotifyCrypto(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	_, _, key := s.cryptoPayConfig(r.Context())
	s.topupNotifyHandle(w, r, key, true)
}

func (s *Server) topupNotifyHandle(w http.ResponseWriter, r *http.Request, key string, viaCrypto bool) {
	ctx := r.Context()
	raw := collectNotifyParams(r)
	orderID := safeOrderID(raw["out_trade_no"])
	s.paymentLog(ctx, slog.LevelInfo, "充值回调到达",
		"order_id", orderID, "trade_status", raw["trade_status"],
		"via_crypto", viaCrypto)
	if key == "" {
		s.paymentLog(ctx, slog.LevelError, "充值回调拒绝：支付未配置",
			"order_id", orderID, "via_crypto", viaCrypto)
		writePlain(w, "fail")
		return
	}
	if !yipayVerify(raw, key) {
		s.paymentLog(ctx, slog.LevelWarn, "充值回调验签失败",
			"order_id", orderID, "via_crypto", viaCrypto)
		writePlain(w, "fail")
		return
	}
	tradeStatus := raw["trade_status"]
	if tradeStatus != "TRADE_SUCCESS" && tradeStatus != "TRADE_FINISHED" {
		s.paymentLog(ctx, slog.LevelInfo, "充值回调非成功状态，忽略",
			"order_id", orderID, "trade_status", tradeStatus,
			"via_crypto", viaCrypto)
		writePlain(w, "success")
		return
	}
	reply, pending := s.topupNotifyCore(ctx, raw, viaCrypto)
	s.sendFulfillNotifications(ctx, pending)
	writePlain(w, reply)
}

// topupNotifyCore 对齐 _topup_notify_core（整核失败回 fail）。
// viaCrypto 标记回调入口：订单通道必须与入口一致（数字货币单
// 只能从数字货币入口凭网关 key 验签入账，法币单反之），不
// 一致直接 fail，防跨通道串单。验额口径不变：回调 money 必须
// 与订单快照逐分相等（法币＝amount_cny_fen 的人民币额；数字
// 货币＝同列存的美元应付额快照——下单 money 恒为美元额，
// 网关折算的币额不进对账）。
func (s *Server) topupNotifyCore(ctx context.Context, raw map[string]string, viaCrypto bool) (string, []pendingNotify) {
	if err := s.ensureTopupBonusColumns(ctx); err != nil {
		s.log.Error("充值回调赠金列自愈失败", "error", err)
		return "fail", nil
	}
	outTradeNo := raw["out_trade_no"]
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		s.paymentLog(ctx, slog.LevelError, "充值回调开事务失败",
			"order_id", safeOrderID(outTradeNo), "via_crypto", viaCrypto,
			"error", err)
		return "fail", nil
	}
	defer tx.Rollback(ctx)
	order, err := s.topupOrderByNo(ctx, tx, outTradeNo)
	if err != nil {
		s.paymentLog(ctx, slog.LevelError, "充值回调订单查询失败",
			"order_id", safeOrderID(outTradeNo), "via_crypto", viaCrypto,
			"error", err)
		return "fail", nil
	}
	if order == nil {
		s.paymentLog(ctx, slog.LevelWarn, "充值回调订单不存在",
			"order_id", safeOrderID(outTradeNo), "via_crypto", viaCrypto)
		return "fail", nil
	}
	if isCryptoPayMethod(order.PaymentMethod) != viaCrypto {
		s.paymentLog(ctx, slog.LevelWarn, "充值回调通道不符拒绝入账",
			"order_id", order.OrderNo, "user_id", order.UserID,
			"payment_method", order.PaymentMethod, "via_crypto", viaCrypto)
		return "fail", nil
	}
	expected := fenToYuanText(order.AmountCnyFen)
	// 批 9a H4（钱包侧一半）：回调缺 money 字段时拒绝入账并记错，
	// 不得跳过金额校验照常发货。
	reported := notifyAmount(raw["money"])
	if reported == nil {
		s.paymentLog(ctx, slog.LevelError, "充值回调缺金额拒绝入账",
			"order_no", order.OrderNo, "user_id", order.UserID)
		return "fail", nil
	}
	if *reported != expected {
		s.paymentLog(ctx, slog.LevelWarn, "充值回调金额不符拒绝入账",
			"order_no", order.OrderNo, "user_id", order.UserID,
			"expected", expected, "reported", *reported)
		return "fail", nil
	}
	if order.Status == "paid" || order.Status == "refunded" || order.Status == "closed" {
		s.paymentLog(ctx, slog.LevelInfo, "充值回调重复到达（订单已处理）",
			"order_id", order.OrderNo, "user_id", order.UserID,
			"status", order.Status)
		return "success", nil
	}
	now := shanghaiNowNaive()
	tag, err := tx.Exec(ctx,
		`UPDATE wallet_topup_orders SET status = 'paid', paid_at = $2
		 WHERE id = $1 AND status NOT IN ('paid', 'refunded', 'closed')`,
		order.ID, now)
	if err != nil {
		s.paymentLog(ctx, slog.LevelError, "充值回调抢单失败",
			"order_id", order.OrderNo, "user_id", order.UserID, "error", err)
		return "fail", nil
	}
	if tag.RowsAffected() == 0 {
		s.paymentLog(ctx, slog.LevelInfo, "充值回调并发重复（他路已入账）",
			"order_id", order.OrderNo, "user_id", order.UserID)
		return "success", nil
	}
	tradeNo := raw["trade_no"]
	var tradePtr *string
	if tradeNo != "" {
		tradePtr = &tradeNo
	}
	if _, err := tx.Exec(ctx,
		`UPDATE wallet_topup_orders SET trade_no = $2 WHERE id = $1`,
		order.ID, tradePtr); err != nil {
		s.paymentLog(ctx, slog.LevelError, "充值回调写交易号失败",
			"order_id", order.OrderNo, "user_id", order.UserID, "error", err)
		return "fail", nil
	}
	var userExists bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM web_users WHERE id = $1)`,
		order.UserID).Scan(&userExists); err != nil {
		s.paymentLog(ctx, slog.LevelError, "充值回调用户查询失败",
			"order_id", order.OrderNo, "user_id", order.UserID, "error", err)
		return "fail", nil
	}
	if !userExists {
		s.paymentLog(ctx, slog.LevelError, "充值回调用户不存在拒绝入账",
			"order_id", order.OrderNo, "user_id", order.UserID)
		return "fail", nil
	}
	creditText := fenToYuanText(order.CreditUsdFen)
	refID := order.OrderNo
	note := "在线充值"
	if _, _, err := s.walletCreditFull(ctx, tx, order.UserID, creditText,
		"recharge", &refID, &note, nil, order.OrderNo); err != nil {
		s.paymentLog(ctx, slog.LevelError, "充值回调本金入账失败",
			"order_id", order.OrderNo, "user_id", order.UserID,
			"credit_usd_fen", order.CreditUsdFen, "error", err)
		return "fail", nil
	}
	// 赠金按订单快照发（与本金同事务：同成同败；独立流水
	// kind=topup_bonus＋派生幂等键，回调重放由订单状态门与
	// 账本幂等双重防重）。
	bonusText := ""
	if order.BonusUsdFen > 0 {
		bonusText = fenToYuanText(order.BonusUsdFen)
		bonusNote := fmt.Sprintf("充值赠金 %d%%", order.BonusPct)
		if _, _, err := s.walletCreditFull(ctx, tx, order.UserID, bonusText,
			"topup_bonus", &refID, &bonusNote, nil,
			topupBonusIdemKey(order.OrderNo)); err != nil {
			s.paymentLog(ctx, slog.LevelError, "充值回调赠金入账失败",
				"order_id", order.OrderNo, "user_id", order.UserID,
				"bonus_usd_fen", order.BonusUsdFen, "error", err)
			return "fail", nil
		}
	}
	paidDesc := fmt.Sprintf("实付 ¥%s", expected)
	if isCryptoPayMethod(order.PaymentMethod) {
		asset, _, _ := strings.Cut(order.PaymentMethod, ".")
		paidDesc = fmt.Sprintf("实付 $%s · %s", expected, cryptoAssetLabel(asset))
	}
	arriveText := fmt.Sprintf("充值已到账：余额增加 $%s（%s）。", creditText, paidDesc)
	if bonusText != "" {
		arriveText = fmt.Sprintf(
			"充值已到账：余额增加 $%s（本金 $%s＋赠金 $%s，%s）。",
			fenToYuanText(order.CreditUsdFen+order.BonusUsdFen),
			creditText, bonusText, paidDesc)
	}
	pending := []pendingNotify{{
		EventType: "economy.wallet_topup_success",
		UserID:    order.UserID,
		Title:     "💰 充值到账",
		Content:   arriveText,
	}}
	if _, err := tx.Exec(ctx, `SAVEPOINT sp_topup_rebate`); err != nil {
		s.paymentLog(ctx, slog.LevelError, "充值回调返利保存点失败",
			"order_id", order.OrderNo, "user_id", order.UserID, "error", err)
		return "fail", nil
	}
	paidText := fenToYuanText(order.AmountUsdFen)
	accrual, rerr := s.recordPaymentRebate(ctx, tx, order.UserID,
		rebateSourceTopup, order.OrderNo, paidText)
	if rerr != nil {
		_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_topup_rebate`)
		// 批 9a H8：返利计提失败落持久化失败表（可重试），并记
		// Error 日志；钱已到账、返利不补记的状态不得再只剩一条
		// 站内通知。落表失败本身也记错（不挡充值成功返回）。
		if ferr := s.recordRebateFailure(ctx, tx, rebateSourceTopup,
			order.OrderNo, order.UserID, paidText, rerr); ferr != nil {
			s.log.Error("返利失败落表失败",
				"order_no", order.OrderNo, "user_id", order.UserID,
				"error", ferr)
		}
		s.log.Error("返利计提失败",
			"order_no", order.OrderNo, "user_id", order.UserID,
			"source", rebateSourceTopup, "error", rerr)
		pending = append(pending, pendingNotify{
			EventType: notify.EventFulfillPartial,
			UserID:    order.UserID,
			Title:     "⚠️ 充值成功，邀请返利计提失败",
			Content: fmt.Sprintf("订单 %s 的充值已到账，"+
				"但邀请返利计提失败，请联系客服补发。", order.OrderNo),
		})
	} else {
		_, _ = tx.Exec(ctx, `RELEASE SAVEPOINT sp_topup_rebate`)
		if accrual != nil && accrual.Status == "credited" {
			pending = append(pending, pendingNotify{
				EventType: "economy.invite_rebate",
				UserID:    accrual.InviterID,
				Title:     "💰 邀请返利到账",
				Content: fmt.Sprintf("好友充值 $%s，返利 $%s 已存入你的钱包余额。",
					decMoney2(accrual.PaidAmount), decMoney2(accrual.RebateAmount)),
			})
		}
	}
	if err := tx.Commit(ctx); err != nil {
		s.paymentLog(ctx, slog.LevelError, "充值回调提交失败",
			"order_id", order.OrderNo, "user_id", order.UserID, "error", err)
		return "fail", nil
	}
	s.paymentLog(ctx, slog.LevelInfo, "充值回调入账完成",
		"order_id", order.OrderNo, "user_id", order.UserID,
		"payment_method", order.PaymentMethod,
		"credit_usd_fen", order.CreditUsdFen,
		"bonus_usd_fen", order.BonusUsdFen)
	return "success", pending
}

// ---------- 返利失败持久化表＋重试队列（批 9a，§4 H8） ----------

// rebateFailuresDDL 是 rebate_failures 表的建表口径（与
// deploy/migrations/20261210_rebate_failures.sql 存档逐字一致）：
// 返利计提失败时落 pending 行（source/source_ref 幂等唯一），
// 重试成功改 resolved、超 10 次改 dead。仓内无迁移运行器，
// 新表靠 ensureRebateFailureTable 自愈（与
// ensureLibrarySettingsTable 同口径）。
const rebateFailuresDDL = `CREATE TABLE IF NOT EXISTS rebate_failures (
	id bigserial PRIMARY KEY,
	source text NOT NULL,
	source_ref text NOT NULL,
	payer_id bigint NOT NULL,
	inviter_id bigint,
	paid_amount numeric,
	error text NOT NULL DEFAULT '',
	status text NOT NULL DEFAULT 'pending',
	attempts int NOT NULL DEFAULT 0,
	created_at timestamp,
	updated_at timestamp,
	resolved_at timestamp);
CREATE UNIQUE INDEX IF NOT EXISTS idx_rebate_failures_pending_unique
	ON rebate_failures (source, source_ref) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_rebate_failures_status
	ON rebate_failures (status, id);`

// ensureRebateFailureTable 幂等建 rebate_failures 表及索引。
func (s *Server) ensureRebateFailureTable(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, rebateFailuresDDL)
	return err
}

// ensureRebateFailureTableQ 是 ensureRebateFailureTable 的事务版
// （调用方事务内建表，如充值回调的返利失败落表路径）。
func (s *Server) ensureRebateFailureTableQ(ctx context.Context, q bizcfg.Querier) error {
	_, err := q.Exec(ctx, rebateFailuresDDL)
	return err
}

// recordRebateFailure 把一次返利计提失败落持久化失败表（pending，
// 同 source/source_ref 重复失败只更新原因与时间，不重复建行）。
// inviter_id 尽力从邀请记录反查，查不到落 NULL。由调用方事务提交。
func (s *Server) recordRebateFailure(ctx context.Context, tx pgx.Tx,
	source, sourceRef string, payerID int64, paidAmount string, recErr error) error {
	if err := s.ensureRebateFailureTableQ(ctx, tx); err != nil {
		return err
	}
	var inviterID *int64
	_ = tx.QueryRow(ctx,
		`SELECT inviter_id FROM invitation_records WHERE invitee_id = $1 LIMIT 1`,
		payerID).Scan(&inviterID)
	errText := ""
	if recErr != nil {
		errText = recErr.Error()
	}
	now := shanghaiNowNaive()
	_, err := tx.Exec(ctx,
		`INSERT INTO rebate_failures
		 (source, source_ref, payer_id, inviter_id, paid_amount, error,
		  status, attempts, created_at, updated_at)
		 VALUES ($1, $2, $3, $4, $5::numeric, $6, 'pending', 0, $7, $7)
		 ON CONFLICT (source, source_ref) WHERE status = 'pending'
		 DO UPDATE SET error = EXCLUDED.error,
		  paid_amount = EXCLUDED.paid_amount,
		  inviter_id = COALESCE(EXCLUDED.inviter_id, rebate_failures.inviter_id),
		  updated_at = EXCLUDED.updated_at`,
		source, sourceRef, payerID, inviterID, paidAmount, errText, now)
	return err
}

// rebateFailureMaxAttempts 是单条返利失败行的重试上限，超限改 dead
// （不再自动重放，待人工处理）。
const rebateFailureMaxAttempts = 10

// retryRebateFailures 重放 pending 的返利失败行：逐行开独立事务
// 重跑 recordPaymentRebate，成功（或确认无返利可计提）改 resolved，
// 仍失败则 attempts+1 并更新原因，超上限改 dead。返回
// （resolved 数，仍失败数，错误）。
func (s *Server) retryRebateFailures(ctx context.Context, limit int64) (resolved, failed int64, err error) {
	if limit < 1 {
		limit = 1
	}
	if limit > 1000 {
		limit = 1000
	}
	if err := s.ensureRebateFailureTable(ctx); err != nil {
		return 0, 0, err
	}
	rows, err := s.pool.Query(ctx,
		`SELECT id, source, source_ref, payer_id,
		  COALESCE(paid_amount::text, '0.00')
		 FROM rebate_failures WHERE status = 'pending'
		 ORDER BY id ASC LIMIT $1`, limit)
	if err != nil {
		return 0, 0, err
	}
	type failureRow struct {
		id         int64
		source     string
		sourceRef  string
		payerID    int64
		paidAmount string
	}
	var items []failureRow
	for rows.Next() {
		var item failureRow
		if err := rows.Scan(&item.id, &item.source, &item.sourceRef,
			&item.payerID, &item.paidAmount); err != nil {
			rows.Close()
			return resolved, failed, err
		}
		items = append(items, item)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return resolved, failed, err
	}
	for _, item := range items {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			failed++
			s.log.Error("返利失败重试开事务失败",
				"failure_id", item.id, "source_ref", item.sourceRef, "error", err)
			continue
		}
		_, rerr := s.recordPaymentRebate(ctx, tx, item.payerID,
			item.source, item.sourceRef, item.paidAmount)
		if rerr != nil {
			_ = tx.Rollback(ctx)
			failed++
			now := shanghaiNowNaive()
			if _, uerr := s.pool.Exec(ctx,
				`UPDATE rebate_failures
				 SET attempts = attempts + 1, error = $2, updated_at = $3,
				  status = CASE WHEN attempts + 1 >= $4 THEN 'dead' ELSE status END
				 WHERE id = $1`,
				item.id, rerr.Error(), now, rebateFailureMaxAttempts); uerr != nil {
				s.log.Error("返利失败重试计数更新失败",
					"failure_id", item.id, "error", uerr)
			}
			s.log.Error("返利失败重试仍失败",
				"failure_id", item.id, "source_ref", item.sourceRef,
				"error", rerr)
			continue
		}
		now := shanghaiNowNaive()
		if _, err := tx.Exec(ctx,
			`UPDATE rebate_failures
			 SET status = 'resolved', resolved_at = $2, updated_at = $2
			 WHERE id = $1`, item.id, now); err != nil {
			_ = tx.Rollback(ctx)
			failed++
			s.log.Error("返利失败重试标记失败",
				"failure_id", item.id, "error", err)
			continue
		}
		if err := tx.Commit(ctx); err != nil {
			failed++
			s.log.Error("返利失败重试提交失败",
				"failure_id", item.id, "error", err)
			continue
		}
		resolved++
	}
	return resolved, failed, nil
}

// ---------- 余额买订阅 ----------

// paySubReplayResponse 对齐 _pay_subscription_core 的回放响应。
func (s *Server) paySubReplayResponse(ctx context.Context, q bizcfg.Querier,
	order *subOrderRow) (*PyObj, error) {
	balance, err := s.walletBalance(ctx, q, order.UserID)
	if err != nil {
		return nil, err
	}
	var endPtr *time.Time
	if order.SubscriptionID != nil {
		sub, err := s.subByIDQ(ctx, q, *order.SubscriptionID)
		if err == nil && sub != nil {
			endPtr = sub.EndDate
		}
	}
	itemName := ""
	if order.ItemName != nil {
		itemName = *order.ItemName
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("replayed", true)
	out.Set("order_id", order.OrderID)
	out.Set("plan_name", itemName)
	out.Set("paid_amount", decMoney2(order.Amount))
	out.Set("list_price", decMoney2(strPtrVal(order.ListPrice)))
	out.Set("discount_amount", decMoney2(strPtrVal(order.DiscountAmount)))
	out.Set("balance_after", decMoney2(balance))
	out.Set("subscription_id", intPtrOrNil(order.SubscriptionID))
	out.Set("end_date", pyISOPtr(endPtr))
	return out, nil
}

// subByIDQ 按 id 查订阅行（q 版）。
func (s *Server) subByIDQ(ctx context.Context, q bizcfg.Querier, id int64) (*subRow, error) {
	row := q.QueryRow(ctx, `SELECT `+subCols+` FROM user_subscriptions WHERE id = $1`, id)
	sub, err := scanSub(row)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return sub, err
}

// hPaySubscription POST /api/user/wallet/pay-subscription
func (s *Server) hPaySubscription(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "pay_subscription_user_lookup_failed")
		return
	}
	if herr := forbidSubAccount(full); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		{Name: "plan_id", Kind: KindInt},
		intField("months", 0, true),
		defStrField("coupon_code", "", 0, 64),
		defStrField("line_category", "", 0, 80),
		strField("idempotency_key", 1, 60),
	})
	if !ok {
		return
	}
	planID, _ := fields["plan_id"].(int64)
	if planID <= 0 {
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "plan_id"},
			msg: "Input should be greater than 0", typ: "greater_than"}})
		return
	}
	months, _ := fields["months"].(int64)
	if months < 0 || months > 12 {
		typ := "less_than_equal"
		msg := "Input should be less than or equal to 12"
		if months < 0 {
			typ = "greater_than_equal"
			msg = "Input should be greater than or equal to 0"
		}
		writeFieldErrors(w, []fieldError{{loc: []any{"body", "months"}, msg: msg, typ: typ}})
		return
	}
	if allowed, _ := s.limiter.Check(fmt.Sprintf("wallet_pay_sub:%d", u.ID), 10, 60); !allowed {
		writeDetail(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
		return
	}
	couponCode, _ := fields["coupon_code"].(string)
	idemRaw, _ := fields["idempotency_key"].(string)
	// 线路权益分开：下单所选大类（没带则继承现行订阅/缺省国际）。
	_ = s.ensureLineCategoryColumns(ctx)
	lineCategory, lineErr := s.resolvePurchaseLineCategory(ctx, u.ID,
		fields["line_category"].(string))
	if lineErr != "" {
		writeDetail(w, http.StatusBadRequest, lineErr)
		return
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "pay_subscription_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	cfg := s.walletConfig(ctx, tx)
	if !cfg.Enabled {
		writeDetail(w, http.StatusForbidden, "钱包功能暂未开启")
		return
	}
	if !full.IsActive {
		writeDetail(w, http.StatusForbidden, "账号已被禁用，请联系管理员")
		return
	}
	key := strings.TrimSpace(idemRaw)
	orderID := "WB" + key
	existing, err := s.subOrderByOrderID(ctx, tx, orderID)
	if err != nil {
		writeInternalError(w, "pay_subscription_sub_order_by_order_id_failed")
		return
	}
	if existing != nil {
		if existing.UserID != u.ID {
			writeDetail(w, http.StatusBadRequest, "确认标识已被占用，请重新操作")
			return
		}
		out, err := s.paySubReplayResponse(ctx, tx, existing)
		if err != nil {
			writeInternalError(w, "pay_subscription_pay_sub_replay_response_failed")
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	plan, err := s.planByIDQ(ctx, tx, planID)
	if err != nil || plan == nil || !plan.IsActive {
		writeDetail(w, http.StatusNotFound, "套餐不存在")
		return
	}
	price, perr := s.pricePurchaseFull(ctx, u.ID, plan, couponCode, months, lineCategory)
	if perr != nil {
		writeDetail(w, perr.Status, perr.Detail)
		return
	}
	// 展示名按线路大类：国内直连落「移动直连版 / 移动家庭版」
	// （与前端 planDisplayName 同口径），国际线路保持套餐原名。
	displayName := planDisplayName(plan.Name, lineCategory, plan.Entitlements)
	balanceText, err := s.walletBalance(ctx, tx, u.ID)
	if err != nil {
		writeInternalError(w, "pay_subscription_wallet_balance_failed")
		return
	}
	paidRat, _ := ratParse(price.PayableAmount)
	balRat, _ := ratParse(balanceText)
	if paidRat != nil && balRat != nil && paidRat.Cmp(balRat) > 0 {
		shortfall := ratFormat(ratQuantize(
			new(big.Rat).Sub(paidRat, balRat), 2), 2)
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("钱包余额不足，还差 $%s，请先充值或更换套餐", shortfall))
		return
	}
	var debitEntry *walletLedgerRow
	if paidRat != nil && paidRat.Sign() > 0 {
		note := fmt.Sprintf("余额购买订阅「%s」", displayName)
		ref := orderID
		entry, _, derr := s.walletDebitFull(ctx, tx, u.ID, price.PayableAmount,
			"subscription_purchase", &ref, &note, nil, key, false)
		if derr != nil {
			if derr == errWalletTxDead {
				// 并发同键已落账：整事务回滚后按订单回放（Python 靠
				// _apply 回放语义继续，这里等价收口）。
				tx.Rollback(ctx)
				again, _ := s.subOrderByOrderID(ctx, s.pool, orderID)
				if again != nil && again.UserID == u.ID {
					out, err := s.paySubReplayResponse(ctx, s.pool, again)
					if err == nil {
						writeJSON(w, http.StatusOK, out)
						return
					}
				}
				writeInternalError(w, "pay_subscription_dead_tx_replay_failed")
				return
			}
			if we, isWE := derr.(*walletErr); isWE {
				writeDetailCode(w, http.StatusBadRequest, we.msg, we.code)
				return
			}
			writeInternalError(w, "pay_subscription_wallet_debit_failed")
			return
		}
		debitEntry = entry
	}
	now := shanghaiNowNaive()
	itemName := displayName
	payMethod := "wallet"
	order := &subOrderRow{
		OrderID:        orderID,
		UserID:         u.ID,
		PlanID:         plan.ID,
		ItemName:       &itemName,
		Amount:         price.PayableAmount,
		ListPrice:      &price.ListPrice,
		DiscountAmount: &price.DiscountAmount,
		PaymentMethod:  &payMethod,
		Status:         "pending",
		DaysGranted:    &price.Days,
	}
	err = tx.QueryRow(ctx,
		`INSERT INTO subscription_orders
		 (order_id, user_id, plan_id, item_name, amount, list_price,
		  discount_amount, payment_method, status, days_granted, created_at)
		 VALUES ($1, $2, $3, $4, $5::numeric, $6::numeric, $7::numeric,
		  'wallet', 'pending', $8, $9) RETURNING id`,
		order.OrderID, order.UserID, plan.ID, itemName, order.Amount,
		price.ListPrice, price.DiscountAmount, price.Days, now).Scan(&order.ID)
	if err != nil {
		writeInternalError(w, "pay_subscription_insert_subscription_orders_failed")
		return
	}
	s.setOrderLineCategory(ctx, tx, order.ID, lineCategory)
	if price.Credit != nil {
		tag, err := tx.Exec(ctx,
			`UPDATE exchange_discount_credits SET status = 'used',
			 used_order_id = $2
			 WHERE id = $1 AND status = 'unused'`,
			price.Credit.ID, order.OrderID)
		if err != nil {
			writeInternalError(w, "pay_subscription_update_exchange_discount_credits_status_failed")
			return
		}
		if tag.RowsAffected() == 0 {
			writeDetail(w, http.StatusConflict, "折扣权益已被使用，请刷新后重试")
			return
		}
	}
	if price.Coupon != nil {
		usageID, cerr := s.couponReserve(ctx, tx, price.Coupon.ID, u.ID,
			order.OrderID, "subscription", price.ListPrice,
			price.CouponDiscountAmount, price.PaidAmount)
		if cerr != nil {
			if he, isHE := cerr.(*httpError); isHE {
				writeDetail(w, he.Status, he.Detail)
				return
			}
			writeInternalError(w, "pay_subscription_coupon_reserve_failed")
			return
		}
		if _, err := tx.Exec(ctx,
			`UPDATE subscription_orders SET coupon_usage_id = $2 WHERE id = $1`,
			order.ID, usageID); err != nil {
			writeInternalError(w, "pay_subscription_update_subscription_orders_coupon_usage_id_failed")
			return
		}
		order.CouponUsageID = &usageID
	}
	pending, ferr := s.fulfillOrder(ctx, tx, order)
	if ferr != nil {
		writeInternalError(w, "pay_subscription_fulfill_order_failed")
		return
	}
	// 返利补结算（Python 吞异常只记日志；内部逐笔保存点隔离）。
	_, _ = s.settlePendingRebates(ctx, tx, 200)
	balanceAfter := balanceText
	if debitEntry != nil {
		balanceAfter = debitEntry.BalanceAfter
	}
	if err := tx.Commit(ctx); err != nil {
		// commit_with_retry 的唯一冲突回放口径。
		again, _ := s.subOrderByOrderID(ctx, s.pool, orderID)
		if again != nil && again.UserID == u.ID {
			out, err := s.paySubReplayResponse(ctx, s.pool, again)
			if err == nil {
				writeJSON(w, http.StatusOK, out)
				return
			}
		}
		writeInternalError(w, "pay_subscription_commit_replay_failed")
		return
	}
	s.sendFulfillNotifications(ctx, pending)
	var endPtr *time.Time
	if order.SubscriptionID != nil {
		sub, _ := s.subByIDQ(ctx, s.pool, *order.SubscriptionID)
		if sub != nil {
			endPtr = sub.EndDate
		}
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("replayed", false)
	out.Set("order_id", orderID)
	out.Set("plan_name", itemName)
	out.Set("line_category", lineCategory)
	out.Set("paid_amount", decMoney2(price.PayableAmount))
	out.Set("list_price", decMoney2(price.ListPrice))
	out.Set("discount_amount", decMoney2(price.DiscountAmount))
	out.Set("switch_credit", decMoney2(price.SwitchCredit))
	out.Set("switch_type", price.SwitchType)
	out.Set("switch_reason", price.SwitchReason)
	out.Set("line_switch", price.LineSwitch)
	out.Set("months", price.Months)
	out.Set("balance_after", decMoney2(balanceAfter))
	out.Set("subscription_id", intPtrOrNil(order.SubscriptionID))
	out.Set("end_date", pyISOPtr(endPtr))
	writeJSON(w, http.StatusOK, out)
}

// ---------- 钱包兑换 ----------

// hWalletRedeem POST /api/user/wallet/redeem
func (s *Server) hWalletRedeem(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "wallet_redeem_user_lookup_failed")
		return
	}
	if herr := forbidSubAccount(full); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("code", 1, 64),
	})
	if !ok {
		return
	}
	code, _ := fields["code"].(string)
	if allowed, _ := s.limiter.Check(fmt.Sprintf("wallet_redeem:%d", u.ID), 10, 60); !allowed {
		if msg, ec, hit, _ := s.classifyInvalidCode(ctx, s.pool, full, code); hit {
			writeDetailErrCode(w, http.StatusBadRequest, msg, ec)
			return
		}
		writeDetail(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
		return
	}
	if !u.IsActive {
		writeDetail(w, http.StatusForbidden, "账号已被禁用，请联系管理员")
		return
	}
	if !s.walletConfig(ctx, s.pool).Enabled {
		writeDetail(w, http.StatusForbidden, "钱包功能暂未开启")
		return
	}
	found, err := s.findRegCode(ctx, s.pool, strings.TrimSpace(code))
	if err != nil {
		writeInternalError(w, "wallet_redeem_find_reg_code_failed")
		return
	}
	if found != nil && !isHoneypotCode(found.code) &&
		codeRewardType(found) != "balance" {
		writeDetailErrCode(w, http.StatusBadRequest,
			"这张卡码不是余额码，请到会员页兑换", "not_balance_code")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "wallet_redeem_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	outcome, rerr := s.redeemCode(ctx, tx, full, code)
	if rerr != nil {
		writeInternalError(w, "wallet_redeem_redeem_code_failed")
		return
	}
	successVal, _ := outcome.obj.Get("success")
	if successVal != true {
		if outcome.honeypot {
			// 蜜罐封禁已在 redeemCode 内写好，随本事务提交。
			if err := tx.Commit(ctx); err != nil {
				writeInternalError(w, "wallet_redeem_honeypot_tx_commit_failed")
				return
			}
		}
		msg, _ := outcome.obj.Get("message")
		ec, _ := outcome.obj.Get("error_code")
		msgStr, _ := msg.(string)
		ecStr, _ := ec.(string)
		writeDetailErrCode(w, http.StatusBadRequest, msgStr, ecStr)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeInternalError(w, "wallet_redeem_tx_commit_failed")
		return
	}
	if outcome.whitelist {
		_, _ = s.ensureWhitelistSerials(ctx)
	}
	balanceValue, _ := outcome.obj.Get("balance_value")
	balanceAfter, _ := outcome.obj.Get("balance_after")
	msgVal, _ := outcome.obj.Get("message")
	out := newPyObj()
	out.Set("ok", true)
	out.Set("message", msgVal)
	out.Set("balance_value", balanceValue)
	out.Set("balance", balanceAfter)
	writeJSON(w, http.StatusOK, out)
}

// ---------- 礼品卡生成 ----------

// giftableAmount L-091 防汇总：可转赠额度只认真实充值入账
// （kind=recharge），推广/兑换码入账（gift_code 正数）不可转赠；
// 已转赠净额 = gift_code 负数绝对值 - gift_code_refund。
// 结果封顶当前余额、下限 0。
func giftableAmount(recharge, giftOut, giftRefund, balance string) string {
	parse := func(s string) *big.Rat {
		r, ok := ratParse(s)
		if !ok || r == nil {
			return new(big.Rat)
		}
		return r
	}
	avail := new(big.Rat).Sub(parse(recharge), parse(giftOut))
	avail.Add(avail, parse(giftRefund))
	if bal := parse(balance); avail.Cmp(bal) > 0 {
		avail = bal
	}
	if avail.Sign() < 0 {
		avail = new(big.Rat)
	}
	return ratFormat(ratQuantize(avail, 2), 2)
}

// hGiftCodesCreate POST /api/user/wallet/gift-codes
func (s *Server) hGiftCodesCreate(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	ctx := r.Context()
	u, herr := s.currentUser(ctx, r)
	if herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	full := s.fullUserByIDOpt(ctx, u.ID)
	if full == nil {
		writeInternalError(w, "gift_codes_create_user_lookup_failed")
		return
	}
	if herr := forbidSubAccount(full); herr != nil {
		writeDetail(w, herr.Status, herr.Detail)
		return
	}
	body, ok := parseModelBody(w, r)
	if !ok {
		return
	}
	fields, ok := validateFields(w, body, []fieldSpec{
		strField("amount", 0, 16),
		intField("valid_days", 7, true),
	})
	if !ok {
		return
	}
	if allowed, _ := s.limiter.Check(fmt.Sprintf("wallet_gift_create:%d", u.ID), 10, 60); !allowed {
		writeDetail(w, http.StatusTooManyRequests, "操作过于频繁，请稍后再试")
		return
	}
	if !u.IsActive {
		writeDetail(w, http.StatusForbidden, "账号已被禁用，请联系管理员")
		return
	}
	if !s.walletConfig(ctx, s.pool).Enabled {
		writeDetail(w, http.StatusForbidden, "钱包功能暂未开启")
		return
	}
	validDays, _ := fields["valid_days"].(int64)
	if validDays < 1 || validDays > 7 {
		writeDetail(w, http.StatusBadRequest, "有效期只能选 1 到 7 天")
		return
	}
	amountRaw, _ := fields["amount"].(string)
	amountRat, parseOK := ratParse(strings.TrimSpace(amountRaw))
	if !parseOK || amountRat == nil {
		writeDetail(w, http.StatusBadRequest, "金额格式不正确")
		return
	}
	if ratQuantize(amountRat, 2).Cmp(amountRat) != 0 {
		writeDetail(w, http.StatusBadRequest, "金额最多保留两位小数")
		return
	}
	amountText := ratFormat(ratQuantize(amountRat, 2), 2)
	if amountRat.Sign() <= 0 {
		writeDetail(w, http.StatusBadRequest, "金额必须大于 0")
		return
	}
	balanceText, err := s.walletBalance(ctx, s.pool, u.ID)
	if err != nil {
		writeInternalError(w, "gift_codes_create_wallet_balance_failed")
		return
	}
	balRat, _ := ratParse(balanceText)
	if balRat != nil && amountRat.Cmp(balRat) > 0 {
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("余额不足：当前可用余额 $%s", decMoney2(balanceText)))
		return
	}
	// L-091：赠送码只能转真实充值余额，推广/兑换得来的余额不可转赠，
	// 防小号各兑推广码再经赠送码汇总到主号。
	var rechargeSum, giftOutSum, giftRefundSum string
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(SUM(amount) FILTER (WHERE kind='recharge' AND amount>0),0)::text,
		        COALESCE(SUM(-amount) FILTER (WHERE kind='gift_code' AND amount<0),0)::text,
		        COALESCE(SUM(amount) FILTER (WHERE kind='gift_code_refund' AND amount>0),0)::text
		   FROM wallet_ledger WHERE user_id=$1`, u.ID).
		Scan(&rechargeSum, &giftOutSum, &giftRefundSum); err != nil {
		writeInternalError(w, "gift_codes_create_giftable_lookup_failed")
		return
	}
	giftable := giftableAmount(rechargeSum, giftOutSum, giftRefundSum, balanceText)
	if gRat, _ := ratParse(giftable); gRat == nil || amountRat.Cmp(gRat) > 0 {
		writeDetail(w, http.StatusBadRequest,
			fmt.Sprintf("可转赠余额不足：推广/兑换得来的余额不可转赠，当前可转赠 $%s", giftable))
		return
	}
	var raw string
	for attempt := 0; attempt < 10; attempt++ {
		candidate := renderCode(codeTypeRenew, 0, "base32-20", false, 1)
		existing, err := s.findRegCode(ctx, s.pool, candidate)
		if err != nil {
			writeInternalError(w, "gift_codes_create_find_reg_code_failed")
			return
		}
		if existing == nil {
			raw = candidate
			break
		}
	}
	if raw == "" {
		writeCodedError(w, http.StatusInternalServerError, "gift_codes_create_code_collision_failed", "卡码生成冲突，请重试")
		return
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		writeInternalError(w, "gift_codes_create_tx_begin_failed")
		return
	}
	defer tx.Rollback(ctx)
	now := shanghaiNowNaive()
	expires := now.AddDate(0, 0, int(validDays))
	note := "礼品卡（用户生成）"
	batchID := newBatchID()
	daysZero := int64(0)
	var codeID int64
	err = tx.QueryRow(ctx,
		`INSERT INTO registration_codes
		 (code, max_uses, use_count, is_active, note, used_by, expires_at,
		  created_by, created_at, code_type, days, source, reward_type,
		  balance_value, batch_id, discount_pct)
		 VALUES ($1, 1, 0, true, $2, NULL, $3, $4, $5, 2, 0, 'gift',
		  'balance', $6::numeric, $7, 0) RETURNING id`,
		raw, note, expires, u.ID, now, amountText, batchID).Scan(&codeID)
	if err != nil {
		writeInternalError(w, "gift_codes_create_insert_registration_codes_failed")
		return
	}
	_ = daysZero
	ref := fmt.Sprintf("code:%d", codeID)
	debitNote := "生成礼品卡"
	entry, _, derr := s.walletDebitFull(ctx, tx, u.ID, amountText, "gift_code",
		&ref, &debitNote, nil, "", false)
	if derr != nil {
		if we, isWE := derr.(*walletErr); isWE {
			writeDetailCode(w, http.StatusBadRequest, we.msg, we.code)
			return
		}
		writeInternalError(w, "gift_codes_create_wallet_debit_full_failed")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeInternalError(w, "gift_codes_create_tx_commit_failed")
		return
	}
	out := newPyObj()
	out.Set("ok", true)
	out.Set("code", raw)
	out.Set("amount", amountText)
	out.Set("valid_days", validDays)
	out.Set("expires_at", pyISOPtr(&expires))
	out.Set("balance", decMoney2(entry.BalanceAfter))
	writeJSON(w, http.StatusOK, out)
}
