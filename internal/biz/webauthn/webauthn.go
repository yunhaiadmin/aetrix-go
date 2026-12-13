package webauthn

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"math"
	"math/big"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/biz/pyjson"
)

// Package webauthn 是 py_webauthn 3.0.1 校验语义的手写移植（不引第三方
// WebAuthn 库）：CBOR 解码/规范化重编码、COSE 公钥解码、签名
// 校验与注册/认证两条校验链。覆盖 attestation 格式 none /
// packed / fido-u2f / apple；android-key / android-safetynet /
// tpm 按 DV-52 登记为残余（校验恒失败，与 Python 的「校验未
// 通过」同为拒绝，差异在 Python 对合法凭据会放行）。
// 一切校验失败统一以 error 返回，端点层转固定文案（与 Python
// 把库异常统一包装成 ValueError 同形）。
//
// 本包与 biz 解耦：入参是 pyjson.Obj（浏览器交回的凭据 JSON），出参
// 是字节/结构体，不碰数据库、HTTP 或 biz 的 Server。biz 侧只有
// acctsec.go 的 Passkey 端点调本包（challenge 签发/校验与落库仍在
// biz）。

var errWebauthn = errors.New("webauthn verification failed")

func waFail(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errWebauthn, fmt.Sprintf(format, args...))
}

// ---- base64url（py_webauthn 的 base64url_to_bytes /
// bytes_to_base64url：无填充；解码对非字母表字符宽容，与
// Python binascii 的忽略口径一致） ----

func Base64URLEncode(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}

func Base64URLDecode(text string) ([]byte, error) {
	var clean strings.Builder
	for _, c := range text {
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' {
			clean.WriteRune(c)
		}
	}
	s := clean.String()
	switch len(s) % 4 {
	case 1:
		return nil, waFail("invalid base64url length")
	case 2:
		s += "=="
	case 3:
		s += "="
	}
	return base64.URLEncoding.DecodeString(s)
}

// ---- CBOR（cbor2 口径的子集：major 0–5 + bool/null；
// allow_duplicate_keys=False；重编码用最短形态、保序） ----

type cborMap struct {
	keys []any
	vals map[any]any
	raw  map[any][]byte // 编码后的键字节（查重用）
}

func newCborMap() *cborMap {
	return &cborMap{vals: map[any]any{}, raw: map[any][]byte{}}
}

func (m *cborMap) get(key any) (any, bool) {
	v, ok := m.vals[key]
	if ok {
		return v, true
	}
	// CBOR 整数键的 Go 形态随符号分家：非负数解码为 uint64、
	// 负数为 int64；查找时跨形态归一（py 侧 cbor2 统一为 int
	// 无此问题），否则正数键（如 COSE 的 1/3）永远查不到。
	switch k := key.(type) {
	case int64:
		if k >= 0 {
			v, ok = m.vals[uint64(k)]
		}
	case uint64:
		if k <= math.MaxInt64 {
			v, ok = m.vals[int64(k)]
		}
	}
	return v, ok
}

func (m *cborMap) set(key any, val any) {
	if _, ok := m.vals[key]; !ok {
		m.keys = append(m.keys, key)
	}
	m.vals[key] = val
}

// cborValue 的 Go 形态：uint64 / int64 / []byte / string /
// []any / *cborMap / bool / nil / float64。
func cborDecode(data []byte) (any, []byte, error) {
	if len(data) == 0 {
		return nil, nil, waFail("cbor: unexpected end")
	}
	head := data[0]
	major := head >> 5
	ai := head & 0x1f
	rest := data[1:]
	arg, rest2, err := cborReadArg(ai, rest)
	if err != nil {
		return nil, nil, err
	}
	rest = rest2
	switch major {
	case 0:
		return arg, rest, nil
	case 1:
		return -1 - int64(arg), rest, nil
	case 2:
		if uint64(len(rest)) < arg {
			return nil, nil, waFail("cbor: byte string overrun")
		}
		return rest[:arg], rest[arg:], nil
	case 3:
		if uint64(len(rest)) < arg {
			return nil, nil, waFail("cbor: text string overrun")
		}
		return string(rest[:arg]), rest[arg:], nil
	case 4:
		arr := make([]any, 0, arg)
		for i := uint64(0); i < arg; i++ {
			var v any
			v, rest, err = cborDecode(rest)
			if err != nil {
				return nil, nil, err
			}
			arr = append(arr, v)
		}
		return arr, rest, nil
	case 5:
		m := newCborMap()
		for i := uint64(0); i < arg; i++ {
			var k any
			k, rest, err = cborDecode(rest)
			if err != nil {
				return nil, nil, err
			}
			keyBytes := cborEncode(k)
			if _, dup := m.raw[keyBytesKey(keyBytes)]; dup {
				return nil, nil, waFail("cbor: duplicate map key")
			}
			m.raw[keyBytesKey(keyBytes)] = keyBytes
			var v any
			v, rest, err = cborDecode(rest)
			if err != nil {
				return nil, nil, err
			}
			m.set(k, v)
		}
		return m, rest, nil
	case 7:
		switch ai {
		case 20:
			return false, rest, nil
		case 21:
			return true, rest, nil
		case 22:
			return nil, rest, nil
		case 25:
			// float16：arg 是半精度位型（cborReadArg 已按 2 字节读原始值）
			return float64FromHalf(uint16(arg)), rest, nil
		case 26:
			return float64(math.Float32frombits(uint32(arg))), rest, nil
		case 27:
			return math.Float64frombits(arg), rest, nil
		}
		return nil, nil, waFail("cbor: unsupported simple value %d", ai)
	}
	return nil, nil, waFail("cbor: unsupported major %d", major)
}

