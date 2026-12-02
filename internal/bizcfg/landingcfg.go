package bizcfg

import (
	"fmt"
	"strings"
)

// 本文件是 config_schema.coerce_landing_content 的 Go 移植
// （第 6 步 S5b）：_lc_section / _lc_text / _lc_lines / _lc_pairs /
// _lc_showcase_block / _lc_card 的逐口径复刻。strict 文案与回落
// 规则与 Python 一字不差。

const (
	landingMaxTitleLines = 3
	landingMaxSubs       = 8
	landingMaxSpecs      = 4
	landingMaxPartners   = 10
	landingMaxMarquee    = 24
	landingMaxChips      = 8
	landingMaxPoints     = 5
	landingCardCount     = 3
)

// LandingDefault 返回 LANDING_DEFAULT_CONTENT 的深拷贝（保序）。
func LandingDefault() *Obj {
	v, err := ParseOrderedJSON(landingDefaultJSON)
	if err != nil {
		return NewObj()
	}
	o, _ := deepCopyObj(v).(*Obj)
	return o
}

func lcSection(raw any, strict bool, field string) (*Obj, error) {
	if raw == nil {
		return NewObj(), nil
	}
	o, ok := asObj(raw)
	if !ok {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 必须是对象", field)}
		}
		return NewObj(), nil
	}
	return o, nil
}

func lcText(raw *Obj, key string, def string, limit int, strict bool, field string, required bool) (string, error) {
	value := raw.Get(key)
	if value == nil {
		if required && strict {
			return "", &ValueError{Msg: fmt.Sprintf("landing_content.%s 不能为空", field)}
		}
		return def, nil
	}
	s, ok := value.(string)
	if !ok {
		if strict {
			return "", &ValueError{Msg: fmt.Sprintf("landing_content.%s 必须是文本", field)}
		}
		return def, nil
	}
	text := strings.TrimSpace(s)
	if text == "" {
		if required {
			if strict {
				return "", &ValueError{Msg: fmt.Sprintf("landing_content.%s 不能为空", field)}
			}
			return def, nil
		}
		return "", nil
	}
	if len([]rune(text)) > limit {
		if strict {
			return "", &ValueError{Msg: fmt.Sprintf("landing_content.%s 最多 %d 字", field, limit)}
		}
		return def, nil
	}
	return text, nil
}

func lcLines(raw *Obj, key string, def []any, strict bool, field string, limitEach, maxItems, minItems int) ([]any, error) {
	value := raw.Get(key)
	if value == nil {
		if minItems > 0 && strict {
			return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 至少 %d 条", field, minItems)}
		}
		return deepCopyObj(def).([]any), nil
	}
	list, ok := value.([]any)
	if !ok {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 必须是数组", field)}
		}
		return deepCopyObj(def).([]any), nil
	}
	out := []any{}
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			if strict {
				return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 每条必须是文本", field)}
			}
			continue
		}
		text := strings.TrimSpace(s)
		if text == "" {
			continue
		}
		if len([]rune(text)) > limitEach {
			if strict {
				return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 每条最多 %d 字", field, limitEach)}
			}
			continue
		}
		out = append(out, text)
	}
	if len(out) > maxItems {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 最多 %d 条", field, maxItems)}
		}
		out = out[:maxItems]
	}
	if len(out) < minItems {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 至少 %d 条", field, minItems)}
		}
		return deepCopyObj(def).([]any), nil
	}
	return out, nil
}

func lcPairs(raw *Obj, key string, def []any, strict bool, field string, keys [2]string, limitEach, maxItems int) ([]any, error) {
	value := raw.Get(key)
	if value == nil {
		return deepCopyObj(def).([]any), nil
	}
	list, ok := value.([]any)
	if !ok {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 必须是数组", field)}
		}
		return deepCopyObj(def).([]any), nil
	}
	if len(list) > maxItems {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 最多 %d 条", field, maxItems)}
		}
		list = list[:maxItems]
	}
	out := []any{}
	for _, item := range list {
		m, ok := asObj(item)
		if !ok {
			if strict {
				return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 每条必须是对象", field)}
			}
			continue
		}
		pair := NewObj()
		bad := false
		for _, k := range keys {
			v := m.Get(k)
			s, isStr := v.(string)
			if !isStr || strings.TrimSpace(s) == "" {
				if strict {
					return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 每条的 %s 不能为空", field, k)}
				}
				bad = true
				break
			}
			if len([]rune(strings.TrimSpace(s))) > limitEach {
				if strict {
					return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 每条的 %s 最多 %d 字", field, k, limitEach)}
				}
				bad = true
				break
			}
			pair.Set(k, strings.TrimSpace(s))
		}
		if !bad {
			out = append(out, pair)
		}
	}
	return out, nil
}

