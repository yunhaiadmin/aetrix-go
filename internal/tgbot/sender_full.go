// sender_full.go 是 tg_bot/sender.py 的全量形态（sender.go 里是
// S1 先落的 send_message 子集，本文件补齐其余方法，口径逐字对齐
// Python：错误文案、字段在场条件、file_id 缓存、multipart 形态）。
//
// parse_mode 约定（对齐 Python 的默认参数 "HTML" 与显式 None）：
// 方法的 pm 参数为 nil → 带 "HTML"（Python 默认）；pm 指向空串
// （PMNone）→ 不带字段；指向其他值 → 带该值。
package tgbot

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/yunhaiadmin/aetrix-go/internal/httpx"
)

// PMNone 表示 parse_mode 显式为 None（不带字段）。
var PMNone = strPtr("")

func strPtr(s string) *string { return &s }

// HTTPClientMultipart 是 multipart 调用客户端（超时 20 秒，
// 对齐 _call_multipart）。
var HTTPClientMultipart = &http.Client{Timeout: 20 * time.Second}

// HTTPClientShort 是短调用客户端（getChatMember 等，10 秒）。
var HTTPClientShort = &http.Client{Timeout: 10 * time.Second}

func isTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if os.IsTimeout(err) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return false
}

// pmField 按约定往 payload 放 parse_mode。
func pmField(payload map[string]any, pm *string) {
	if pm == nil {
		payload["parse_mode"] = "HTML"
		return
	}
	if *pm != "" {
		payload["parse_mode"] = *pm
	}
}

// doCall 是 _call / _call_ex 的共用执行体：回 (ok, errText, result)。
// result 只在响应 result 为 JSON 对象时非 nil（对齐 _call_ex）。
// errText 先脱敏（L-069）：网络错误原样含 token URL，调用方把 errText
// 原样记日志或回给上游。
func (s *Sender) doCall(ctx context.Context, client *http.Client, method string, reqBody []byte, contentType string) (bool, string, map[string]any) {
	token := s.token(ctx)
	if token == "" {
		return false, "token 未配置", nil
	}
	url := fmt.Sprintf("%s/bot%s/%s", APIBase, token, method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(reqBody))
	if err != nil {
		return false, httpx.RedactBotToken(fmt.Sprintf("网络请求失败: %v", err)), nil
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := client.Do(req)
	if err != nil {
		if isTimeoutErr(err) {
			return false, "请求超时", nil
		}
		return false, httpx.RedactBotToken(fmt.Sprintf("网络请求失败: %v", err)), nil
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		base := fmt.Sprintf("HTTP 状态码错误: %d", resp.StatusCode)
		if desc := telegramErrorDescription(respBody); desc != "" {
			return false, fmt.Sprintf("%s（%s）", base, desc), nil
		}
		return false, base, nil
	}
	var data map[string]any
	if err := json.Unmarshal(respBody, &data); err != nil {
		return false, "响应解析失败", nil
	}
	if ok, _ := data["ok"].(bool); !ok {
		desc, _ := data["description"].(string)
		if desc == "" {
			desc = "未知错误"
		}
		return false, fmt.Sprintf("Telegram API 错误: %s", desc), nil
	}
	result, _ := data["result"].(map[string]any)
	return true, "", result
}

// CallEx 对齐 _call_ex：回 (ok, errText, result)。
func (s *Sender) CallEx(ctx context.Context, method string, payload map[string]any) (bool, string, map[string]any) {
	body, err := marshalJSON(payload)
	if err != nil {
		return false, fmt.Sprintf("网络请求失败: %v", err), nil
	}
	return s.doCall(ctx, HTTPClient, method, body, "application/json")
}

// marshalJSON 对齐 httpx 的 json= 序列化（不转义 HTML 字符、
// 不转义非 ASCII——Python json.dumps ensure_ascii 在 httpx 里
// 走 UTF-8 直出）。
func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// formField 是 multipart 的一个有序字段。
type formField struct {
	name  string
	value string
}

// CallMultipart 对齐 _call_multipart_ex：fields 按序写普通字段，
// fileField/fileName/fileBytes 写文件字段（MIME 显式给出）。
func (s *Sender) CallMultipart(ctx context.Context, method string, fields []formField, fileField, fileName string, fileBytes []byte, mime string) (bool, string, map[string]any) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, f := range fields {
		if err := w.WriteField(f.name, f.value); err != nil {
			return false, fmt.Sprintf("网络请求失败: %v", err), nil
		}
	}
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, fileField, fileName))
	hdr.Set("Content-Type", mime)
	part, err := w.CreatePart(hdr)
	if err != nil {
		return false, fmt.Sprintf("网络请求失败: %v", err), nil
	}
	if _, err := part.Write(fileBytes); err != nil {
		return false, fmt.Sprintf("网络请求失败: %v", err), nil
	}
	if err := w.Close(); err != nil {
		return false, fmt.Sprintf("网络请求失败: %v", err), nil
	}
	return s.doCall(ctx, HTTPClientMultipart, method, buf.Bytes(), w.FormDataContentType())
}