func keyBytesKey(b []byte) string { return string(b) }

func cborReadArg(ai byte, data []byte) (uint64, []byte, error) {
	switch {
	case ai < 24:
		return uint64(ai), data, nil
	case ai == 24:
		if len(data) < 1 {
			return 0, nil, waFail("cbor: truncated arg")
		}
		return uint64(data[0]), data[1:], nil
	case ai == 25:
		if len(data) < 2 {
			return 0, nil, waFail("cbor: truncated arg")
		}
		return uint64(binary.BigEndian.Uint16(data)), data[2:], nil
	case ai == 26:
		if len(data) < 4 {
			return 0, nil, waFail("cbor: truncated arg")
		}
		return uint64(binary.BigEndian.Uint32(data)), data[4:], nil
	case ai == 27:
		if len(data) < 8 {
			return 0, nil, waFail("cbor: truncated arg")
		}
		return binary.BigEndian.Uint64(data), data[8:], nil
	}
	return 0, nil, waFail("cbor: indefinite/reserved additional info %d", ai)
}

func float64FromHalf(h uint16) float64 {
	sign := float64(1)
	if h>>15 != 0 {
		sign = -1
	}
	exp := int(h>>10) & 0x1f
	frac := float64(h & 0x3ff)
	switch exp {
	case 0:
		return sign * frac * pow2(-24)
	case 31:
		if frac == 0 {
			return math.Inf(1) * sign
		}
		return math.NaN()
	default:
		return sign * (1 + frac/1024) * pow2(exp-15)
	}
}

func pow2(n int) float64 {
	r := 1.0
	if n >= 0 {
		for i := 0; i < n; i++ {
			r *= 2
		}
	} else {
		for i := 0; i < -n; i++ {
			r /= 2
		}
	}
	return r
}

// cborEncode 以最短形态编码（cbor2.dumps 对已解码值的输出
// 口径：整数最短、map 保序）。
func cborEncode(v any) []byte {
	var buf bytes.Buffer
	cborEncodeInto(&buf, v)
	return buf.Bytes()
}

func cborEncodeInto(buf *bytes.Buffer, v any) {
	switch t := v.(type) {
	case uint64:
		cborWriteHead(buf, 0, t)
	case int64:
		if t >= 0 {
			cborWriteHead(buf, 0, uint64(t))
		} else {
			cborWriteHead(buf, 1, uint64(-1-t))
		}
	case int:
		cborEncodeInto(buf, int64(t))
	case []byte:
		cborWriteHead(buf, 2, uint64(len(t)))
		buf.Write(t)
	case string:
		cborWriteHead(buf, 3, uint64(len(t)))
		buf.WriteString(t)
	case []any:
		cborWriteHead(buf, 4, uint64(len(t)))
		for _, e := range t {
			cborEncodeInto(buf, e)
		}
	case *cborMap:
		cborWriteHead(buf, 5, uint64(len(t.keys)))
		for _, k := range t.keys {
			cborEncodeInto(buf, k)
			cborEncodeInto(buf, t.vals[k])
		}
	case bool:
		if t {
			buf.WriteByte(0xf5)
		} else {
			buf.WriteByte(0xf4)
		}
	case nil:
		buf.WriteByte(0xf6)
	case float64:
		buf.WriteByte(0xfb)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], math.Float64bits(t))
		buf.Write(b[:])
	default:
		// 不可达于 WebAuthn 数据面；写 null 兜底。
		buf.WriteByte(0xf6)
	}
}

func cborWriteHead(buf *bytes.Buffer, major byte, arg uint64) {
	b0 := major << 5
	switch {
	case arg < 24:
		buf.WriteByte(b0 | byte(arg))
	case arg < 256:
		buf.WriteByte(b0 | 24)
		buf.WriteByte(byte(arg))
	case arg < 65536:
		buf.WriteByte(b0 | 25)
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(arg))
		buf.Write(b[:])
	case arg < 4294967296:
		buf.WriteByte(b0 | 26)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(arg))
		buf.Write(b[:])
	default:
		buf.WriteByte(b0 | 27)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], arg)
		buf.Write(b[:])
	}
}

// cborParseFull 解码且要求无剩余字节（parse_cbor 经 cbor2.loads
// 对尾随字节报错的口径近似：cbor2.loads 默认忽略尾随？实际
// cbor2.loads 对多余字节抛错——此处从严）。
func cborParseFull(data []byte) (any, error) {
	v, rest, err := cborDecode(data)
	if err != nil {
		return nil, err
	}
	if len(rest) != 0 {
		return nil, waFail("cbor: trailing bytes")
	}
	return v, nil
}

// ---- COSE 公钥 ----

type coseKey struct {
	kty int64
	alg int64
	crv int64
	x   []byte
	y   []byte
	n   []byte
	e   []byte
	raw *cborMap
}

