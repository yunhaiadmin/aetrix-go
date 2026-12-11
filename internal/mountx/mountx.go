// Package mountx 是挂载五套实现（biz/proto/scan/changewatcher/probe）
// 的共享分页逻辑、错误类型与凭据钉死（工程攻坚批 15d）。
//
// 凭据来源差异（SA 池 / rclone rc / 直连）与各面重试语义一律留
// 各包；这里只收逐字重复的部分：files.list 分页循环与护栏、
// 分页请求参数、MountError/MountAuthError 错误类型，以及
// changewatcher/probe 两份凭据钉死与 401 刷新续跑（cred.go，
// 来源差异经钩子注入）。各包以类型别名接入（type mountError =
// mountx.Error），errors.As 与类型断言语义不变。
package mountx

import "fmt"

// Error 对应 mounts.MountError（挂载层一切解析/列举失败的统一类型）。
// MethodMissing 对应 mounts.MountMethodMissing（rclone RC 无此接口）。
type Error struct {
	Msg           string
	MethodMissing bool
}

func (e *Error) Error() string { return e.Msg }

// Errf 构造 *Error（文案逐字由调用方给）。
func Errf(format string, args ...any) *Error {
	return &Error{Msg: fmt.Sprintf(format, args...)}
}

// AuthError 对应 mounts.MountAuthError（凭据类失败，与 Error 分型：
// proto 侧据此分 503/404、biz 侧据此分 401/400、probe 侧据此透传）。
type AuthError struct{ Msg string }

func (e *AuthError) Error() string { return e.Msg }

// AuthErrf 构造 *AuthError。
func AuthErrf(format string, args ...any) *AuthError {
	return &AuthError{Msg: fmt.Sprintf(format, args...)}
}

// DriveFolderMIME 是 Drive 文件夹的 MIME 类型（mount_drive.FOLDER_MIME）。
const DriveFolderMIME = "application/vnd.google-apps.folder"

// DriveListFields 是 files.list 的字段白名单（mount_drive._LIST_FIELDS；
// 不许加 etag——共享盘带 etag 回 400）。
const DriveListFields = "nextPageToken,files(id,name,mimeType,size,modifiedTime,trashed,md5Checksum,headRevisionId,version)"

// PinTokenMinRemaining 是单次列举钉住 SA 时 token 的最小剩余寿命
// （mount_drive._PIN_TOKEN_MIN_REMAINING）。
const PinTokenMinRemaining = 1800.0

const (
	// GuardMaxPages 对应 DRIVE_PAGE_GUARD_MAX_PAGES。
	GuardMaxPages = 1000
	// GuardMaxItems 对应 DRIVE_PAGE_GUARD_MAX_ITEMS。
	GuardMaxItems = 20000
)

// PageGuardReason 复刻 _page_guard_reason：只在还有下一页时判
// （批 13a 合一到 drivechanges，批 15d 迁入本包，drivechanges 留别名）。
func PageGuardReason(pages, total int, requestToken, nextToken string) string {
	if nextToken == requestToken {
		return "nextPageToken 卡住（与本页请求 token 相同）"
	}
	if pages >= GuardMaxPages {
		return fmt.Sprintf("页数达到上限 %d", GuardMaxPages)
	}
	if total >= GuardMaxItems {
		return fmt.Sprintf("条数达到上限 %d", GuardMaxItems)
	}
	return ""
}

// ListPageParams 构造一页 files.list 的请求参数（mount_drive
// ._list_page 的参数面；凭据与 401 刷新续跑见 cred.go）。
func ListPageParams(folderID, pageToken, driveID string, personal bool) map[string]string {
	params := map[string]string{
		"q":                         "'" + folderID + "' in parents and trashed = false",
		"pageSize":                  "1000",
		"fields":                    DriveListFields,
		"supportsAllDrives":         "true",
		"includeItemsFromAllDrives": "true",
	}
	if pageToken != "" {
		params["pageToken"] = pageToken
	}
	if personal {
		params["spaces"] = "drive"
	} else {
		params["driveId"] = driveID
		params["corpora"] = "drive"
	}
	return params
}

// ListAllPages 是 mount_drive._list_all 的分页循环：fetch 拉一页
// （含凭据钉死与 401 续跑，见 cred.go），translate 把 fetch 的失败
// 翻译成各包的终态错误（目录不存在文案 / 透传 / 列目录失败包装）；
// 护栏停表文案五套一致，在此统一构造。失败绝不吞成空页。
func ListAllPages(folderID string, fetch func(pageToken string) (map[string]any, error), translate func(error) error) ([]map[string]any, error) {
	var items []map[string]any
	pageToken := ""
	pages := 0
	for {
		body, err := fetch(pageToken)
		if err != nil {
			return nil, translate(err)
		}
		if files, ok := body["files"].([]any); ok {
			for _, f := range files {
				if fm, ok := f.(map[string]any); ok {
					items = append(items, fm)
				}
			}
		}
		next, _ := body["nextPageToken"].(string)
		if next == "" {
			return items, nil
		}
		pages++
		if reason := PageGuardReason(pages, len(items), pageToken, next); reason != "" {
			return nil, Errf("列目录分页护栏停表（folder=%s）: %s", folderID, reason)
		}
		pageToken = next
	}
}