// setMarkup 写入 reply_markup：typed nil（map/slice 零值装进 any）
// 视为未提供——Python 侧 None 时不带该键，逐形对齐。
func setMarkup(payload map[string]any, replyMarkup any) {
	if replyMarkup == nil {
		return
	}
	v := reflect.ValueOf(replyMarkup)
	switch v.Kind() {
	case reflect.Map, reflect.Slice, reflect.Ptr, reflect.Interface, reflect.Func:
		if v.IsNil() {
			return
		}
	}
	payload["reply_markup"] = replyMarkup
}

// ---- sendMessage 家族 ----

func sendMessagePayload(chatID any, text string, replyMarkup any, pm *string, replyParameters map[string]any) map[string]any {
	payload := map[string]any{"chat_id": chatID, "text": text}
	pmField(payload, pm)
	if replyMarkup != nil {
		setMarkup(payload, replyMarkup)
	}
	if replyParameters != nil {
		payload["reply_parameters"] = replyParameters
	}
	return payload
}

// SendMessageFull 对齐 sender.send_message（chat_id 可为 int 或
// 字符串频道名；pm 约定见文件头）。
func (s *Sender) SendMessageFull(ctx context.Context, chatID any, text string, replyMarkup any, pm *string, replyParameters map[string]any) (bool, string) {
	return s.Call(ctx, "sendMessage", sendMessagePayload(chatID, text, replyMarkup, pm, replyParameters))
}

// SendMessageEx 对齐 sender.send_message_ex：回 (ok, err, messageID)。
func (s *Sender) SendMessageEx(ctx context.Context, chatID any, text string, replyMarkup any, pm *string, replyParameters map[string]any) (bool, string, *int64) {
	ok, errText, result := s.CallEx(ctx, "sendMessage", sendMessagePayload(chatID, text, replyMarkup, pm, replyParameters))
	if !ok || result == nil {
		return ok, errText, nil
	}
	if mid, ok2 := result["message_id"].(float64); ok2 {
		v := int64(mid)
		return true, "", &v
	}
	return true, "", nil
}

// ---- sendPhoto 家族（file_id 缓存与整图上传回退） ----

// photoFileIDCacheMaxEntries 是 photo file_id 缓存的容量上限（审计
// M-2）：超过后按插入顺序淘汰最早条目，防长期运行无限增长。
const photoFileIDCacheMaxEntries = 2048

var (
	photoFileIDMu    sync.Mutex
	photoFileIDCache = map[string]string{}
	photoFileIDOrder []string
)

func photoUploadMeta(path string) (string, string) {
	suffix := strings.ToLower(filepath.Ext(path))
	mime := map[string]string{
		".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp",
	}[suffix]
	if mime == "" {
		mime = "image/png"
	}
	return filepath.Base(path), mime
}