// decodeCOSEKey 对齐 decode_credential_public_key（含 0x04
// 未压缩点旧格式回退）。
func decodeCOSEKey(key []byte) (*coseKey, error) {
	if len(key) == 0 {
		return nil, waFail("empty credential public key")
	}
	if key[0] == 0x04 {
		if len(key) < 65 {
			return nil, waFail("uncompressed EC2 key too short")
		}
		return &coseKey{kty: 2, alg: -7, crv: 1, x: key[1:33], y: key[33:65]}, nil
	}
	v, err := cborParseFull(key)
	if err != nil {
		return nil, err
	}
	m, ok := v.(*cborMap)
	if !ok {
		return nil, waFail("credential public key was not a CBOR map")
	}
	ck := &coseKey{raw: m}
	getInt := func(k int64) (int64, bool) {
		val, ok := m.get(k)
		if !ok {
			return 0, false
		}
		switch n := val.(type) {
		case int64:
			return n, true
		case uint64:
			return int64(n), true
		}
		return 0, false
	}
	getBytes := func(k int64) ([]byte, bool) {
		val, ok := m.get(k)
		if !ok {
			return nil, false
		}
		b, ok := val.([]byte)
		return b, ok
	}
	kty, hasKty := getInt(1)
	alg, hasAlg := getInt(3)
	if !hasKty {
		return nil, waFail("credential public key missing kty")
	}
	ck.kty = kty
	if kty == 0 {
		return nil, waFail("Credential public key missing kty")
	}
	if !hasAlg {
		return nil, waFail("credential public key missing alg")
	}
	ck.alg = alg
	if alg == 0 {
		return nil, waFail("Credential public key missing alg")
	}
	switch kty {
	case 1: // OKP
		crv, ok := getInt(-1)
		if !ok || crv == 0 {
			return nil, waFail("OKP credential public key missing crv")
		}
		x, ok := getBytes(-2)
		if !ok || len(x) == 0 {
			return nil, waFail("OKP credential public key missing x")
		}
		ck.crv, ck.x = crv, x
	case 2: // EC2
		crv, ok := getInt(-1)
		if !ok || crv == 0 {
			return nil, waFail("EC2 credential public key missing crv")
		}
		x, okX := getBytes(-2)
		y, okY := getBytes(-3)
		if !okX || len(x) == 0 {
			return nil, waFail("EC2 credential public key missing x")
		}
		if !okY || len(y) == 0 {
			return nil, waFail("EC2 credential public key missing y")
		}
		ck.crv, ck.x, ck.y = crv, x, y
	case 3: // RSA
		n, okN := getBytes(-1)
		e, okE := getBytes(-2)
		if !okN || len(n) == 0 {
			return nil, waFail("RSA credential public key missing n")
		}
		if !okE || len(e) == 0 {
			return nil, waFail("RSA credential public key missing e")
		}
		ck.n, ck.e = n, e
	default:
		return nil, waFail("unsupported credential public key kty %d", kty)
	}
	return ck, nil
}

// cryptoPublicKey 把 COSE 键转成 Go 公钥（decoded_public_key_
// to_cryptography 口径）：OKP 仅 Ed25519（crv 6）可验签；EC2
// 曲线 P-256/384/521；RSA 由 n/e 组装。
func (ck *coseKey) cryptoPublicKey() (any, error) {
	switch ck.kty {
	case 1:
		if ck.crv != 6 {
			return nil, waFail("unsupported OKP curve %d", ck.crv)
		}
		if len(ck.x) != ed25519.PublicKeySize {
			return nil, waFail("invalid Ed25519 key length")
		}
		return ed25519.PublicKey(ck.x), nil
	case 2:
		var curve elliptic.Curve
		switch ck.crv {
		case 1:
			curve = elliptic.P256()
		case 2:
			curve = elliptic.P384()
		case 3:
			curve = elliptic.P521()
		default:
			return nil, waFail("unsupported EC2 curve %d", ck.crv)
		}
		return &ecdsa.PublicKey{
			Curve: curve,
			X:     new(big.Int).SetBytes(ck.x),
			Y:     new(big.Int).SetBytes(ck.y),
		}, nil
	case 3:
		eBig := new(big.Int).SetBytes(ck.e)
		if !eBig.IsInt64() || eBig.Int64() > 2147483647 {
			return nil, waFail("invalid RSA exponent")
		}
		return &rsa.PublicKey{
			N: new(big.Int).SetBytes(ck.n),
			E: int(eBig.Int64()),
		}, nil
	}
	return nil, waFail("unsupported kty %d", ck.kty)
}

// spkiDER 生成 SubjectPublicKeyInfo DER（Apple 的公钥等值比较
// 与 cryptography 的 public_bytes 口径一致）。
func spkiDER(pub any) ([]byte, error) {
	return x509.MarshalPKIXPublicKey(pub)
}

func hashForAlg(alg int64, pkcs bool) (crypto.Hash, hash.Hash, error) {
	switch alg {
	case -7, -257, -37: // ES256 / RS256 / PS256
		return crypto.SHA256, sha256.New(), nil
	case -35, -258, -38: // ES384 / RS384 / PS384
		return crypto.SHA384, sha512.New384(), nil
	case -36, -259, -39: // ES512 / RS512 / PS512
		return crypto.SHA512, sha512.New(), nil
	case -65535: // RS1
		return crypto.SHA1, sha1.New(), nil
	}
	return 0, nil, waFail("unsupported signature alg %d", alg)
}

