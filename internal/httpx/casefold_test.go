package httpx

import "testing"

func TestCanonicalRoutePath(t *testing.T) {
	patterns := []string{
		"/emby/Users/{user_id}",
		"/emby/Users/Me",
		"/emby/Users/Public",
		"/emby/Items/{id}",
		"/emby/Items/Counts",
		"/emby/Videos/{item_id}/{transcode_path...}",
		"/emby/Videos/{item_id}/stream",
		"/emby/Genres/{name}",
		"/Users/{user_id}",
	}
	cases := []struct{ in, want string }{
		{"/emby/users/327", "/emby/Users/327"},
		{"/EMBY/USERS/327", "/emby/Users/327"},
		{"/users/327", "/Users/327"},
		// 参数段大小写原样保留。
		{"/emby/users/AbC", "/emby/Users/AbC"},
		{"/emby/genres/Action", "/emby/Genres/Action"},
		{"/emby/genres/users", "/emby/Genres/users"},
		// 字面段优先于参数段。
		{"/emby/users/me", "/emby/Users/Me"},
		{"/emby/items/counts", "/emby/Items/Counts"},
		// 精确命中零改动（参数恰为字面词时不翻转）。
		{"/emby/Users/me", "/emby/Users/me"},
		{"/emby/Users/Me", "/emby/Users/Me"},
		// 多段通配尾段原样，固定段折叠；具体路由优先于通配。
		{"/emby/videos/AbC/Some/Path.m3u8", "/emby/Videos/AbC/Some/Path.m3u8"},
		{"/emby/videos/AbC/stream", "/emby/Videos/AbC/stream"},
		// 无命中原样返回。
		{"/emby/nosuch/327", "/emby/nosuch/327"},
		{"/", "/"},
		{"", ""},
	}
	for _, c := range cases {
		if got := CanonicalRoutePath(patterns, c.in); got != c.want {
			t.Errorf("CanonicalRoutePath(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