func photoFileIDOf(result map[string]any) string {
	if result == nil {
		return ""
	}
	sizes, ok := result["photo"].([]any)
	if !ok || len(sizes) == 0 {
		return ""
	}
	last, ok := sizes[len(sizes)-1].(map[string]any)
	if !ok {
		return ""
	}
	fid, _ := last["file_id"].(string)
	return fid
}

func cachedPhotoFileID(path string) string {
	photoFileIDMu.Lock()
	defer photoFileIDMu.Unlock()
	return photoFileIDCache[path]
}

func rememberPhotoFileID(path string, result map[string]any) {
	if fid := photoFileIDOf(result); fid != "" {
		photoFileIDMu.Lock()
		if _, exists := photoFileIDCache[path]; !exists {
			for len(photoFileIDCache) >= photoFileIDCacheMaxEntries && len(photoFileIDOrder) > 0 {
				oldest := photoFileIDOrder[0]
				photoFileIDOrder = photoFileIDOrder[1:]
				delete(photoFileIDCache, oldest)
			}
			photoFileIDOrder = append(photoFileIDOrder, path)
		}
		photoFileIDCache[path] = fid
		photoFileIDMu.Unlock()
	}
}

func forgetPhotoFileID(path string) {
	photoFileIDMu.Lock()
	delete(photoFileIDCache, path)
	for i, p := range photoFileIDOrder {
		if p == path {
			photoFileIDOrder = append(photoFileIDOrder[:i], photoFileIDOrder[i+1:]...)
			break
		}
	}
	photoFileIDMu.Unlock()
}

// sendPhotoCommon 是 send_photo / send_photo_ex 的共用体：
// 回 (ok, err, messageID 可空)。
func (s *Sender) sendPhotoCommon(ctx context.Context, chatID any, caption string, replyMarkup any, photoPath *string, pm *string) (bool, string, *int64) {
	if !CaptionFits(caption) {
		return false, "caption 超过 1024 字符", nil
	}
	path := PanelImage(photoPath)
	if fid := cachedPhotoFileID(path); fid != "" && path != "" {
		payload := map[string]any{"chat_id": chatID, "photo": fid, "caption": caption}
		pmField(payload, pm)
		if replyMarkup != nil {
			setMarkup(payload, replyMarkup)
		}
		ok, errText, result := s.CallEx(ctx, "sendPhoto", payload)
		if ok {
			return true, "", resultMessageID(result)
		}
		_ = errText
		forgetPhotoFileID(path)
	}
	fileBytes, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Sprintf("品牌图不可用: %v", err), nil
	}
	fields := []formField{{"chat_id", pyStr(chatID)}, {"caption", caption}}
	if pm == nil {
		fields = append(fields, formField{"parse_mode", "HTML"})
	} else if *pm != "" {
		fields = append(fields, formField{"parse_mode", *pm})
	}
	if replyMarkup != nil {
		rmJSON, _ := marshalJSON(replyMarkup)
		fields = append(fields, formField{"reply_markup", string(rmJSON)})
	}
	name, mime := photoUploadMeta(path)
	ok, errText, result := s.CallMultipart(ctx, "sendPhoto", fields, "photo", name, fileBytes, mime)
	if !ok {
		return false, errText, nil
	}
	rememberPhotoFileID(path, result)
	return true, "", resultMessageID(result)
}

func resultMessageID(result map[string]any) *int64 {
	if result == nil {
		return nil
	}
	if mid, ok := result["message_id"].(float64); ok {
		v := int64(mid)
		return &v
	}
	return nil
}

// SendPhoto 对齐 sender.send_photo。
func (s *Sender) SendPhoto(ctx context.Context, chatID any, caption string, replyMarkup any, photoPath *string, pm *string) (bool, string) {
	ok, errText, _ := s.sendPhotoCommon(ctx, chatID, caption, replyMarkup, photoPath, pm)
	return ok, errText
}

