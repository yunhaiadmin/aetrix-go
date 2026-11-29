// Package parity 是迁移对拍工具的核心：同一批请求分别打旧（Python）与
// 新（Go）两个服务，逐条比对状态码与响应体，给出 diff 摘要与通过/失败计数。
//
// 响应体比对口径：
//   - 两边都能解析为 JSON 时做语义比对：先递归剔除可配置的易变字段
//     （默认 timestamp），再逐路径比对，差异以 "路径: 旧值 -> 新值" 列出；
//   - 否则按字节比对。
package parity

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// Case 是一条对拍请求。
type Case struct {
	Name    string            `json:"name"`
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
}

// CaseFile 是请求清单文件的形状（也接受顶层直接是数组）。
type CaseFile struct {
	Cases []Case `json:"cases"`
}

// Result 是一条对拍结论。
type Result struct {
	Name    string
	Pass    bool
	Details []string
}

// LoadCases 从 JSON 文件读请求清单，兼容 {"cases":[...]} 与 [...] 两种形状。
func LoadCases(data []byte) ([]Case, error) {
	var cf CaseFile
	if err := json.Unmarshal(data, &cf); err == nil && cf.Cases != nil {
		return cf.Cases, nil
	}
	var arr []Case
	if err := json.Unmarshal(data, &arr); err != nil {
		return nil, fmt.Errorf("parse case file: %w", err)
	}
	return arr, nil
}

// Run 对每个 case 依次请求 oldBase 与 newBase 并比对。
// ignore 是要剔除的易变字段名集合（按 JSON 键名递归剔除）。
func Run(ctx context.Context, client *http.Client, oldBase, newBase string, cases []Case, ignore map[string]bool) []Result {
	results := make([]Result, 0, len(cases))
	for _, c := range cases {
		results = append(results, runOne(ctx, client, oldBase, newBase, c, ignore))
	}
	return results
}

type response struct {
	status int
	body   []byte
	err    error
}

func doReq(ctx context.Context, client *http.Client, base string, c Case) response {
	var body io.Reader
	if c.Body != "" {
		body = strings.NewReader(c.Body)
	}
	req, err := http.NewRequestWithContext(ctx, c.Method, strings.TrimSuffix(base, "/")+c.Path, body)
	if err != nil {
		return response{err: err}
	}
	for k, v := range c.Headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return response{err: err}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return response{err: err}
	}
	return response{status: resp.StatusCode, body: b}
}

func runOne(ctx context.Context, client *http.Client, oldBase, newBase string, c Case, ignore map[string]bool) Result {
	name := c.Name
	if name == "" {
		name = c.Method + " " + c.Path
	}
	res := Result{Name: name, Pass: true}
	oldR := doReq(ctx, client, oldBase, c)
	newR := doReq(ctx, client, newBase, c)
	if oldR.err != nil || newR.err != nil {
		res.Pass = false
		res.Details = append(res.Details, fmt.Sprintf("request error: old=%v new=%v", oldR.err, newR.err))
		return res
	}
	if oldR.status != newR.status {
		res.Pass = false
		res.Details = append(res.Details, fmt.Sprintf("status: %d -> %d", oldR.status, newR.status))
	}
	res.Details = append(res.Details, diffBodies(oldR.body, newR.body, ignore)...)
	if len(res.Details) > 0 {
		res.Pass = false
	}
	return res
}

// diffBodies 返回两段响应体的差异摘要（空切片表示一致）。
func diffBodies(oldBody, newBody []byte, ignore map[string]bool) []string {
	var oldJSON, newJSON any
	oldIsJSON := json.Unmarshal(oldBody, &oldJSON) == nil
	newIsJSON := json.Unmarshal(newBody, &newJSON) == nil
	if oldIsJSON && newIsJSON {
		oldFlat := map[string]string{}
		newFlat := map[string]string{}
		flatten("", stripIgnored(oldJSON, ignore), oldFlat)
		flatten("", stripIgnored(newJSON, ignore), newFlat)
		keys := map[string]bool{}
		for k := range oldFlat {
			keys[k] = true
		}
		for k := range newFlat {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		var diffs []string
		for _, k := range sorted {
			ov, ook := oldFlat[k]
			nv, nook := newFlat[k]
			switch {
			case !ook:
				diffs = append(diffs, fmt.Sprintf("%s: <missing> -> %s", k, nv))
			case !nook:
				diffs = append(diffs, fmt.Sprintf("%s: %s -> <missing>", k, ov))
			case ov != nv:
				diffs = append(diffs, fmt.Sprintf("%s: %s -> %s", k, ov, nv))
			}
		}
		return diffs
	}
	if !bytes.Equal(oldBody, newBody) {
		return []string{fmt.Sprintf("body bytes differ: %q -> %q", truncate(oldBody), truncate(newBody))}
	}
	return nil
}

func stripIgnored(v any, ignore map[string]bool) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			if ignore[k] {
				continue
			}
			out[k] = stripIgnored(val, ignore)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = stripIgnored(val, ignore)
		}
		return out
	default:
		return v
	}
}

func flatten(prefix string, v any, out map[string]string) {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			flatten(joinPath(prefix, k), val, out)
		}
	case []any:
		for i, val := range t {
			flatten(fmt.Sprintf("%s[%d]", prefix, i), val, out)
		}
	default:
		b, _ := json.Marshal(v)
		out[prefix] = truncate(b)
	}
}

func joinPath(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func truncate(b []byte) string {
	const max = 120
	s := string(b)
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

// Summarize 统计通过/失败数。
func Summarize(results []Result) (pass, fail int) {
	for _, r := range results {
		if r.Pass {
			pass++
		} else {
			fail++
		}
	}
	return pass, fail
}
