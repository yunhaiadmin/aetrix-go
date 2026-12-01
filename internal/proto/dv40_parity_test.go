package proto

// DV-40 失败路对拍·Go 侧（与 harness/dv40.py 同构）：仅在
// DV40_PARITY_OUT 给定时运行（需 DATABASE_URL/SECRET_KEY 指向
// 对拍夹具），对种子绑定调 applyRefreshFailure 后把终态写成
// JSON 供驱动深比。kind 走 DV40_KIND（默认 expired）。

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yunhaiadmin/aetrix-go/internal/config"
)

type dv40VariantState struct {
	ID        int64   `json:"id"`
	Revoked   bool    `json:"revoked"`
	RevokedTS *string `json:"revoked_ts"`
	Pending   bool    `json:"pending"`
	PendingTS *string `json:"pending_ts"`
}

type dv40State struct {
	Binding struct {
		Status        string  `json:"status"`
		LastErrorKind *string `json:"last_error_kind"`
	} `json:"binding"`
	Cred struct {
		Status        string  `json:"status"`
		LastErrorKind *string `json:"last_error_kind"`
	} `json:"cred"`
	Variants []dv40VariantState `json:"variants"`
}

func TestDV40RefreshFailureParity(t *testing.T) {
	outPath := os.Getenv("DV40_PARITY_OUT")
	if outPath == "" {
		t.Skip("DV40_PARITY_OUT not set")
	}
	kind := os.Getenv("DV40_KIND")
	if kind == "" {
		kind = "expired"
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	cfg, err := config.Load("")
	if err != nil {
		t.Fatal(err)
	}
	s := New(pool, cfg)

	var b byosBinding
	var credID *int64
	err = pool.QueryRow(ctx, `SELECT id, user_id, COALESCE(provider,''),
		COALESCE(status,''), credential_id, COALESCE(oauth_client,'')
		FROM user_storage_bindings WHERE id=1`).Scan(
		&b.ID, &b.UserID, &b.Provider, &b.Status, &credID, &b.OAuthClient)
	if err != nil {
		t.Fatal(err)
	}
	b.CredentialID = credID

	s.applyRefreshFailure(ctx, &b, kind)

	var st dv40State
	var bErr, cErr *string
	if err := pool.QueryRow(ctx, `SELECT status, last_error_kind
		FROM user_storage_bindings WHERE id=1`).Scan(&st.Binding.Status, &bErr); err != nil {
		t.Fatal(err)
	}
	st.Binding.LastErrorKind = bErr
	if err := pool.QueryRow(ctx, `SELECT status, last_error_kind
		FROM mount_credentials WHERE id=1`).Scan(&st.Cred.Status, &cErr); err != nil {
		t.Fatal(err)
	}
	st.Cred.LastErrorKind = cErr
	rows, err := pool.Query(ctx, `SELECT id, share_revoked_at,
		share_revoke_pending_at FROM emby_transfer_variants ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var v dv40VariantState
		var rev, pen *time.Time
		if err := rows.Scan(&v.ID, &rev, &pen); err != nil {
			t.Fatal(err)
		}
		if rev != nil {
			v.Revoked = true
			s := rev.Format("2006-01-02T15:04:05")
			v.RevokedTS = &s
		}
		if pen != nil {
			v.Pending = true
			s := pen.Format("2006-01-02T15:04:05")
			v.PendingTS = &s
		}
		st.Variants = append(st.Variants, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, data, 0o644); err != nil {
		t.Fatal(err)
	}
}