// SendPhotoEx 对齐 sender.send_photo_ex。
func (s *Sender) SendPhotoEx(ctx context.Context, chatID any, caption string, replyMarkup any, photoPath *string, pm *string) (bool, string, *int64) {
	return s.sendPhotoCommon(ctx, chatID, caption, replyMarkup, photoPath, pm)
}

// SendPhotoBytes 用内存里的 PNG 字节发 sendPhoto（不读盘、不写盘：
// 状态卡字节只活在内存与缓存里）。caption 超限时直接失败，
// 调用方回落文字版。
func (s *Sender) SendPhotoBytes(ctx context.Context, chatID any, caption string, replyMarkup any, pngBytes []byte, pm *string) (bool, string) {
	if !CaptionFits(caption) {
		return false, "caption 超过 1024 字符"
	}
	fields := []formField{{"chat_id", pyStr(chatID)}, {"caption", caption}}
	if pm == nil {
		fields = append(fields, formField{"parse_mode", "HTML"})
	} else if *pm != "" {
		fields = append(fields, formField{"parse_mode", *pm})
	}
	if replyMarkup != nil {
		rmJSON, _ := marshalJSON(replyMarkup)
		fields = append(fields, formField{"reply_markup", string(rmJSON)})
	}
	ok, errText, _ := s.CallMultipart(ctx, "sendPhoto", fields, "photo", "vip-card.png", pngBytes, "image/png")
	return ok, errText
}

// SendPanel 对齐 sender.send_panel：图卡优先、回退纯文本。
func (s *Sender) SendPanel(ctx context.Context, chatID any, text string, replyMarkup any, preferPhoto bool, photoPath *string, pm *string) (bool, string) {
	if preferPhoto && CaptionFits(text) {
		if ok, _ := s.SendPhoto(ctx, chatID, text, replyMarkup, photoPath, pm); ok {
			return true, ""
		}
	}
	return s.SendMessageFull(ctx, chatID, text, replyMarkup, pm, nil)
}

// ---- 编辑家族 ----

// EditMessageMedia 对齐 sender.edit_message_media。
func (s *Sender) EditMessageMedia(ctx context.Context, chatID any, messageID int64, caption string, replyMarkup any, photoPath *string, pm *string) (bool, string) {
	if !CaptionFits(caption) {
		return false, "caption 超过 1024 字符"
	}
	path := PanelImage(photoPath)
	if fid := cachedPhotoFileID(path); fid != "" && path != "" {
		media := map[string]any{"type": "photo", "media": fid, "caption": caption}
		if pm == nil {
			media["parse_mode"] = "HTML"
		} else if *pm != "" {
			media["parse_mode"] = *pm
		}
		payload := map[string]any{"chat_id": chatID, "message_id": messageID, "media": media}
		if replyMarkup != nil {
			setMarkup(payload, replyMarkup)
		}
		if ok, _ := s.Call(ctx, "editMessageMedia", payload); ok {
			return true, ""
		}
		forgetPhotoFileID(path)
	}
	fileBytes, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Sprintf("面板图不可用: %v", err)
	}
	media := map[string]any{"type": "photo", "media": "attach://photo", "caption": caption}
	if pm == nil {
		media["parse_mode"] = "HTML"
	} else if *pm != "" {
		media["parse_mode"] = *pm
	}
	mediaJSON, _ := marshalJSON(media)
	fields := []formField{
		{"chat_id", pyStr(chatID)},
		{"message_id", pyStr(messageID)},
		{"media", string(mediaJSON)},
	}
	if replyMarkup != nil {
		rmJSON, _ := marshalJSON(replyMarkup)
		fields = append(fields, formField{"reply_markup", string(rmJSON)})
	}
	name, mime := photoUploadMeta(path)
	ok, errText, result := s.CallMultipart(ctx, "editMessageMedia", fields, "photo", name, fileBytes, mime)
	if ok {
		rememberPhotoFileID(path, result)
	}
	return ok, errText
}

