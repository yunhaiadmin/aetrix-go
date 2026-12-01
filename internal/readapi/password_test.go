package readapi

import "testing"

// 向量全部由 Python bcrypt + cedar security.py 的同款公式在本机
// 生成（新格式 = "$bcrypt-sha256$" + bcrypt(sha256 hex)，cost=4
// 只为生成速度，校验与 cost 无关；旧式 = bcrypt(明文 UTF-8[:72])）。
// 特别覆盖：旧式 72 字节截断（含多字节字符在第 72 字节处切开时
// 两条尾巴不同的密码同验过——Python 截断口径）、DUMMY 哈希、
// 畸形哈希一律 False。
var passwordVectors = []struct {
	name     string
	password string
	hash     string
	want     bool
}{
	{"new_ok", "correct horse battery staple", "$bcrypt-sha256$$2b$04$j97DzfXp86mxoj6n/S5odOf8.InfO732Lnj1tRGTN/21unG37m5sW", true},
	{"new_wrong", "correct horse battery staplE", "$bcrypt-sha256$$2b$04$j97DzfXp86mxoj6n/S5odOf8.InfO732Lnj1tRGTN/21unG37m5sW", false},
	{"new_empty_pw", "", "$bcrypt-sha256$$2b$04$j97DzfXp86mxoj6n/S5odOf8.InfO732Lnj1tRGTN/21unG37m5sW", false},
	{"new_long_ok", "长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码-tail-unique", "$bcrypt-sha256$$2b$04$kHuC9DNrF2khcsvN8M/2XeKOVLfHS4phwhcMTwtUWTXOerIoIl9Sa", true},
	{"new_long_diff_tail", "长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码长密码-tail-uniqvE", "$bcrypt-sha256$$2b$04$kHuC9DNrF2khcsvN8M/2XeKOVLfHS4phwhcMTwtUWTXOerIoIl9Sa", false},
	{"new_unicode_ok", "pässwörd🔑パスワード", "$bcrypt-sha256$$2b$04$1Ts3m0DO72PPmqViNceFguiuHZbBI9qT5Fw9Ux9pcgfHUfYb5QXjG", true},
	{"legacy_ok", "correct horse battery staple", "$2b$04$/BUD98CoVD0L5Tptx8ObCe0YViEPohLo2Y6M8JzTyy1rexLkeZtLm", true},
	{"legacy_wrong", "wrong", "$2b$04$/BUD98CoVD0L5Tptx8ObCe0YViEPohLo2Y6M8JzTyy1rexLkeZtLm", false},
	{"legacy_trunc_first", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaFIRST", "$2b$04$NPqhvlB1LH4IfoTFWjFooOxg6ivkFHP675mkrbRd3PYg9DZL9JvHO", true},
	{"legacy_trunc_second", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaSECOND-differs", "$2b$04$NPqhvlB1LH4IfoTFWjFooOxg6ivkFHP675mkrbRd3PYg9DZL9JvHO", true},
	{"legacy_trunc_71", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabFIRST", "$2b$04$NPqhvlB1LH4IfoTFWjFooOxg6ivkFHP675mkrbRd3PYg9DZL9JvHO", false},
	{"legacy_multibyte_ok", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbézzzz", "$2b$04$PHW9D.x4BFEHmGNtGSCWaOuu4O7/Bfw2kqUu67atoeYT/oUH2hv32", true},
	{"legacy_multibyte_same72", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbéaaaa", "$2b$04$PHW9D.x4BFEHmGNtGSCWaOuu4O7/Bfw2kqUu67atoeYT/oUH2hv32", true},
	{"dummy_any", "whatever", DummyPasswordHash, false},
	{"dummy_empty", "", DummyPasswordHash, false},
	{"hash_empty", "correct horse battery staple", "", false},
	{"hash_garbage", "correct horse battery staple", "not-a-hash", false},
	{"hash_prefix_garbage", "correct horse battery staple", "$bcrypt-sha256$garbage", false},
	{"hash_prefix_only", "correct horse battery staple", "$bcrypt-sha256$", false},
	{"hash_bad_cost", "correct horse battery staple", "$2b$99$xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx", false},
	{"hash_nonascii", "correct horse battery staple", "$2b$12$éééé", false},
	{"hash_2a", "correct horse battery staple", "$2a$04$CsJ2QAm3FVcHpPy8m5LhBOLSVEL3NA6vPVLioF08idouAIr.I61/.", true},
}

func TestVerifyPasswordVectors(t *testing.T) {
	for _, v := range passwordVectors {
		if got := VerifyPassword(v.password, v.hash); got != v.want {
			t.Errorf("%s: VerifyPassword = %v, want %v", v.name, got, v.want)
		}
	}
}

func TestNeedsPasswordRehash(t *testing.T) {
	if NeedsPasswordRehash("") {
		t.Error("空哈希不应判为需升级")
	}
	if NeedsPasswordRehash(DummyPasswordHash) {
		t.Error("新格式不应判为需升级")
	}
	if !NeedsPasswordRehash("$2b$12$abcdefghijklmnopqrstuu") {
		t.Error("旧格式应判为需升级")
	}
}