// verifySignature 对齐 py_webauthn verify_signature：按公钥
// 类型分派（EC 键只认 ES256/ES512——get_ec2_sig_alg 无 ES384；
// RSA 键分 PKCS/PSS；Ed25519 直验）。
func verifySignature(pub any, alg int64, signature, data []byte) error {
	switch key := pub.(type) {
	case *ecdsa.PublicKey:
		if alg != -7 && alg != -36 {
			return waFail("Unrecognized EC2 signature alg %d", alg)
		}
		_, h, _ := hashForAlg(alg, false)
		h.Write(data)
		if !ecdsa.VerifyASN1(key, h.Sum(nil), signature) {
			return waFail("invalid EC2 signature")
		}
		return nil
	case *rsa.PublicKey:
		isPKCS := alg == -65535 || alg == -257 || alg == -258 || alg == -259
		isPSS := alg == -37 || alg == -38 || alg == -39
		if !isPKCS && !isPSS {
			return waFail("Unrecognized RSA signature alg %d", alg)
		}
		ch, h, _ := hashForAlg(alg, isPKCS)
		h.Write(data)
		digest := h.Sum(nil)
		if isPKCS {
			if err := rsa.VerifyPKCS1v15(key, ch, digest, signature); err != nil {
				return waFail("invalid RSA PKCS signature")
			}
			return nil
		}
		if err := rsa.VerifyPSS(key, ch, digest, signature, &rsa.PSSOptions{
			SaltLength: rsa.PSSSaltLengthAuto, Hash: ch,
		}); err != nil {
			return waFail("invalid RSA PSS signature")
		}
		return nil
	case ed25519.PublicKey:
		if !ed25519.Verify(key, data, signature) {
			return waFail("invalid Ed25519 signature")
		}
		return nil
	}
	return waFail("unsupported public key type %T", pub)
}

// ---- authenticator data ----

type authData struct {
	rpIDHash   []byte
	up         bool
	uv         bool
	signCount  uint32
	hasAttest  bool
	aaguid     []byte
	credID     []byte
	credPubKey []byte // 规范化重编码后的 COSE 字节
	raw        []byte
}

// parseAuthenticatorData 对齐 parse_authenticator_data（含坏
// EdDSA CBOR 修正与剩余字节报错）。
func parseAuthenticatorData(val []byte) (*authData, error) {
	if len(val) < 37 {
		return nil, waFail("authenticator data too short: %d", len(val))
	}
	ad := &authData{raw: val}
	pointer := 0
	ad.rpIDHash = val[pointer:32]
	pointer += 32
	flags := val[pointer]
	pointer++
	ad.up = flags&(1<<0) != 0
	ad.uv = flags&(1<<2) != 0
	at := flags&(1<<6) != 0
	ed := flags&(1<<7) != 0
	ad.signCount = binary.BigEndian.Uint32(val[pointer : pointer+4])
	pointer += 4
	if at {
		ad.hasAttest = true
		if len(val) < pointer+18 {
			return nil, waFail("attested credential data truncated")
		}
		ad.aaguid = val[pointer : pointer+16]
		pointer += 16
		credLen := int(binary.BigEndian.Uint16(val[pointer : pointer+2]))
		pointer += 2
		if len(val) < pointer+credLen {
			return nil, waFail("credential id truncated")
		}
		ad.credID = val[pointer : pointer+credLen]
		pointer += credLen
		badEdDSA := []byte{0xa3, 0x01, 0x63, 0x4f, 0x4b, 0x50, 0x03, 0x27, 0x20, 0x67, 0x45, 0x64, 0x32, 0x35, 0x35, 0x31, 0x39}
		if bytes.HasPrefix(val[pointer:], badEdDSA) {
			fixed := make([]byte, len(val))
			copy(fixed, val)
			fixed[pointer] = 0xa4
			val = fixed
			ad.raw = val
		}
		pubVal, _, err := cborDecode(val[pointer:])
		if err != nil {
			return nil, err
		}
		// Python 以「解码后重编码」的字节作为存储形态，并按
		// 重编码长度推进 pointer——忠实照此口径。
		ad.credPubKey = cborEncode(pubVal)
		pointer += len(ad.credPubKey)
	}
	if ed {
		_, rest, err := cborDecode(val[pointer:])
		if err != nil {
			return nil, err
		}
		pointer = len(val) - len(rest)
	}
	if len(val) > pointer {
		return nil, waFail("leftover bytes in authenticator data")
	}
	return ad, nil
}

// ---- client data ----

type clientData struct {
	typ          string
	challenge    []byte
	origin       string
	tokenBinding string // "" = 无；否则 status 原文
	hasTokenBind bool
}

// parseClientData 对齐 parse_client_data_json。
func parseClientData(raw []byte) (*clientData, error) {
	v, err := pyjson.Parse(raw)
	if err != nil {
		return nil, waFail("clientDataJSON malformed")
	}
	obj, ok := v.(*pyjson.Obj)
	if !ok {
		return nil, waFail("clientDataJSON was not a dict")
	}
	typRaw, hasType := obj.Vals["type"]
	chalRaw, hasChal := obj.Vals["challenge"]
	originRaw, hasOrigin := obj.Vals["origin"]
	if !hasType || !hasChal || !hasOrigin {
		return nil, waFail("clientDataJSON missing required property")
	}
	cd := &clientData{}
	cd.typ, _ = typRaw.(string)
	if s, ok := chalRaw.(string); ok {
		ch, err := Base64URLDecode(s)
		if err != nil {
			return nil, err
		}
		cd.challenge = ch
	} else {
		return nil, waFail("clientDataJSON challenge was not a string")
	}
	cd.origin, _ = originRaw.(string)
	if tbRaw, present := obj.Vals["tokenBinding"]; present {
		if tbObj, ok := tbRaw.(*pyjson.Obj); ok {
			statusRaw, hasStatus := tbObj.Vals["status"]
			if !hasStatus {
				return nil, waFail("token_binding missing status")
			}
			status, _ := statusRaw.(string)
			switch status {
			case "supported", "present", "not-supported":
				cd.tokenBinding = status
				cd.hasTokenBind = true
			default:
				// 未知 status → 整体忽略 token_binding（Python
				// 的 except: pass 口径）。
			}
		}
	}
	return cd, nil
}