// EditMessageCaption 对齐 sender.edit_message_caption。
func (s *Sender) EditMessageCaption(ctx context.Context, chatID any, messageID int64, caption string, replyMarkup any, pm *string) (bool, string) {
	if !CaptionFits(caption) {
		return false, "caption 超过 1024 字符"
	}
	payload := map[string]any{"chat_id": chatID, "message_id": messageID, "caption": caption}
	pmField(payload, pm)
	if replyMarkup != nil {
		setMarkup(payload, replyMarkup)
	}
	return s.Call(ctx, "editMessageCaption", payload)
}

// EditPanel 对齐 sender.edit_panel。
func (s *Sender) EditPanel(ctx context.Context, chatID any, messageID int64, text string, replyMarkup any, hasPhoto bool, pm *string) (bool, string) {
	if hasPhoto {
		if CaptionFits(text) {
			return s.EditMessageCaption(ctx, chatID, messageID, text, replyMarkup, pm)
		}
		return s.SendMessageFull(ctx, chatID, text, replyMarkup, pm, nil)
	}
	return s.EditMessageText(ctx, chatID, messageID, text, replyMarkup, pm)
}

// DeleteMessage 对齐 sender.delete_message：回 (ok, err)。
func (s *Sender) DeleteMessage(ctx context.Context, chatID any, messageID int64) (bool, string) {
	return s.Call(ctx, "deleteMessage", map[string]any{"chat_id": chatID, "message_id": messageID})
}

// EditMessageText 对齐 sender.edit_message_text。
func (s *Sender) EditMessageText(ctx context.Context, chatID any, messageID int64, text string, replyMarkup any, pm *string) (bool, string) {
	payload := map[string]any{"chat_id": chatID, "message_id": messageID, "text": text}
	pmField(payload, pm)
	if replyMarkup != nil {
		setMarkup(payload, replyMarkup)
	}
	return s.Call(ctx, "editMessageText", payload)
}

// AnswerCallbackQuery 对齐 sender.answer_callback_query。
func (s *Sender) AnswerCallbackQuery(ctx context.Context, callbackQueryID string, text *string, showAlert bool) (bool, string) {
	payload := map[string]any{"callback_query_id": callbackQueryID}
	if text != nil && *text != "" {
		payload["text"] = *text
	}
	if showAlert {
		payload["show_alert"] = true
	}
	return s.Call(ctx, "answerCallbackQuery", payload)
}

// ---- 临时消息（ephemeral） ----

func ephemeralParams(receiverUserID *int64, callbackQueryID *string, replace bool) map[string]any {
	params := map[string]any{}
	if receiverUserID != nil {
		params["receiver_user_id"] = *receiverUserID
	}
	if callbackQueryID != nil {
		params["callback_query_id"] = *callbackQueryID
	}
	if replace {
		params["replace_callback_query_message"] = true
	}
	return params
}

// SendEphemeralMessage 对齐 sender.send_ephemeral_message：
// 回 (ok, err, ephemeralMessageID 可空)。
func (s *Sender) SendEphemeralMessage(ctx context.Context, chatID any, text string, receiverUserID *int64, callbackQueryID *string, replace bool, replyMarkup any, pm *string) (bool, string, *int64) {
	if receiverUserID == nil && callbackQueryID == nil {
		return false, "临时消息缺少接收人或回调限定", nil
	}
	payload := map[string]any{
		"chat_id": chatID,
		"text":    text,
		"ephemeral_message_parameters": ephemeralParams(
			receiverUserID, callbackQueryID, replace),
	}
	pmField(payload, pm)
	if replyMarkup != nil {
		setMarkup(payload, replyMarkup)
	}
	ok, errText, result := s.CallEx(ctx, "sendMessage", payload)
	if !ok || result == nil {
		return ok, errText, nil
	}
	if raw, ok2 := result["ephemeral_message_id"].(float64); ok2 {
		v := int64(raw)
		return true, "", &v
	}
	return true, "", nil
}