func lcShowcaseBlock(raw any, def *Obj, strict bool, field string) (*Obj, error) {
	block, err := lcSection(raw, strict, field)
	if err != nil {
		return nil, err
	}
	eyebrow, err := lcText(block, "eyebrow", def.Get("eyebrow").(string), 40, strict, field+".eyebrow", false)
	if err != nil {
		return nil, err
	}
	title, err := lcText(block, "title", def.Get("title").(string), 30, strict, field+".title", true)
	if err != nil {
		return nil, err
	}
	sub, err := lcText(block, "sub", def.Get("sub").(string), 80, strict, field+".sub", false)
	if err != nil {
		return nil, err
	}
	out := NewObj()
	out.Set("eyebrow", eyebrow)
	out.Set("title", title)
	out.Set("sub", sub)
	return out, nil
}

func lcCard(raw any, def *Obj, strict bool, field string) (*Obj, error) {
	m, ok := asObj(raw)
	if !ok {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("landing_content.%s 必须是对象", field)}
		}
		return deepCopyObj(def).(*Obj), nil
	}
	eyebrow, err := lcText(m, "eyebrow", def.Get("eyebrow").(string), 40, strict, field+".eyebrow", true)
	if err != nil {
		return nil, err
	}
	titleLines, err := lcLines(m, "title_lines", def.Get("title_lines").([]any), strict, field+".title_lines", 40, landingMaxTitleLines, 1)
	if err != nil {
		return nil, err
	}
	desc, err := lcText(m, "desc", def.Get("desc").(string), 200, strict, field+".desc", true)
	if err != nil {
		return nil, err
	}
	chips, err := lcLines(m, "chips", def.Get("chips").([]any), strict, field+".chips", 24, landingMaxChips, 0)
	if err != nil {
		return nil, err
	}
	points, err := lcPairs(m, "points", def.Get("points").([]any), strict, field+".points", [2]string{"title", "text"}, 80, landingMaxPoints)
	if err != nil {
		return nil, err
	}
	out := NewObj()
	out.Set("eyebrow", eyebrow)
	out.Set("title_lines", titleLines)
	out.Set("desc", desc)
	out.Set("chips", chips)
	out.Set("points", points)
	return out, nil
}

