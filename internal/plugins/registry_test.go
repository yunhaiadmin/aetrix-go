package plugins

import (
	"reflect"
	"testing"
)

// DV-45：purge 删除序推导与 Python registry._purge_delete_order
// 同规则——子表先于父表、无依赖保持声明序、成环退回声明序。
func TestPurgeDeleteOrder(t *testing.T) {
	cases := []struct {
		name     string
		scope    []string
		children map[string]map[string]bool
		want     []string
	}{
		{
			name:  "父表在前声明也先删子表",
			scope: []string{"tickets", "ticket_messages"},
			children: map[string]map[string]bool{
				"tickets": {"ticket_messages": true},
			},
			want: []string{"ticket_messages", "tickets"},
		},
		{
			name:     "无依赖保持声明序",
			scope:    []string{"a", "b", "c"},
			children: map[string]map[string]bool{},
			want:     []string{"a", "b", "c"},
		},
		{
			name:  "链式依赖逐层先子",
			scope: []string{"a", "b", "c"},
			children: map[string]map[string]bool{
				"a": {"b": true},
				"b": {"c": true},
			},
			want: []string{"c", "b", "a"},
		},
		{
			name:  "无关表保持相对声明序",
			scope: []string{"x", "tickets", "ticket_messages", "y"},
			children: map[string]map[string]bool{
				"tickets": {"ticket_messages": true},
			},
			want: []string{"x", "ticket_messages", "tickets", "y"},
		},
		{
			name:  "成环退回声明序",
			scope: []string{"a", "b"},
			children: map[string]map[string]bool{
				"a": {"b": true},
				"b": {"a": true},
			},
			want: []string{"a", "b"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := purgeDeleteOrder(tc.scope, tc.children)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("purgeDeleteOrder(%v) = %v, want %v",
					tc.scope, got, tc.want)
			}
		})
	}
}