// EditEphemeralMessageText 对齐 sender.edit_ephemeral_message_text。
func (s *Sender) EditEphemeralMessageText(ctx context.Context, chatID any, receiverUserID, ephemeralMessageID int64, text string, replyMarkup any, pm *string) (bool, string) {
	payload := map[string]any{
		"chat_id":              chatID,
		"receiver_user_id":     receiverUserID,
		"ephemeral_message_id": ephemeralMessageID,
		"text":                 text,
	}
	pmField(payload, pm)
	if replyMarkup != nil {
		setMarkup(payload, replyMarkup)
	}
	return s.Call(ctx, "editEphemeralMessageText", payload)
}

// DeleteEphemeralMessage 对齐 sender.delete_ephemeral_message。
func (s *Sender) DeleteEphemeralMessage(ctx context.Context, chatID any, receiverUserID, ephemeralMessageID int64) (bool, string) {
	return s.Call(ctx, "deleteEphemeralMessage", map[string]any{
		"chat_id":              chatID,
		"receiver_user_id":     receiverUserID,
		"ephemeral_message_id": ephemeralMessageID,
	})
}

// ---- 命令菜单 / widget / gift / 成员 / 内联 / 置顶 / getMe ----

// BotCommand 是 setMyCommands 的一条命令。
type BotCommand struct {
	Command     string
	Description string
}

// SetMyCommands 对齐 sender.set_my_commands。
func (s *Sender) SetMyCommands(ctx context.Context, commands []BotCommand, scope map[string]any) (bool, string) {
	list := make([]any, 0, len(commands))
	for _, c := range commands {
		list = append(list, map[string]any{"command": c.Command, "description": c.Description})
	}
	payload := map[string]any{"commands": list}
	if scope != nil {
		payload["scope"] = scope
	}
	return s.Call(ctx, "setMyCommands", payload)
}

// SendWidget 对齐 sender.send_widget：回 (ok, err, messageID)。
func (s *Sender) SendWidget(ctx context.Context, chatID any, html string, publicData, chatData, caption *string, allowQueries bool, width, height int, isShared bool) (bool, string, *int64) {
	payload := map[string]any{
		"chat_id": chatID, "html": html, "width": width,
		"height": height, "allow_queries": allowQueries,
	}
	if publicData != nil {
		payload["public_data"] = *publicData
	}
	if chatData != nil {
		payload["chat_data"] = *chatData
	}
	if caption != nil {
		payload["caption"] = *caption
	}
	if isShared {
		payload["is_shared"] = true
	}
	ok, errText, result := s.CallEx(ctx, "sendWidget", payload)
	if !ok {
		return false, errText, nil
	}
	return true, "", resultMessageID(result)
}

// AnswerWidgetQuery 对齐 sender.answer_widget_query。
func (s *Sender) AnswerWidgetQuery(ctx context.Context, widgetQueryID string, data *string) (bool, string) {
	payload := map[string]any{"widget_query_id": widgetQueryID}
	if data != nil {
		payload["data"] = *data
	}
	return s.Call(ctx, "answerWidgetQuery", payload)
}

// EditMessageWidgetData 对齐 sender.edit_message_widget_data。
func (s *Sender) EditMessageWidgetData(ctx context.Context, chatID any, messageID *int64, inlineMessageID *string, publicData, chatData *string) (bool, string) {
	payload := map[string]any{}
	if inlineMessageID != nil {
		payload["inline_message_id"] = *inlineMessageID
	} else {
		payload["chat_id"] = chatID
		if messageID != nil {
			payload["message_id"] = *messageID
		} else {
			payload["message_id"] = nil
		}
	}
	if publicData != nil {
		payload["public_data"] = *publicData
	}
	if chatData != nil {
		payload["chat_data"] = *chatData
	}
	return s.Call(ctx, "editMessageWidgetData", payload)
}