func (cd *clientData) checkCommon(wantType string, expectedChallenge []byte, expectedOrigin string) error {
	if cd.typ != wantType {
		return waFail("unexpected client data type %q", cd.typ)
	}
	if !bytes.Equal(cd.challenge, expectedChallenge) {
		return waFail("client data challenge mismatch")
	}
	if cd.origin != expectedOrigin {
		return waFail("unexpected client data origin %q", cd.origin)
	}
	if cd.hasTokenBind && cd.tokenBinding != "supported" && cd.tokenBinding != "present" {
		return waFail("unexpected token_binding status %q", cd.tokenBinding)
	}
	return nil
}

// ---- credential JSON 结构（parse_*_credential_json） ----

// CredentialJSON 是浏览器（navigator.credentials）交回来的凭据原文。
// 解析与校验分离：ParseCredentialJSON 只解码，VerifyRegistration /
// VerifyAuthentication 再逐项校验。
type CredentialJSON struct {
	ID                string
	RawID             []byte
	Typ               string
	ClientDataJSON    []byte
	AttestationObject []byte
	AuthenticatorData []byte
	Signature         []byte
	Transports        []string
	HasTransports     bool
}

func ParseCredentialJSON(obj *pyjson.Obj, registration bool) (*CredentialJSON, error) {
	if obj == nil {
		return nil, waFail("credential was not a JSON object")
	}
	cred := &CredentialJSON{}
	idRaw, ok := obj.Vals["id"].(string)
	if !ok {
		return nil, waFail("credential missing required id")
	}
	cred.ID = idRaw
	rawIDStr, ok := obj.Vals["rawId"].(string)
	if !ok {
		return nil, waFail("credential missing required rawId")
	}
	rawID, err := Base64URLDecode(rawIDStr)
	if err != nil {
		return nil, err
	}
	cred.RawID = rawID
	respObj, ok := obj.Vals["response"].(*pyjson.Obj)
	if !ok {
		return nil, waFail("credential missing required response")
	}
	cdjStr, ok := respObj.Vals["clientDataJSON"].(string)
	if !ok {
		return nil, waFail("credential response missing required clientDataJSON")
	}
	cdj, err := Base64URLDecode(cdjStr)
	if err != nil {
		return nil, err
	}
	cred.ClientDataJSON = cdj
	if registration {
		aoStr, ok := respObj.Vals["attestationObject"].(string)
		if !ok {
			return nil, waFail("credential response missing required attestationObject")
		}
		ao, err := Base64URLDecode(aoStr)
		if err != nil {
			return nil, err
		}
		cred.AttestationObject = ao
		if trRaw, present := respObj.Vals["transports"]; present {
			if arr, ok := trRaw.([]any); ok {
				cred.HasTransports = true
				for _, t := range arr {
					if s, ok := t.(string); ok {
						switch s {
						case "usb", "ble", "nfc", "internal", "hybrid", "smart-card":
							cred.Transports = append(cred.Transports, s)
						}
					}
				}
			}
		}
	} else {
		adStr, ok := respObj.Vals["authenticatorData"].(string)
		if !ok {
			return nil, waFail("credential response missing required authenticatorData")
		}
		adBytes, err := Base64URLDecode(adStr)
		if err != nil {
			return nil, err
		}
		cred.AuthenticatorData = adBytes
		sigStr, ok := respObj.Vals["signature"].(string)
		if !ok {
			return nil, waFail("credential response missing required signature")
		}
		sig, err := Base64URLDecode(sigStr)
		if err != nil {
			return nil, err
		}
		cred.Signature = sig
	}
	typRaw, _ := obj.Vals["type"].(string)
	if typRaw != "public-key" {
		return nil, waFail("credential had unexpected type")
	}
	cred.Typ = typRaw
	if attRaw, present := obj.Vals["authenticatorAttachment"]; present {
		if s, ok := attRaw.(string); ok {
			if s != "platform" && s != "cross-platform" {
				return nil, waFail("credential had unexpected authenticatorAttachment")
			}
		}
	}
	if Base64URLEncode(cred.RawID) != cred.ID {
		return nil, waFail("id and raw_id were not equivalent")
	}
	return cred, nil
}

// ---- attestation statement ----

type attStmt struct {
	sig      []byte
	x5c      [][]byte
	alg      *int64
	hasAlg   bool
	ver      string
	response []byte
	raw      *cborMap
	anyField bool // 任一已知字段非 nil（fmt=none 的判定）
}