// CoerceLanding 对齐 coerce_landing_content。
func CoerceLanding(value any, strict bool) (*Obj, error) {
	if s, ok := value.(string); ok {
		v, err := ParseOrderedJSON(s)
		if err != nil {
			if strict {
				return nil, &ValueError{Msg: "landing_content 必须是合法的 JSON"}
			}
			return nil, nil
		}
		value = v
	}
	m, ok := asObj(value)
	if !ok {
		if strict {
			return nil, &ValueError{Msg: "landing_content 必须是对象"}
		}
		return nil, nil
	}
	d := LandingDefault()
	dHero := d.Get("hero").(*Obj)
	dPartners := d.Get("partners").(*Obj)
	dDevices := d.Get("devices").(*Obj)
	dShowcase := d.Get("showcase").(*Obj)
	dEss := d.Get("essentials").(*Obj)

	heroRaw, err := lcSection(m.Get("hero"), strict, "hero")
	if err != nil {
		return nil, err
	}
	hero := NewObj()
	if v, err := lcLines(heroRaw, "title_lines", dHero.Get("title_lines").([]any), strict, "hero.title_lines", 40, landingMaxTitleLines, 1); err != nil {
		return nil, err
	} else {
		hero.Set("title_lines", v)
	}
	if v, err := lcLines(heroRaw, "subs", dHero.Get("subs").([]any), strict, "hero.subs", 80, landingMaxSubs, 1); err != nil {
		return nil, err
	} else {
		hero.Set("subs", v)
	}
	if v, err := lcText(heroRaw, "scroll_hint", dHero.Get("scroll_hint").(string), 40, strict, "hero.scroll_hint", false); err != nil {
		return nil, err
	} else {
		hero.Set("scroll_hint", v)
	}
	if v, err := lcPairs(heroRaw, "specs", dHero.Get("specs").([]any), strict, "hero.specs", [2]string{"value", "sub"}, 24, landingMaxSpecs); err != nil {
		return nil, err
	} else {
		hero.Set("specs", v)
	}

	partnersRaw, err := lcSection(m.Get("partners"), strict, "partners")
	if err != nil {
		return nil, err
	}
	partners := NewObj()
	if v, err := lcText(partnersRaw, "eyebrow", dPartners.Get("eyebrow").(string), 40, strict, "partners.eyebrow", false); err != nil {
		return nil, err
	} else {
		partners.Set("eyebrow", v)
	}
	if v, err := lcLines(partnersRaw, "names", dPartners.Get("names").([]any), strict, "partners.names", 32, landingMaxPartners, 0); err != nil {
		return nil, err
	} else {
		partners.Set("names", v)
	}

	devicesRaw, err := lcSection(m.Get("devices"), strict, "devices")
	if err != nil {
		return nil, err
	}
	devices := NewObj()
	if v, err := lcText(devicesRaw, "eyebrow", dDevices.Get("eyebrow").(string), 40, strict, "devices.eyebrow", false); err != nil {
		return nil, err
	} else {
		devices.Set("eyebrow", v)
	}
	if v, err := lcLines(devicesRaw, "title_lines", dDevices.Get("title_lines").([]any), strict, "devices.title_lines", 40, landingMaxTitleLines, 1); err != nil {
		return nil, err
	} else {
		devices.Set("title_lines", v)
	}
	if v, err := lcText(devicesRaw, "sub", dDevices.Get("sub").(string), 160, strict, "devices.sub", false); err != nil {
		return nil, err
	} else {
		devices.Set("sub", v)
	}
	if v, err := lcLines(devicesRaw, "marquee_clients", dDevices.Get("marquee_clients").([]any), strict, "devices.marquee_clients", 32, landingMaxMarquee, 0); err != nil {
		return nil, err
	} else {
		devices.Set("marquee_clients", v)
	}
	if v, err := lcLines(devicesRaw, "marquee_specs", dDevices.Get("marquee_specs").([]any), strict, "devices.marquee_specs", 32, landingMaxMarquee, 0); err != nil {
		return nil, err
	} else {
		devices.Set("marquee_specs", v)
	}

	showcaseRaw, err := lcSection(m.Get("showcase"), strict, "showcase")
	if err != nil {
		return nil, err
	}
	showcase := NewObj()
	if v, err := lcShowcaseBlock(showcaseRaw.Get("cinema"), dShowcase.Get("cinema").(*Obj), strict, "showcase.cinema"); err != nil {
		return nil, err
	} else {
		showcase.Set("cinema", v)
	}
	if v, err := lcShowcaseBlock(showcaseRaw.Get("audio"), dShowcase.Get("audio").(*Obj), strict, "showcase.audio"); err != nil {
		return nil, err
	} else {
		showcase.Set("audio", v)
	}

	essRaw, err := lcSection(m.Get("essentials"), strict, "essentials")
	if err != nil {
		return nil, err
	}
	cardDefaults := dEss.Get("cards").([]any)
	var cards []any
	cardsRawList, isList := essRaw.Get("cards").([]any)
	if !isList || len(cardsRawList) != landingCardCount {
		if strict {
			return nil, &ValueError{Msg: fmt.Sprintf("landing_content.essentials.cards 必须恰好 %d 张（版式固定三卡，只改文案）", landingCardCount)}
		}
		cards = deepCopyObj(cardDefaults).([]any)
	} else {
		cards = []any{}
		for i, item := range cardsRawList {
			c, err := lcCard(item, cardDefaults[i].(*Obj), strict, fmt.Sprintf("essentials.cards[%d]", i))
			if err != nil {
				return nil, err
			}
			cards = append(cards, c)
		}
	}
	essentials := NewObj()
	if v, err := lcText(essRaw, "eyebrow", dEss.Get("eyebrow").(string), 40, strict, "essentials.eyebrow", false); err != nil {
		return nil, err
	} else {
		essentials.Set("eyebrow", v)
	}
	if v, err := lcText(essRaw, "title", dEss.Get("title").(string), 40, strict, "essentials.title", true); err != nil {
		return nil, err
	} else {
		essentials.Set("title", v)
	}
	if v, err := lcText(essRaw, "sub", dEss.Get("sub").(string), 160, strict, "essentials.sub", false); err != nil {
		return nil, err
	} else {
		essentials.Set("sub", v)
	}
	essentials.Set("cards", cards)

	out := NewObj()
	out.Set("hero", hero)
	out.Set("partners", partners)
	out.Set("devices", devices)
	out.Set("showcase", showcase)
	out.Set("essentials", essentials)
	return out, nil
}

// NormalizeLanding 对齐 normalize_landing_content（保存侧）。
func NormalizeLanding(value any) (*string, error) {
	coerced, err := CoerceLanding(value, true)
	if err != nil {
		return nil, err
	}
	s := coerced.Dump()
	return &s, nil
}