// SendSharedWidget 对齐 sender.send_shared_widget。
func (s *Sender) SendSharedWidget(ctx context.Context, chatID any, widgetID string, chatData, caption *string) (bool, string, *int64) {
	if widgetID == "" {
		return false, "widget_id 不能为空", nil
	}
	payload := map[string]any{"chat_id": chatID, "widget_id": widgetID}
	if chatData != nil {
		payload["chat_data"] = *chatData
	}
	if caption != nil {
		payload["caption"] = *caption
	}
	ok, errText, result := s.CallEx(ctx, "sendSharedWidget", payload)
	if !ok {
		return false, errText, nil
	}
	return true, "", resultMessageID(result)
}

// EditSharedWidgetData 对齐 sender.edit_shared_widget_data。
func (s *Sender) EditSharedWidgetData(ctx context.Context, widgetID string, publicData *string, cacheTime *int) (bool, string) {
	if widgetID == "" {
		return false, "widget_id 不能为空"
	}
	if publicData == nil {
		return false, "public_data 必填（清除请传空串）"
	}
	payload := map[string]any{"widget_id": widgetID, "public_data": *publicData}
	if cacheTime != nil {
		payload["cache_time"] = *cacheTime
	}
	return s.Call(ctx, "editSharedWidgetData", payload)
}

// RichQuoteMaxSegments / RichQuoteMaxChars 是官方上限。
const (
	RichQuoteMaxSegments = 32
	RichQuoteMaxChars    = 1024
)

func richTextLen(node any) int {
	switch t := node.(type) {
	case string:
		return len([]rune(t))
	case []any:
		total := 0
		for _, item := range t {
			total += richTextLen(item)
		}
		return total
	case map[string]any:
		total := 0
		for _, key := range []string{"text", "expression"} {
			if v, ok := t[key]; ok {
				total += richTextLen(v)
			}
		}
		return total
	}
	return 0
}

// RichQuote 对齐 sender.rich_quote：超限回 error（Python ValueError
// 的文案逐字）。
func RichQuote(texts []any) (map[string]any, error) {
	if len(texts) == 0 {
		return nil, fmt.Errorf("quote_rich_texts 必须是非空列表")
	}
	if len(texts) > RichQuoteMaxSegments {
		return nil, fmt.Errorf("引用段数 %d 超过 %d 上限", len(texts), RichQuoteMaxSegments)
	}
	for _, item := range texts {
		switch item.(type) {
		case map[string]any, string:
		default:
			return nil, fmt.Errorf("每段引用必须是 RichText 对象")
		}
	}
	total := 0
	for _, item := range texts {
		total += richTextLen(item)
	}
	if total > RichQuoteMaxChars {
		return nil, fmt.Errorf("引用总长 %d 字符超过 %d 上限", total, RichQuoteMaxChars)
	}
	return map[string]any{"quote_rich_texts": texts}, nil
}

// GetUniqueGift 对齐 sender.get_unique_gift。
func (s *Sender) GetUniqueGift(ctx context.Context, name string) (bool, string, map[string]any) {
	if name == "" {
		return false, "礼物名不能为空", nil
	}
	return s.CallEx(ctx, "getUniqueGift", map[string]any{"name": name})
}

// memberStatuses 是三重门·身份门的在群状态集。
var memberStatuses = map[string]bool{
	"creator": true, "administrator": true, "member": true, "restricted": true,
}

