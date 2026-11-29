// Command parity 是迁移对拍命令行：把同一份请求清单分别打旧/新两个服务，
// 逐条比对状态码与响应体，输出 diff 摘要与通过/失败计数；有失败时退出码为 1。
//
// 用法：
//
//	parity -old http://127.0.0.1:8000 -new http://127.0.0.1:8080 \
//	       -file cases.json -ignore timestamp,request_id
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/parity"
)

func main() {
	oldBase := flag.String("old", "", "base URL of the old (Python) service")
	newBase := flag.String("new", "", "base URL of the new (Go) service")
	file := flag.String("file", "", "path to the request case list (JSON)")
	ignore := flag.String("ignore", "timestamp", "comma-separated volatile JSON keys to ignore")
	timeout := flag.Duration("timeout", 15*time.Second, "per-request timeout")
	flag.Parse()

	if *oldBase == "" || *newBase == "" || *file == "" {
		fmt.Fprintln(os.Stderr, "usage: parity -old <url> -new <url> -file <cases.json> [-ignore timestamp,...]")
		os.Exit(2)
	}
	data, err := os.ReadFile(*file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read case file:", err)
		os.Exit(2)
	}
	cases, err := parity.LoadCases(data)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	ignoreSet := map[string]bool{}
	for _, k := range strings.Split(*ignore, ",") {
		if k = strings.TrimSpace(k); k != "" {
			ignoreSet[k] = true
		}
	}

	ctx := context.Background()
	client := &http.Client{Timeout: *timeout}
	results := parity.Run(ctx, client, *oldBase, *newBase, cases, ignoreSet)
	for _, r := range results {
		if r.Pass {
			fmt.Printf("PASS %s\n", r.Name)
		} else {
			fmt.Printf("FAIL %s\n", r.Name)
			for _, d := range r.Details {
				fmt.Printf("     %s\n", d)
			}
		}
	}
	pass, fail := parity.Summarize(results)
	fmt.Printf("---\nparity: %d passed, %d failed, %d total\n", pass, fail, len(results))
	if fail > 0 {
		os.Exit(1)
	}
}
