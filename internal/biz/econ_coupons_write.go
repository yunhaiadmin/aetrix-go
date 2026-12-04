package biz

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yunhaiadmin/aetrix-go/internal/bizcfg"
)

// 本文件是第 6 步 S7 的优惠券写面（coupons.py 的 reserve / consume /
// release / sweep_stale_reservations）。校验与试算在 econ_user.go
// （couponValidate / couponCompute，S6 已对拍），本文件只做占位、
// 核销、释放与超时清理，错误以 *httpError(400) 带出与 Python 的
// _invalid 口径一致。

// couponReserveHours 复用 econ_admin2.go 的 S6 实现（同口径）。

// couponReserve 对齐 coupons.reserve：先锁券行，再条件 INSERT 占
// 单人名额，最后条件 UPDATE 占总额度。返回 usage id。
func (s *Server) couponReserve(ctx context.Context, q bizcfg.Querier,
	couponID, userID int64, orderID, kind, listPrice, discount, paid string) (int64, error) {
	locked, err := scanCoupon(q.QueryRow(ctx,
		`SELECT `+couponCols+` FROM coupon_codes WHERE id = $1 FOR UPDATE`, couponID))
	if err == pgx.ErrNoRows {
		return 0, &httpError{status: 400, detail: "优惠码不存在"}
	}
	if err != nil {
		return 0, err
	}
	now := shanghaiNowNaive()
	var usageID int64
	perUserLimit := int64(0)
	if locked.PerUserLimit != nil {
		perUserLimit = *locked.PerUserLimit
	}
	if perUserLimit > 0 {
		err = q.QueryRow(ctx,
			`INSERT INTO coupon_usages
			 (coupon_id, user_id, order_id, kind, status, list_price,
			  discount_amount, paid_amount, created_at)
			 SELECT $1, $2, $3, $4, 'reserved', $5::numeric, $6::numeric,
			  $7::numeric, $8
			 WHERE (SELECT count(*) FROM coupon_usages
			  WHERE coupon_id = $1 AND user_id = $2
			  AND status IN ('reserved', 'consumed')) < $9
			 RETURNING id`,
			couponID, userID, orderID, kind, decMoney2(listPrice),
			decMoney2(discount), decMoney2(paid), now, perUserLimit).Scan(&usageID)
		if err == pgx.ErrNoRows {
			return 0, &httpError{status: 400, detail: "该券每人限用 " +
				formatInt64(perUserLimit) + " 次，你已用完"}
		}
		if err != nil {
			return 0, err
		}
	} else {
		err = q.QueryRow(ctx,
			`INSERT INTO coupon_usages
			 (coupon_id, user_id, order_id, kind, status, list_price,
			  discount_amount, paid_amount, created_at)
			 VALUES ($1, $2, $3, $4, 'reserved', $5::numeric, $6::numeric,
			  $7::numeric, $8) RETURNING id`,
			couponID, userID, orderID, kind, decMoney2(listPrice),
			decMoney2(discount), decMoney2(paid), now).Scan(&usageID)
		if err != nil {
			return 0, err
		}
	}
	upd := `UPDATE coupon_codes SET use_count = coalesce(use_count, 0) + 1
		WHERE id = $1`
	if locked.MaxUses != nil && *locked.MaxUses != 0 {
		upd += ` AND coalesce(use_count, 0) < ` + formatInt64(*locked.MaxUses)
	}
	tag, err := q.Exec(ctx, upd, couponID)
	if err != nil {
		return 0, err
	}
	if tag.RowsAffected() == 0 {
		return 0, &httpError{status: 400, detail: "该优惠券已被领用完"}
	}
	return usageID, nil
}

// couponConsume 对齐 coupons.consume（usage_id 空跳过）。
func (s *Server) couponConsume(ctx context.Context, q bizcfg.Querier, usageID *int64) error {
	if usageID == nil || *usageID == 0 {
		return nil
	}
	_, err := q.Exec(ctx,
		`UPDATE coupon_usages SET status = 'consumed', closed_at = NULL
		 WHERE id = $1 AND status = 'reserved'`, *usageID)
	return err
}