// GetChatMember 对齐 sender.get_chat_member：回 (isMember 可空, status)。
// isMember=nil 表示 API 失败（status="api_error"），调用方 fail-open。
func (s *Sender) GetChatMember(ctx context.Context, chatID, userID int64) (*bool, string) {
	token := s.token(ctx)
	if token == "" {
		return nil, "api_error"
	}
	apiErr := func() (*bool, string) { return nil, "api_error" }
	body, err := marshalJSON(map[string]any{"chat_id": chatID, "user_id": userID})
	if err != nil {
		return apiErr()
	}
	url := fmt.Sprintf("%s/bot%s/getChatMember", APIBase, token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return apiErr()
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := HTTPClientShort.Do(req)
	if err != nil {
		return apiErr()
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return apiErr()
	}
	var data map[string]any
	if err := json.Unmarshal(respBody, &data); err != nil {
		return apiErr()
	}
	if ok, _ := data["ok"].(bool); !ok {
		desc := strings.ToLower(pyStr(data["description"]))
		if strings.Contains(desc, "not found") {
			f := false
			return &f, "not_found"
		}
		return apiErr()
	}
	result, _ := data["result"].(map[string]any)
	status := pyStr(result["status"])
	isMember := memberStatuses[status]
	return &isMember, status
}

// AnswerInlineQuery 对齐 sender.answer_inline_query。
func (s *Sender) AnswerInlineQuery(ctx context.Context, inlineQueryID string, results []any, cacheTime int, isPersonal bool, switchPMText, switchPMParameter *string) (bool, string) {
	payload := map[string]any{
		"inline_query_id": inlineQueryID,
		"results":         results,
		"cache_time":      cacheTime,
		"is_personal":     isPersonal,
	}
	if switchPMText != nil && *switchPMText != "" {
		payload["switch_pm_text"] = *switchPMText
		param := "start"
		if switchPMParameter != nil {
			param = *switchPMParameter
		}
		payload["switch_pm_parameter"] = param
	}
	return s.Call(ctx, "answerInlineQuery", payload)
}

// PinMessage 对齐 sender.pin_message（静默置顶）。
func (s *Sender) PinMessage(ctx context.Context, chatID any, messageID int64) (bool, string) {
	return s.Call(ctx, "pinChatMessage", map[string]any{
		"chat_id": chatID, "message_id": messageID, "disable_notification": true,
	})
}

// UnpinMessage 对齐 sender.unpin_message。
func (s *Sender) UnpinMessage(ctx context.Context, chatID any, messageID int64) (bool, string) {
	return s.Call(ctx, "unpinChatMessage", map[string]any{
		"chat_id": chatID, "message_id": messageID,
	})
}

// GetMe 对齐 sender.get_me。
func (s *Sender) GetMe(ctx context.Context) (bool, string, map[string]any) {
	return s.CallEx(ctx, "getMe", map[string]any{})
}

// GetChatMemberRaw 对齐 sender.get_chat_member_raw。
func (s *Sender) GetChatMemberRaw(ctx context.Context, chatID, userID int64) (bool, string, map[string]any) {
	return s.CallEx(ctx, "getChatMember", map[string]any{"chat_id": chatID, "user_id": userID})
}

// GetBotUsername 对齐 tg_bind.get_bot_username：先读配置缓存
// telegram_bot_username，缺失时 GET getMe 回填并写回配置。
// 注意 Python 此处用 httpx GET（非 POST）。
func (b *Bot) GetBotUsername(ctx context.Context) string {
	cached := b.GetCfg(ctx, "telegram_bot_username", "")
	if cached != "" {
		return cached
	}
	token := b.Sender.token(ctx)
	if token == "" {
		return ""
	}
	url := fmt.Sprintf("%s/bot%s/getMe", APIBase, token)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ""
	}
	resp, err := HTTPClientShort.Do(req)
	if err != nil {
		b.log().Debug("getMe 调用失败", "error", httpx.RedactBotTokenErr(err))
		return ""
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var data map[string]any
	if err := json.Unmarshal(body, &data); err != nil {
		return ""
	}
	if ok, _ := data["ok"].(bool); ok {
		result, _ := data["result"].(map[string]any)
		username := pyStr(result["username"])
		if username != "" {
			b.WriteCfg(ctx, map[string]string{"telegram_bot_username": username})
		}
		return username
	}
	return ""
}
