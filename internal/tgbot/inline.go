// inline.go 对齐 tg_bot/inline_search.py：内联搜片
// （@bot 片名 → 站内片库卡片）。
package tgbot

import (
	"context"
	"fmt"
	"strings"

	"github.com/yunhaiadmin/aetrix-go/internal/dbx"
)

const (
	inlineResultLimit    = 15
	inlineMinQueryLength = 2
	inlineCandidateLimit = 500
	inlineCacheHit       = 30
	inlineCacheGuide     = 5
)

var inlineTypeText = map[string]string{"movie": "电影", "series": "剧集"}

// SearchInlineItems 对齐 inline_search.search_items。
func (b *Bot) SearchInlineItems(ctx context.Context, user *BotUser, term string, limit int) []*Item {
	if limit <= 0 {
		limit = inlineResultLimit
	}
	scopeSet, restricted := b.EffectiveScopeIDsSafe(ctx, user)
	variants := SearchVariants(term)
	if len(variants) == 0 {
		return nil
	}
	var conds []string
	var args []any
	for _, v := range variants {
		// 用户词按字面量匹配：%/_ 转义（与站内搜索两面同
		// 口径，dbx.EscapeLike 唯一实现）。
		like := dbx.LikeContains(v)
		for _, col := range []string{"name", "original_title", "sort_name", "aliases", "pinyin_full", "pinyin_initials", "pinyin_initials_variants"} {
			args = append(args, like)
			conds = append(conds, fmt.Sprintf(`%s ILIKE $%d ESCAPE '\'`, col, len(args)))
		}
	}
	q := `SELECT ` + itemCols + ` FROM emby_items
	       WHERE is_hidden = false AND deleted_at IS NULL
	         AND merged_into_id IS NULL AND item_type IN ('movie', 'series')`
	if restricted {
		if len(scopeSet) == 0 {
			return nil
		}
		ids := make([]int64, 0, len(scopeSet))
		for id := range scopeSet {
			ids = append(ids, id)
		}
		args = append(args, ids)
		q += fmt.Sprintf(` AND (library_id IS NULL OR library_id = ANY($%d))`, len(args))
	}
	q += ` AND (` + strings.Join(conds, " OR ") + `)`
	q += ` ORDER BY sort_name ASC LIMIT 500`
	rows, err := b.Pool.Query(ctx, q, args...)
	if err != nil {
		return nil
	}
	items, err := scanItems(rows)
	if err != nil {
		return nil
	}
	ranked := RankItems(items, term)
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	return ranked
}

func (b *Bot) inlineThumbURL(ctx context.Context, item *Item) string {
	base := strings.TrimRight(strings.TrimSpace(b.GetCfg(ctx, "site_url", "")), "/")
	url := ImageURL(base, item, "Primary")
	if strings.HasPrefix(url, "http") {
		return url
	}
	return ""
}

func (b *Bot) inlineSiteMarkup(ctx context.Context) map[string]any {
	base := strings.TrimRight(strings.TrimSpace(b.GetCfg(ctx, "site_url", "")), "/")
	if base == "" {
		return nil
	}
	return markup([]map[string]any{urlBtn("🌐 打开站内", base)})
}

func (b *Bot) buildInlineResult(ctx context.Context, item *Item, mk map[string]any) map[string]any {
	typeText, ok := inlineTypeText[item.ItemType]
	if !ok {
		typeText = item.ItemType
	}
	descParts := []string{typeText}
	headline := item.Name
	if item.ProductionYear != nil && *item.ProductionYear != 0 {
		descParts = append(descParts, fmt.Sprintf("%d", *item.ProductionYear))
		headline = fmt.Sprintf("%s（%d）", item.Name, *item.ProductionYear)
	}
	text := fmt.Sprintf("🎬 <b>%s</b>\n· 🏷️ 类型 | %s\n在站内片库里有这部，打开站内搜片名即可观看。",
		escHTML(headline), escHTML(typeText))
	result := map[string]any{
		"type":        "article",
		"id":          fmt.Sprintf("m%d", item.ID),
		"title":       item.Name,
		"description": strings.Join(descParts, " · "),
		"input_message_content": map[string]any{
			"message_text": text,
			"parse_mode":   "HTML",
		},
	}
	if thumb := b.inlineThumbURL(ctx, item); thumb != "" {
		result["thumb_url"] = thumb
	}
	if mk != nil {
		result["reply_markup"] = mk
	}
	return result
}

// HandleInlineQuery 对齐 inline_search.handle_inline_query：
// 任何分支都必须 answer。
func (b *Bot) HandleInlineQuery(ctx context.Context, iq map[string]any, cfg map[string]string) {
	iqID := jStr(iq, "id")
	if iqID == "" {
		return
	}
	tgUser := jMap(iq, "from")
	tgID, hasTG := tgIDOf(tgUser)
	term := strings.TrimSpace(jStr(iq, "query"))
	answer := func(results []map[string]any, cacheTime int, switchText, switchParam *string) {
		anyResults := make([]any, len(results))
		for i, r := range results {
			anyResults[i] = r
		}
		b.Sender.AnswerInlineQuery(ctx, iqID, anyResults, cacheTime, true, switchText, switchParam)
	}
	empty := []map[string]any{}
	if !IsInlineSearchEnabled(cfg) {
		answer(empty, inlineCacheGuide, nil, nil)
		return
	}
	if hasTG {
		if !b.routerState().userCmdAllow(tgID, "inline_query", RateLimitSeconds(cfg)) {
			answer(empty, 3, nil, nil)
			return
		}
	}
	var user *BotUser
	if hasTG {
		user = b.Resolve(ctx, tgID)
	}
	if user == nil {
		t := "🔗 先绑定站内账号，才能搜片"
		p := "bind"
		answer(empty, inlineCacheGuide, &t, &p)
		return
	}
	if len([]rune(term)) < inlineMinQueryLength {
		t := "🎬 输入片名，在站内片库里搜"
		p := "search"
		answer(empty, inlineCacheGuide, &t, &p)
		return
	}
	items := b.SearchInlineItems(ctx, user, term, inlineResultLimit)
	mk := b.inlineSiteMarkup(ctx)
	results := make([]map[string]any, 0, len(items))
	for _, it := range items {
		results = append(results, b.buildInlineResult(ctx, it, mk))
	}
	answer(results, inlineCacheHit, nil, nil)
}
