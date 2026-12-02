package main

import (
	"context"
	"strings"
	"testing"

	"github.com/yunhaiadmin/aetrix-go/internal/webauth"
)

func TestParseOpsFields(t *testing.T) {
	lines := strings.Join([]string{
		// G9a 生产捕获行：带 user_id 与 ts。
		`{"method":"POST","path":"/api/wallet/topup","body":"{}","content_type":"application/json","user_id":42,"ts":"2026-12-02T10:00:00Z"}`,
		// S7 夹具行：只有 authorization，无 user_id/ts。
		`{"method":"POST","path":"/api/subscriptions/purchase","body":"{}","authorization":"Bearer fixture-token","content_type":"application/json"}`,
		// 易支付回调行：user_id 为 null（查不到归属时留空）。
		`{"method":"POST","path":"/api/pay/yipay/notify","body":"out_trade_no=X1","content_type":"application/x-www-form-urlencoded","user_id":null,"ts":"2026-12-02T10:01:00Z"}`,
		"",
	}, "\n")
	ops, err := parseOps(strings.NewReader(lines))
	if err != nil {
		t.Fatalf("parseOps: %v", err)
	}
	if len(ops) != 3 {
		t.Fatalf("ops = %d, want 3", len(ops))
	}
	if ops[0].UserID == nil || *ops[0].UserID != 42 {
		t.Errorf("ops[0].UserID = %v, want 42", ops[0].UserID)
	}
	if ops[0].Ts != "2026-12-02T10:00:00Z" {
		t.Errorf("ops[0].Ts = %q", ops[0].Ts)
	}
	if ops[1].UserID != nil || ops[1].Ts != "" {
		t.Errorf("ops[1] fixture line should have nil UserID and empty Ts, got %v/%q",
			ops[1].UserID, ops[1].Ts)
	}
	if ops[1].Authorization != "Bearer fixture-token" {
		t.Errorf("ops[1].Authorization = %q", ops[1].Authorization)
	}
	if ops[2].UserID != nil {
		t.Errorf("ops[2].UserID = %v, want nil (null)", ops[2].UserID)
	}
}

func fakeLookup(info userInfo, ok bool) userLookupFunc {
	return func(context.Context, int64) (userInfo, bool, error) {
		return info, ok, nil
	}
}

func TestSelfSignVerifiesWithSameAlgorithm(t *testing.T) {
	secret := []byte("test-secret-for-g9b")
	uid := int64(42)
	o := op{Method: "POST", Path: "/api/wallet/topup", UserID: &uid}
	header, missing, err := authorizationFor(context.Background(), o, secret,
		fakeLookup(userInfo{Username: "alice", TokenVersion: 3}, true), 120)
	if err != nil {
		t.Fatalf("authorizationFor: %v", err)
	}
	if missing {
		t.Fatal("missing = true, want false")
	}
	if !strings.HasPrefix(header, "Bearer ") {
		t.Fatalf("header = %q, want Bearer prefix", header)
	}
	token := strings.TrimPrefix(header, "Bearer ")
	// 同算法验签：webauth.Decode 即 biz 侧校验口径（HS256＋type=access）。
	payload := webauth.Decode(secret, token, "access")
	if payload == nil {
		t.Fatal("self-signed token does not verify with webauth.Decode")
	}
	gotUID, ok := webauth.ResolveUserID(secret, token)
	if !ok || gotUID != uid {
		t.Errorf("ResolveUserID = %d/%v, want 42/true", gotUID, ok)
	}
	if tv, ok := webauth.PyIntLoose(payload["tv"]); !ok || tv != 3 {
		t.Errorf("tv claim = %v, want 3 (shadow db token_version)", payload["tv"])
	}
	if payload["username"] != "alice" {
		t.Errorf("username claim = %v, want alice", payload["username"])
	}
	// 错密钥必须验不过（证明签名真的绑定 SECRET_KEY）。
	if webauth.Decode([]byte("wrong-secret"), token, "access") != nil {
		t.Error("token verified with wrong secret")
	}
}

func TestAuthorizationPrecedence(t *testing.T) {
	uid := int64(7)
	// 夹具自带 authorization 时原样使用，不触发自签（lookup 不应被调）。
	o := op{Authorization: "Bearer fixture-token", UserID: &uid}
	lookup := func(context.Context, int64) (userInfo, bool, error) {
		t.Fatal("lookup must not be called when authorization is preset")
		return userInfo{}, false, nil
	}
	header, missing, err := authorizationFor(context.Background(), o,
		[]byte("s"), lookup, 120)
	if err != nil || missing || header != "Bearer fixture-token" {
		t.Errorf("got %q/%v/%v", header, missing, err)
	}
}

func TestSelfSignUserMissingInShadow(t *testing.T) {
	uid := int64(999)
	o := op{UserID: &uid}
	header, missing, err := authorizationFor(context.Background(), o,
		[]byte("s"), fakeLookup(userInfo{}, false), 120)
	if err != nil {
		t.Fatalf("err = %v, want nil (missing user is a note, not fatal)", err)
	}
	if header != "" || !missing {
		t.Errorf("got header=%q missing=%v, want empty/true", header, missing)
	}
}

func TestNoCredentialOpReplaysBare(t *testing.T) {
	// 易支付回调：无 user_id、无 authorization → 不带头，靠 body 验签。
	o := op{Method: "POST", Path: "/api/pay/yipay/notify", Body: "out_trade_no=X"}
	header, missing, err := authorizationFor(context.Background(), o,
		[]byte("s"), fakeLookup(userInfo{}, false), 120)
	if err != nil || missing || header != "" {
		t.Errorf("got %q/%v/%v, want empty/false/nil", header, missing, err)
	}
}
