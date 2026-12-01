// Package pathalias 是 cedar backend/emby_server/path_alias.py
// 的 Go 形态：通知/播报文案里的内部路径 → 显示名替换。规则来自
// library_sources.display_name（来源级优先）与 storage_mounts.name
// （挂载级）；任何失败都回落原文，绝不拖挂通知链路。
package pathalias

import (
	"context"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Querier 抽象 pgxpool.Pool 与 pgx.Tx。
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Rule 是一条 (内部路径前缀, 显示名) 规则。
type Rule struct {
	Prefix  string
	Display string
}

// pathTail 对齐 _PATH_TAIL：路径 token 的结尾字符集（空白与
// 中英文标点之外）。
const pathTail = `[^\s，。；：、（）《》"'「」『』<>]*`

func normSub(subPath string) string {
	s := strings.TrimSpace(subPath)
	if s == "" || s == "/" {
		return ""
	}
	if strings.HasPrefix(s, "/") {
		return s
	}
	return "/" + s
}

// BuildRules 对齐 build_alias_rules：来源级在前、挂载级在后，
// 同前缀先到先得，最后按前缀长度降序（稳定排序）。
func BuildRules(ctx context.Context, q Querier) ([]Rule, error) {
	var rules []Rule
	seen := map[string]bool{}
	add := func(prefix, display string) {
		prefix = strings.TrimSpace(prefix)
		display = strings.TrimSpace(display)
		if prefix == "" || display == "" || seen[prefix] {
			return
		}
		seen[prefix] = true
		rules = append(rules, Rule{Prefix: prefix, Display: display})
	}
	rows, err := q.Query(ctx,
		`SELECT mount_id, sub_path, display_name FROM library_sources`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var mountID *int64
		var subPath, display *string
		if err := rows.Scan(&mountID, &subPath, &display); err != nil {
			rows.Close()
			return nil, err
		}
		name := ""
		if display != nil {
			name = strings.TrimSpace(*display)
		}
		if name == "" {
			continue
		}
		sub := ""
		if subPath != nil {
			sub = *subPath
		}
		if mountID == nil {
			add(strings.TrimSpace(sub), name)
		} else {
			add("mount://"+itoa(*mountID)+normSub(sub), name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	mrows, err := q.Query(ctx, `SELECT id, name, path FROM storage_mounts`)
	if err != nil {
		return nil, err
	}
	defer mrows.Close()
	for mrows.Next() {
		var id int64
		var name, path *string
		if err := mrows.Scan(&id, &name, &path); err != nil {
			return nil, err
		}
		n := ""
		if name != nil {
			n = strings.TrimSpace(*name)
		}
		if n == "" {
			continue
		}
		add("mount://"+itoa(id), n)
		mpath := ""
		if path != nil {
			mpath = strings.TrimSpace(*path)
		}
		if len([]rune(mpath)) >= 3 {
			add(mpath, n)
		}
	}
	if err := mrows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(rules, func(i, j int) bool {
		return len([]rune(rules[i].Prefix)) > len([]rune(rules[j].Prefix))
	})
	return rules, nil
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func join(display, rest string) string {
	if rest == "" {
		return display
	}
	if strings.HasPrefix(rest, "/") || strings.HasSuffix(display, "/") {
		return display + rest
	}
	return display + "/" + rest
}

// AliasPath 对齐 alias_path：最长前缀命中 → 显示名 + 剩余。
func AliasPath(p string, rules []Rule) string {
	for _, r := range rules {
		if p == r.Prefix {
			return r.Display
		}
		if strings.HasPrefix(p, r.Prefix+"/") {
			return join(r.Display, p[len(r.Prefix):])
		}
	}
	return p
}

// AliasText 对齐 alias_text：文中出现的内部路径逐个换名。
func AliasText(text string, rules []Rule) string {
	out := text
	if out == "" || len(rules) == 0 {
		return out
	}
	for _, r := range rules {
		pattern := regexp.MustCompile(regexp.QuoteMeta(r.Prefix) + pathTail)
		prefix, display := r.Prefix, r.Display
		out = pattern.ReplaceAllStringFunc(out, func(token string) string {
			rest := token[len(prefix):]
			if rest != "" && !strings.HasPrefix(rest, "/") {
				return token
			}
			return join(display, rest)
		})
	}
	return out
}

// AliasTextWithDB 对齐 alias_text_with_db：建规则 + 换名；
// 任何异常都原样返回原文。
func AliasTextWithDB(ctx context.Context, q Querier, text string) string {
	if q == nil || text == "" {
		return text
	}
	rules, err := BuildRules(ctx, q)
	if err != nil || len(rules) == 0 {
		return text
	}
	return AliasText(text, rules)
}

// AliasPathWithDB 对齐 alias_path_with_db。
func AliasPathWithDB(ctx context.Context, q Querier, path string) string {
	if q == nil || path == "" {
		return path
	}
	rules, err := BuildRules(ctx, q)
	if err != nil || len(rules) == 0 {
		return path
	}
	return AliasPath(path, rules)
}
