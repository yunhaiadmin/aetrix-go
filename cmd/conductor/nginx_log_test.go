package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// L-087/L-064 守卫：nginx 访问日志不许记完整 $request（弹幕 token
// 在路径段、播放签名/api_key 在 query，明文落宿主机日志）；死上游
// aetrix_backend（aetrix-api:8000）零引用却每约 30 秒一条 DNS
// 解析失败噪音，整块删除、BACKEND_HOST 渲染管线一并退役。
//
// 脱敏行为不只查字符串在位：把 nginx.conf 里 map 链的正则与替换
// 模板逐条抽出来按文件顺序在 Go 里套用（所用形态 RE2 与 PCRE
// 同义），样本 URI 过链后断言秘密消失、非秘密部分原样保留。

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

// mapRuleRe 抽 map 块里的一条正则规则行：~[*]["]<正则>["]  ["]$pre...["];
// （正则含 } 时 nginx 要求整串引号包裹，见 danmu 规则的 {32}。）
var mapRuleRe = regexp.MustCompile(`(?m)^\s*"?~(\*?)(\S+?)"?\s+"?(\$pre\S*?)"?;$`)

func applyNginxLogMaps(t *testing.T, conf, uri string) string {
	t.Helper()
	rules := mapRuleRe.FindAllStringSubmatch(conf, -1)
	if len(rules) == 0 {
		t.Fatalf("nginx.conf has no map regex rules, want redaction chain")
	}
	out := uri
	for _, rule := range rules {
		pattern := rule[2]
		if rule[1] == "*" {
			pattern = "(?i)" + pattern
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			t.Fatalf("compile map pattern %q: %v", pattern, err)
		}
		// nginx 替换模板 $pre...$post 转 Go Expand 形态 ${pre}...${post}
		tmpl := strings.ReplaceAll(rule[3], "$pre", "${pre}")
		tmpl = strings.ReplaceAll(tmpl, "$post", "${post}")
		out = re.ReplaceAllString(out, tmpl)
	}
	return out
}

func TestNginxAccessLogRedactsSecrets(t *testing.T) {
	conf := readRepoFile(t, filepath.Join("docker", "nginx.conf"))

	if strings.Contains(conf, `"$request"`) {
		t.Errorf("log_format still logs raw $request (full URI with secrets)")
	}
	if !strings.Contains(conf, `"$request_method $aetrix_log_uri $server_protocol"`) {
		t.Errorf("log_format missing redacted request line $request_method $aetrix_log_uri $server_protocol")
	}

	const danmuToken = "0123456789abcdef0123456789abcdef"
	cases := []struct {
		uri     string
		want    string
		secrets []string
	}{
		{
			uri:     "/api/v1/danmu/" + danmuToken + "/api/v2/search/anime?keyword=test",
			want:    "/api/v1/danmu/{id}/api/v2/search/anime?keyword=test",
			secrets: []string{danmuToken},
		},
		{
			uri:     "/api/v1/danmu/" + danmuToken,
			want:    "/api/v1/danmu/{id}",
			secrets: []string{danmuToken},
		},
		{
			uri:     "/api/v1/danmu/" + danmuToken + "/?animeId=42",
			want:    "/api/v1/danmu/{id}/?animeId=42",
			secrets: []string{danmuToken},
		},
		{
			// 播放流地址同带 api_key 与 sign，两处都必须掩掉，
			// 非秘密参数（static/uid/exp）原样保留。
			uri:     "/emby/Videos/guid123/stream.mkv?static=true&api_key=SECRETKEY&uid=1&exp=2&sign=SECRETSIGN",
			want:    "/emby/Videos/guid123/stream.mkv?static=true&api_key=***&uid=1&exp=2&sign=***",
			secrets: []string{"SECRETKEY", "SECRETSIGN"},
		},
		{
			uri:     "/emby/Videos/guid123/stream.mkv?sign=SECRETSIGN&api_key=SECRETKEY",
			want:    "/emby/Videos/guid123/stream.mkv?sign=***&api_key=***",
			secrets: []string{"SECRETKEY", "SECRETSIGN"},
		},
		{
			uri:     "/tg-login?token=SECRETTOKEN&next=/library",
			want:    "/tg-login?token=***&next=/library",
			secrets: []string{"SECRETTOKEN"},
		},
		{
			uri:     "/ws/7?token=SECRETTOKEN",
			want:    "/ws/7?token=***",
			secrets: []string{"SECRETTOKEN"},
		},
		{
			uri:     "/api/admin/magic-login?key=SECRETMAGIC",
			want:    "/api/admin/magic-login?key=***",
			secrets: []string{"SECRETMAGIC"},
		},
		{
			uri:  "/api/health?detail=true",
			want: "/api/health?detail=true",
		},
		{
			uri:  "/emby/Items?SearchTerm=hello&Limit=20",
			want: "/emby/Items?SearchTerm=hello&Limit=20",
		},
	}
	for _, tc := range cases {
		got := applyNginxLogMaps(t, conf, tc.uri)
		if got != tc.want {
			t.Errorf("redact(%q) = %q, want %q", tc.uri, got, tc.want)
		}
		for _, secret := range tc.secrets {
			if strings.Contains(got, secret) {
				t.Errorf("redact(%q) still contains secret %q: %q", tc.uri, secret, got)
			}
		}
	}
}