func parseAttStmt(v any) (*attStmt, error) {
	st := &attStmt{}
	if v == nil {
		return st, nil
	}
	m, ok := v.(*cborMap)
	if !ok {
		return nil, waFail("attestation statement was not a map")
	}
	st.raw = m
	if raw, ok := m.get("sig"); ok {
		if b, ok := raw.([]byte); ok {
			st.sig = b
			st.anyField = true
		}
	}
	if raw, ok := m.get("x5c"); ok {
		if arr, ok := raw.([]any); ok {
			st.anyField = true
			for _, e := range arr {
				if b, ok := e.([]byte); ok {
					st.x5c = append(st.x5c, b)
				}
			}
		}
	}
	if raw, ok := m.get("alg"); ok {
		if n, ok := cborIntVal(raw); ok {
			st.alg = &n
			st.hasAlg = true
			st.anyField = true
		}
	}
	if raw, ok := m.get("ver"); ok {
		if s, ok := raw.(string); ok {
			st.ver = s
			st.anyField = true
		}
	}
	if raw, ok := m.get("response"); ok {
		if b, ok := raw.([]byte); ok {
			st.response = b
			st.anyField = true
		}
	}
	if _, ok := m.get("certInfo"); ok {
		st.anyField = true
	}
	if _, ok := m.get("pubArea"); ok {
		st.anyField = true
	}
	return st, nil
}

func cborIntVal(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case uint64:
		if n <= 9223372036854775807 {
			return int64(n), true
		}
	}
	return 0, false
}

// ---- 证书链校验 ----

// validateCertChain 对齐 validate_certificate_chain：无根证书
// 时直接通过（account_security 不传根 → packed/fido-u2f 恒走
// 此路）；有根时以根池 + x5c[1:] 中间证书验 leaf。
func validateCertChain(x5c [][]byte, rootPEMs [][]byte) error {
	if len(rootPEMs) == 0 {
		return nil
	}
	if len(x5c) < 1 {
		return waFail("x5c was empty")
	}
	leaf, err := x509.ParseCertificate(x5c[0])
	if err != nil {
		return waFail("could not prepare leaf cert: %v", err)
	}
	roots := x509.NewCertPool()
	for _, pemBytes := range rootPEMs {
		if !roots.AppendCertsFromPEM(pemBytes) {
			return waFail("could not prepare root certs")
		}
	}
	intermediates := x509.NewCertPool()
	for _, der := range x5c[1:] {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return waFail("could not prepare intermediate certs: %v", err)
		}
		intermediates.AddCert(cert)
	}
	_, err = leaf.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
	})
	if err != nil {
		return waFail("certificate chain could not be validated: %v", err)
	}
	return nil
}

// appleWebauthnRootCA 是 py_webauthn known_root_certs 内的
// Apple WebAuthn 根证书（PEM 原文）。
const appleWebauthnRootCA = "-----BEGIN CERTIFICATE-----\n" +
	"MIICEjCCAZmgAwIBAgIQaB0BbHo84wIlpQGUKEdXcTAKBggqhkjOPQQDAzBLMR8w\n" +
	"HQYDVQQDDBZBcHBsZSBXZWJBdXRobiBSb290IENBMRMwEQYDVQQKDApBcHBsZSBJ\n" +
	"bmMuMRMwEQYDVQQIDApDYWxpZm9ybmlhMB4XDTIwMDMxODE4MjEzMloXDTQ1MDMx\n" +
	"NTAwMDAwMFowSzEfMB0GA1UEAwwWQXBwbGUgV2ViQXV0aG4gUm9vdCBDQTETMBEG\n" +
	"A1UECgwKQXBwbGUgSW5jLjETMBEGA1UECAwKQ2FsaWZvcm5pYTB2MBAGByqGSM49\n" +
	"AgEGBSuBBAAiA2IABCJCQ2pTVhzjl4Wo6IhHtMSAzO2cv+H9DQKev3//fG59G11k\n" +
	"xu9eI0/7o6V5uShBpe1u6l6mS19S1FEh6yGljnZAJ+2GNP1mi/YK2kSXIuTHjxA/\n" +
	"pcoRf7XkOtO4o1qlcaNCMEAwDwYDVR0TAQH/BAUwAwEB/zAdBgNVHQ4EFgQUJtdk\n" +
	"2cV4wlpn0afeaxLQG2PxxtcwDgYDVR0PAQH/BAQDAgEGMAoGCCqGSM49BAMDA2cA\n" +
	"MGQCMFrZ+9DsJ1PW9hfNdBywZDsWDbWFp28it1d/5w2RPkRX3Bbn/UbDTNLx7Jr3\n" +
	"jAGGiQIwHFj+dJZYUJR786osByBelJYsVZd2GbHQu209b5RCmGQ21gpSAk9QZW4B\n" +
	"1bWeT0vT\n" +
	"-----END CERTIFICATE-----"

// ---- 注册校验 ----

// VerifiedRegistration 是注册校验的产物：凭据 ID、规范化重编码后的
// COSE 公钥字节与计数器初值，落库前不需要再解析一次。
type VerifiedRegistration struct {
	CredentialID   []byte
	PublicKeyBytes []byte // 规范化重编码后的 COSE 字节
	SignCount      uint32
}

