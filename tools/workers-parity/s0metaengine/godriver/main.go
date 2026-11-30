// Go 侧驱动：读 scenario.json，用 internal/metasources.Merge 对每组
// Hit 输入做归并，输出与 Python 侧同形状的结果 JSON。
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/yunhaiadmin/aetrix-go/internal/metasources"
)

type scenarioHit struct {
	Source        string            `json:"source"`
	Title         string            `json:"title"`
	OriginalTitle string            `json:"original_title"`
	Overview      string            `json:"overview"`
	Genres        []string          `json:"genres"`
	Rating        *float64          `json:"rating"`
	Year          *int              `json:"year"`
	Poster        *string           `json:"poster"`
	Lang          string            `json:"lang"`
	ExternalIDs   map[string]string `json:"external_ids"`
}

type scenarioCase struct {
	Name          string        `json:"name"`
	PreferChinese bool          `json:"prefer_chinese"`
	Hits          []scenarioHit `json:"hits"`
}

type scenario struct {
	Cases []scenarioCase `json:"cases"`
}

type caseResult struct {
	Name        string            `json:"name"`
	Fields      map[string]any    `json:"fields"`
	ExternalIDs map[string]string `json:"external_ids"`
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: godriver <scenario.json> <out.json>")
		os.Exit(2)
	}
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	var sc scenario
	if err := json.Unmarshal(raw, &sc); err != nil {
		panic(err)
	}
	var results []caseResult
	for _, c := range sc.Cases {
		var hits []*metasources.Hit
		for _, h := range c.Hits {
			hits = append(hits, &metasources.Hit{
				Source: h.Source, Title: h.Title, OriginalTitle: h.OriginalTitle,
				Overview: h.Overview, Genres: h.Genres, Rating: h.Rating,
				Year: h.Year, Poster: h.Poster, Lang: h.Lang,
				ExternalIDs: h.ExternalIDs,
			})
		}
		result := &metasources.CollectResult{
			PreferChinese: c.PreferChinese,
			Fields:        map[string]any{},
			ExternalIDs:   map[string]string{},
		}
		metasources.Merge(result, hits)
		results = append(results, caseResult{
			Name: c.Name, Fields: result.Fields, ExternalIDs: result.ExternalIDs,
		})
	}
	out, err := json.MarshalIndent(results, "", " ")
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(os.Args[2], out, 0o644); err != nil {
		panic(err)
	}
	fmt.Printf("go merge: %d cases -> %s\n", len(results), os.Args[2])
}
