package proto

// 第三方兼容弹幕口 /api/danmu/{item_id}：已停服（2026-12-18
// 用户亲定）。第三方客户端（Rex 等）起播时会同步等这个接口，
// 外部弹幕源一慢就拖住出画（实测单次 6 秒级）；弹幕改由用户
// 自己在客户端里配置——用户端「弹幕 API」页有个人弹幕地址
// （/api/user/danmu/address 下发、/api/v1/danmu/{token} 供数，
// biz 侧，不受影响）。网页播放器弹幕走 biz 的
// /api/user/danmaku/{item_guid}，同样不受影响。
//
// 路由保留、立即回合法空文档：不查库、不拉外部源，客户端拿到
// 空弹幕直接起播，不报错、不重试。

import (
	"net/http"

	"github.com/yunhaiadmin/aetrix-go/internal/danmusrc"
)

func (s *Server) handleDanmu(w http.ResponseWriter, r *http.Request, params map[string]string) {
	w.Header().Set("Content-Type", "text/xml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(danmusrc.EmptyXML))
}