// VerifyRegistration 对齐 verify_registration_response
// （require_user_presence=True、require_user_verification=False、
// supported algs = [-8, -7, -257]、无自定义根证书）。
func VerifyRegistration(credObj *pyjson.Obj, expectedChallenge []byte, expectedRPID, expectedOrigin string) (*VerifiedRegistration, error) {
	cred, err := ParseCredentialJSON(credObj, true)
	if err != nil {
		return nil, err
	}
	cd, err := parseClientData(cred.ClientDataJSON)
	if err != nil {
		return nil, err
	}
	if err := cd.checkCommon("webauthn.create", expectedChallenge, expectedOrigin); err != nil {
		return nil, err
	}
	attVal, err := cborParseFull(cred.AttestationObject)
	if err != nil {
		return nil, err
	}
	attMap, ok := attVal.(*cborMap)
	if !ok {
		return nil, waFail("attestationObject was not a dict")
	}
	fmtRaw, hasFmt := attMap.get("fmt")
	authDataRaw, hasAuth := attMap.get("authData")
	if !hasFmt || !hasAuth {
		return nil, waFail("attestationObject missing required property")
	}
	authDataBytes, ok := authDataRaw.([]byte)
	if !ok {
		return nil, waFail("attestationObject authData was not bytes")
	}
	ad, err := parseAuthenticatorData(authDataBytes)
	if err != nil {
		return nil, err
	}
	rpHash := sha256.Sum256([]byte(expectedRPID))
	if !bytes.Equal(ad.rpIDHash, rpHash[:]) {
		return nil, waFail("Unexpected RP ID hash")
	}
	if !ad.up {
		return nil, waFail("User presence was required, but was not present during attestation")
	}
	if !ad.hasAttest {
		return nil, waFail("Authenticator did not provide attested credential data")
	}
	if len(ad.credID) == 0 {
		return nil, waFail("Authenticator did not provide a credential ID")
	}
	if len(ad.credPubKey) == 0 {
		return nil, waFail("Authenticator did not provide a credential public key")
	}
	if len(ad.aaguid) == 0 {
		return nil, waFail("Authenticator did not provide an AAGUID")
	}
	decoded, err := decodeCOSEKey(ad.credPubKey)
	if err != nil {
		return nil, err
	}
	if decoded.alg != -8 && decoded.alg != -7 && decoded.alg != -257 {
		return nil, waFail("Unsupported credential public key alg %d", decoded.alg)
	}
	fmtStr, isStr := fmtRaw.(string)
	if !isStr {
		return nil, waFail("malformed attestation type")
	}
	var stmt *attStmt
	if stmtRaw, present := attMap.get("attStmt"); present {
		stmt, err = parseAttStmt(stmtRaw)
		if err != nil {
			return nil, err
		}
	} else {
		stmt = &attStmt{}
	}
	clientHash := sha256.Sum256(cred.ClientDataJSON)
	verificationData := append(append([]byte{}, authDataBytes...), clientHash[:]...)

	switch fmtStr {
	case "none":
		if stmt.anyField {
			return nil, waFail("None attestation had unexpected attestation statement")
		}
	case "packed":
		if err := verifyPacked(stmt, verificationData, ad.credPubKey); err != nil {
			return nil, err
		}
	case "fido-u2f":
		if err := verifyFIDOU2F(stmt, cred.ClientDataJSON, ad, decoded); err != nil {
			return nil, err
		}
	case "apple":
		if err := verifyApple(stmt, authDataBytes, clientHash, ad.credPubKey, decoded); err != nil {
			return nil, err
		}
	case "android-key", "android-safetynet", "tpm":
		// DV-52：三格式未移植，恒校验失败（Python 对合法凭据
		// 会放行，差异已登记）。
		return nil, waFail("Unsupported attestation type %q (not ported, DV-52)", fmtStr)
	default:
		return nil, waFail("Unsupported attestation type %q", fmtStr)
	}
	return &VerifiedRegistration{
		CredentialID:   ad.credID,
		PublicKeyBytes: ad.credPubKey,
		SignCount:      ad.signCount,
	}, nil
}

func verifyPacked(stmt *attStmt, verificationData, credPubKeyBytes []byte) error {
	if len(stmt.sig) == 0 {
		return waFail("Attestation statement was missing signature (Packed)")
	}
	if !stmt.hasAlg {
		return waFail("Attestation statement was missing algorithm (Packed)")
	}
	if len(stmt.x5c) > 0 {
		if err := validateCertChain(stmt.x5c, nil); err != nil {
			return err
		}
		cert, err := x509.ParseCertificate(stmt.x5c[0])
		if err != nil {
			return waFail("could not parse attestation cert (Packed): %v", err)
		}
		if err := verifySignature(cert.PublicKey, *stmt.alg, stmt.sig, verificationData); err != nil {
			return waFail("Could not verify attestation statement signature (Packed)")
		}
		return nil
	}
	decoded, err := decodeCOSEKey(credPubKeyBytes)
	if err != nil {
		return err
	}
	if decoded.alg != *stmt.alg {
		return waFail("Credential public key alg %d did not equal attestation statement alg %d", decoded.alg, *stmt.alg)
	}
	pub, err := decoded.cryptoPublicKey()
	if err != nil {
		return err
	}
	if err := verifySignature(pub, *stmt.alg, stmt.sig, verificationData); err != nil {
		return waFail("Could not verify attestation statement signature (Packed|Self)")
	}
	return nil
}

