package proto

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/readapi"
)

// TestBuildUserDataDTO 验 _user_data_dto 的字段序与浮点形态：
// PlayedPercentage 整数值带 .0、LastPlayedDate 7 位小数秒。
// 电影条目（有 duration_ticks）不走 episode 回退，shared 为 nil
// 也可测。
func TestBuildUserDataDTO(t *testing.T) {
	s := &Server{}
	dur := int64(10000)
	item := &readapi.Item{ID: 101, GUID: "s2-101", ItemType: "movie", DurationTicks: &dur}

	// 无行 → 全默认、无 LastPlayedDate。
	dto := s.buildUserDataDTO(context.Background(), item, nil)
	raw, _ := json.Marshal(dto)
	want := `{"PlaybackPositionTicks":0,"PlayCount":0,"Played":false,"IsFavorite":false,"PlayedPercentage":0.0,"ItemId":"s2-101","Key":"s2-101"}`
	if string(raw) != want {
		t.Errorf("defaults: got %s, want %s", raw, want)
	}

	// 有行：50% + LastPlayedDate。
	lp := time.Date(2026, 11, 30, 14, 11, 28, 27714000, time.UTC)
	umd := &umdRow{
		PlaybackPositionTicks: 5000,
		PlayCount:             6,
		Played:                true,
		IsFavorite:            true,
		LastPlayedAt:          &lp,
	}
	dto = s.buildUserDataDTO(context.Background(), item, umd)
	raw, _ = json.Marshal(dto)
	want = `{"PlaybackPositionTicks":5000,"PlayCount":6,"Played":true,"IsFavorite":true,"PlayedPercentage":50.0,"LastPlayedDate":"2026-11-30T14:11:28.0277140Z","ItemId":"s2-101","Key":"s2-101"}`
	if string(raw) != want {
		t.Errorf("row: got %s, want %s", raw, want)
	}

	// pos 超时长 → 100 封顶。
	umd.PlaybackPositionTicks = 20000
	dto = s.buildUserDataDTO(context.Background(), item, umd)
	if dto.PlayedPercentage != pyFloat(100) {
		t.Errorf("clamp: got %v, want 100.0", dto.PlayedPercentage)
	}
}

func TestSegmentDTOFromRow(t *testing.T) {
	src := "manual"
	dto := segmentDTOFromRow(6, "s2-101", "intro", 100, nil, &src, "管理员手动标记", false)
	raw, _ := json.Marshal(dto)
	want := `{"Id":6,"ItemId":"s2-101","SegmentType":"intro","Type":"Intro","StartTicks":100,"EndTicks":null,"Source":"manual","SourceDetail":"管理员手动标记","IsSuppressed":false}`
	if string(raw) != want {
		t.Errorf("got %s, want %s", raw, want)
	}
	// 未知类型回落原值。
	dto = segmentDTOFromRow(7, "s2-101", "credits", 0, nil, nil, "", true)
	if dto.Type != "credits" {
		t.Errorf("unknown type: got %q, want credits", dto.Type)
	}
	raw, _ = json.Marshal(dto)
	if string(raw) != `{"Id":7,"ItemId":"s2-101","SegmentType":"credits","Type":"credits","StartTicks":0,"EndTicks":null,"Source":null,"SourceDetail":"","IsSuppressed":true}` {
		t.Errorf("unknown type marshal: got %s", raw)
	}
}