func TestNginxDeadBackendUpstreamRemoved(t *testing.T) {
	conf := readRepoFile(t, filepath.Join("docker", "nginx.conf"))
	for _, banned := range []string{"aetrix_backend", "aetrix-api", "BACKEND_HOST"} {
		if strings.Contains(conf, banned) {
			t.Errorf("nginx.conf still references dead backend %q", banned)
		}
	}
	// BACKEND_HOST 渲染管线随死上游一并退役：现行 compose、
	// Dockerfile 与启动钩子都不许再提它（deploy/archive 是回滚
	// 存档，不在此列）。
	for _, rel := range []string{
		filepath.Join("deploy", "docker-compose.app.yml"),
		filepath.Join("deploy", "Dockerfile.app"),
		filepath.Join("docker", "web-entrypoint.sh"),
	} {
		if body := readRepoFile(t, rel); strings.Contains(body, "BACKEND_HOST") {
			t.Errorf("%s still references BACKEND_HOST", rel)
		}
	}
}

// TestTLSBridgeAccessLogRedactSnippet（L-087 残留）：app 侧 nginx
// 已脱敏（#350），但宿主机 tls-bridge 的 /opt/aetrix-tls/nginx.conf
// 不在仓库、仍记完整 URI（sign/api_key/弹幕 token 明文）且容器
// 无日志轮转（json.log 已 142M 无上限累积）。仓库侧落地脱敏
// snippet＋DEPLOY.md 生产执行步骤，守卫钉住：snippet 的 map 链
// 与 app 侧同口径真脱敏、log_format 不记 $request、runbook 含
// 日志轮转参数。生产执行本身不在 PR 内（宿主机改动须 parent
// 按 runbook 操作，见 DEPLOY.md「tls-bridge 日志卫生」）。
func TestTLSBridgeAccessLogRedactSnippet(t *testing.T) {
	snippet := readRepoFile(t, filepath.Join("deploy", "tls-bridge", "access-log-redact.conf"))
	if strings.Contains(snippet, `"$request"`) {
		t.Errorf("tls snippet still logs raw $request")
	}
	if !strings.Contains(snippet, "log_format aetrix_timed") ||
		!strings.Contains(snippet, `"$request_method $aetrix_log_uri $server_protocol"`) {
		t.Errorf("tls snippet missing aetrix_timed log_format with redacted URI")
	}
	const danmuToken = "0123456789abcdef0123456789abcdef"
	cases := []struct{ uri, want string }{
		{"/api/v1/danmu/" + danmuToken + "/api/v2/search/anime?keyword=test",
			"/api/v1/danmu/{id}/api/v2/search/anime?keyword=test"},
		{"/emby/Videos/guid123/stream.mkv?static=true&api_key=SECRETKEY&uid=1&sign=SECRETSIGN",
			"/emby/Videos/guid123/stream.mkv?static=true&api_key=***&uid=1&sign=***"},
		{"/tg-login?token=SECRETTOKEN&next=/library", "/tg-login?token=***&next=/library"},
		{"/api/admin/magic-login?key=SECRETMAGIC", "/api/admin/magic-login?key=***"},
		{"/api/health?detail=true", "/api/health?detail=true"},
	}
	for _, tc := range cases {
		if got := applyNginxLogMaps(t, snippet, tc.uri); got != tc.want {
			t.Errorf("tls redact(%q) = %q, want %q", tc.uri, got, tc.want)
		}
	}
	deploy := readRepoFile(t, filepath.Join("deploy", "DEPLOY.md"))
	for _, want := range []string{"tls-bridge", "access-log-redact.conf", "max-size=10m", "max-file=5"} {
		if !strings.Contains(deploy, want) {
			t.Errorf("DEPLOY.md missing tls-bridge log hygiene step %q", want)
		}
	}
}

// emby 灰云直连明文跳转守卫（2026-12-29）：map 判定 + server 级
// 301 + ACME 放行三件套在位，删任一即红（直连 http 登录密码裸奔）。
func TestNginxEmbyHTTPRedirect(t *testing.T) {
	conf := readRepoFile(t, filepath.Join("docker", "nginx.conf"))
	for _, want := range []string{
		`map "$host:$http_x_forwarded_proto:$request_uri" $aetrix_emby_http_redirect`,
		`acme-challenge/" 0;`,
		"if ($aetrix_emby_http_redirect)",
		"return 301 https://$host$request_uri;",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("nginx.conf missing emby http redirect piece %q", want)
		}
	}
}