func verifyFIDOU2F(stmt *attStmt, clientDataJSON []byte, ad *authData, decoded *coseKey) error {
	if len(stmt.sig) == 0 {
		return waFail("Attestation statement was missing signature (FIDO-U2F)")
	}
	if len(stmt.x5c) == 0 {
		return waFail("Attestation statement was missing certificate (FIDO-U2F)")
	}
	if len(stmt.x5c) > 1 {
		return waFail("Attestation statement contained too many certificates (FIDO-U2F)")
	}
	if err := validateCertChain(stmt.x5c, nil); err != nil {
		return err
	}
	allZero := true
	for _, b := range ad.aaguid {
		if b != 0 {
			allZero = false
		}
	}
	if !allZero {
		return waFail("AAGUID was not all zeroes (FIDO-U2F)")
	}
	cert, err := x509.ParseCertificate(stmt.x5c[0])
	if err != nil {
		return waFail("could not parse leaf cert (FIDO-U2F): %v", err)
	}
	leafPub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok {
		return waFail("Leaf cert was not an EC2 certificate (FIDO-U2F)")
	}
	if leafPub.Curve != elliptic.P256() {
		return waFail("Leaf cert did not use P-256 curve (FIDO-U2F)")
	}
	if decoded.kty != 2 {
		return waFail("Credential public key was not EC2 (FIDO-U2F)")
	}
	publicKeyU2F := append([]byte{0x04}, decoded.x...)
	publicKeyU2F = append(publicKeyU2F, decoded.y...)
	clientHash := sha256.Sum256(clientDataJSON)
	verificationData := []byte{0x00}
	verificationData = append(verificationData, ad.rpIDHash...)
	verificationData = append(verificationData, clientHash[:]...)
	verificationData = append(verificationData, ad.credID...)
	verificationData = append(verificationData, publicKeyU2F...)
	if err := verifySignature(leafPub, -7, stmt.sig, verificationData); err != nil {
		return waFail("Could not verify attestation statement signature (FIDO-U2F)")
	}
	return nil
}

func verifyApple(stmt *attStmt, authDataBytes []byte, clientHash [32]byte, credPubKeyBytes []byte, decoded *coseKey) error {
	if len(stmt.x5c) == 0 {
		return waFail("Attestation statement was missing x5c (Apple)")
	}
	if err := validateCertChain(stmt.x5c, [][]byte{[]byte(appleWebauthnRootCA)}); err != nil {
		return err
	}
	nonceToHash := append(append([]byte{}, authDataBytes...), clientHash[:]...)
	nonce := sha256.Sum256(nonceToHash)
	cert, err := x509.ParseCertificate(stmt.x5c[0])
	if err != nil {
		return waFail("could not parse attestation cert (Apple): %v", err)
	}
	oid := []int{1, 2, 840, 113635, 100, 8, 2}
	var extValue []byte
	found := false
	for _, ext := range cert.Extensions {
		if ext.Id.Equal(oid) {
			extValue = ext.Value
			found = true
			break
		}
	}
	if !found {
		return waFail("Certificate missing extension 1.2.840.113635.100.8.2 (Apple)")
	}
	if len(extValue) < 6 || !bytes.Equal(extValue[6:], nonce[:]) {
		return waFail("Certificate nonce was not expected value (Apple)")
	}
	certSPKI, err := spkiDER(cert.PublicKey)
	if err != nil {
		return waFail("could not encode cert public key (Apple): %v", err)
	}
	credPub, err := decoded.cryptoPublicKey()
	if err != nil {
		return err
	}
	credSPKI, err := spkiDER(credPub)
	if err != nil {
		return waFail("could not encode credential public key (Apple): %v", err)
	}
	if !bytes.Equal(certSPKI, credSPKI) {
		return waFail("Certificate public key did not match credential public key (Apple)")
	}
	return nil
}

// ---- 认证校验 ----

// VerifyAuthentication 对齐 verify_authentication_response
// （require_user_verification=False）。返回 new_sign_count。
func VerifyAuthentication(credObj *pyjson.Obj, expectedChallenge []byte, expectedRPID, expectedOrigin string, credPubKeyBytes []byte, currentSignCount int64) (uint32, error) {
	cred, err := ParseCredentialJSON(credObj, false)
	if err != nil {
		return 0, err
	}
	cd, err := parseClientData(cred.ClientDataJSON)
	if err != nil {
		return 0, err
	}
	if err := cd.checkCommon("webauthn.get", expectedChallenge, expectedOrigin); err != nil {
		return 0, err
	}
	ad, err := parseAuthenticatorData(cred.AuthenticatorData)
	if err != nil {
		return 0, err
	}
	rpHash := sha256.Sum256([]byte(expectedRPID))
	if !bytes.Equal(ad.rpIDHash, rpHash[:]) {
		return 0, waFail("Unexpected RP ID hash")
	}
	if !ad.up {
		return 0, waFail("User was not present during authentication")
	}
	if (ad.signCount > 0 || currentSignCount > 0) && int64(ad.signCount) <= currentSignCount {
		return 0, waFail("Response sign count of %d was not greater than current count of %d", ad.signCount, currentSignCount)
	}
	clientHash := sha256.Sum256(cred.ClientDataJSON)
	signatureBase := append(append([]byte{}, cred.AuthenticatorData...), clientHash[:]...)
	decoded, err := decodeCOSEKey(credPubKeyBytes)
	if err != nil {
		return 0, err
	}
	pub, err := decoded.cryptoPublicKey()
	if err != nil {
		return 0, err
	}
	if err := verifySignature(pub, decoded.alg, cred.Signature, signatureBase); err != nil {
		return 0, waFail("Could not verify authentication signature")
	}
	return ad.signCount, nil
}