// couponRelease 对齐 coupons.release（只还一次，幂等）。
func (s *Server) couponRelease(ctx context.Context, q bizcfg.Querier, usageID *int64) error {
	if usageID == nil || *usageID == 0 {
		return nil
	}
	now := shanghaiNowNaive()
	tag, err := q.Exec(ctx,
		`UPDATE coupon_usages SET status = 'released', closed_at = $2
		 WHERE id = $1 AND status IN ('reserved', 'consumed')`, *usageID, now)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	var couponID int64
	if err := q.QueryRow(ctx,
		`SELECT coupon_id FROM coupon_usages WHERE id = $1`, *usageID).Scan(&couponID); err != nil {
		return err
	}
	_, err = q.Exec(ctx,
		`UPDATE coupon_codes SET use_count = use_count - 1
		 WHERE id = $1 AND use_count > 0`, couponID)
	return err
}

type sweepSummary struct {
	Enabled      bool  `json:"enabled"`
	Scanned      int64 `json:"scanned"`
	ClosedOrders int64 `json:"closed_orders"`
	Consumed     int64 `json:"consumed"`
	Released     int64 `json:"released"`
}

// couponSweepStale 对齐 sweep_stale_reservations。hours 为 nil 时取
// reserve_hours 配置；显式值 max(0, int)。调用方负责提交。
func (s *Server) couponSweepStale(ctx context.Context, q bizcfg.Querier, hours *int64) (sweepSummary, error) {
	h := int64(0)
	if hours == nil {
		h = s.couponReserveHours(ctx)
	} else {
		h = *hours
		if h < 0 {
			h = 0
		}
	}
	sum := sweepSummary{Enabled: h != 0}
	if h == 0 {
		return sum, nil
	}
	cutoff := shanghaiNowNaive().Add(-time.Duration(h) * time.Hour)
	rows, err := q.Query(ctx,
		`SELECT id, order_id FROM coupon_usages
		 WHERE status = 'reserved' AND created_at < $1
		 ORDER BY id ASC LIMIT 500`, cutoff)
	if err != nil {
		return sum, err
	}
	type staleUsage struct {
		id      int64
		orderID string
	}
	var stale []staleUsage
	for rows.Next() {
		var u staleUsage
		if err := rows.Scan(&u.id, &u.orderID); err != nil {
			rows.Close()
			return sum, err
		}
		stale = append(stale, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return sum, err
	}
	now := shanghaiNowNaive()
	for _, u := range stale {
		sum.Scanned++
		usageID := u.id
		var orderStatus *string
		err := q.QueryRow(ctx,
			`SELECT status FROM subscription_orders WHERE order_id = $1`,
			u.orderID).Scan(&orderStatus)
		if err == pgx.ErrNoRows || orderStatus == nil {
			if err := s.couponRelease(ctx, q, &usageID); err != nil {
				return sum, err
			}
			sum.Released++
			continue
		}
		if err != nil {
			return sum, err
		}
		switch *orderStatus {
		case "pending":
			tag, err := q.Exec(ctx,
				`UPDATE subscription_orders SET status = 'closed', closed_at = $2
				 WHERE order_id = $1 AND status = 'pending'`, u.orderID, now)
			if err != nil {
				return sum, err
			}
			if tag.RowsAffected() > 0 {
				if err := s.couponRelease(ctx, q, &usageID); err != nil {
					return sum, err
				}
				sum.ClosedOrders++
				sum.Released++
			} else {
				// status 可空口径：指针中转扫，NULL 按空串落值（R7 硬化）。
				var freshPtr *string
				if err := q.QueryRow(ctx,
					`SELECT status FROM subscription_orders WHERE order_id = $1`,
					u.orderID).Scan(&freshPtr); err != nil {
					return sum, err
				}
				fresh := ""
				if freshPtr != nil {
					fresh = *freshPtr
				}
				if fresh == "paid" {
					if err := s.couponConsume(ctx, q, &usageID); err != nil {
						return sum, err
					}
					sum.Consumed++
				} else {
					if err := s.couponRelease(ctx, q, &usageID); err != nil {
						return sum, err
					}
					sum.Released++
				}
			}
		case "paid":
			if err := s.couponConsume(ctx, q, &usageID); err != nil {
				return sum, err
			}
			sum.Consumed++
		default: // refunded / closed
			if err := s.couponRelease(ctx, q, &usageID); err != nil {
				return sum, err
			}
			sum.Released++
		}
	}
	return sum, nil
}
