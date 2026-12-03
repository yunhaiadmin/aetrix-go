package proto

import (
	"context"
	"net/http"
	"strconv"
)

// 本文件对齐 api._user_dto / api._policy_dto 与 A3 用户面只读三件
// （users_me / users_list / get_user / compat.get_user_policy）。
// DTO 字段顺序按 Python dict 插入序用结构体钉死。

// policyDTO 对齐 api._policy_dto（字段与常量逐字对齐；
// LoginAttemptsBeforeLockout=10 对齐 ratelimit 的
// LOGIN_LOCKOUT_DEFAULT_ACCOUNT_MAX_FAILURES）。
type policyDTO struct {
	IsAdministrator                  bool   `json:"IsAdministrator"`
	IsHidden                         bool   `json:"IsHidden"`
	IsDisabled                       bool   `json:"IsDisabled"`
	EnableCollectionManagement       bool   `json:"EnableCollectionManagement"`
	EnableSubtitleManagement         bool   `json:"EnableSubtitleManagement"`
	EnableLyricManagement            bool   `json:"EnableLyricManagement"`
	EnableContentDeletion            bool   `json:"EnableContentDeletion"`
	EnableContentDeletionFromFolders []any  `json:"EnableContentDeletionFromFolders"`
	EnableContentDownloading         bool   `json:"EnableContentDownloading"`
	EnableMediaPlayback              bool   `json:"EnableMediaPlayback"`
	EnableAudioPlaybackTranscoding   bool   `json:"EnableAudioPlaybackTranscoding"`
	EnableVideoPlaybackTranscoding   bool   `json:"EnableVideoPlaybackTranscoding"`
	EnablePlaybackRemuxing           bool   `json:"EnablePlaybackRemuxing"`
	ForceRemoteSourceTranscoding     bool   `json:"ForceRemoteSourceTranscoding"`
	EnableSyncTranscoding            bool   `json:"EnableSyncTranscoding"`
	EnableMediaConversion            bool   `json:"EnableMediaConversion"`
	EnableAllDevices                 bool   `json:"EnableAllDevices"`
	EnabledDevices                   []any  `json:"EnabledDevices"`
	EnableAllFolders                 bool   `json:"EnableAllFolders"`
	EnabledFolders                   []any  `json:"EnabledFolders"`
	EnableAllChannels                bool   `json:"EnableAllChannels"`
	EnabledChannels                  []any  `json:"EnabledChannels"`
	EnableUserPreferenceAccess       bool   `json:"EnableUserPreferenceAccess"`
	EnableRemoteControlOfOtherUsers  bool   `json:"EnableRemoteControlOfOtherUsers"`
	EnableSharedDeviceControl        bool   `json:"EnableSharedDeviceControl"`
	EnableRemoteAccess               bool   `json:"EnableRemoteAccess"`
	EnableLiveTvManagement           bool   `json:"EnableLiveTvManagement"`
	EnableLiveTvAccess               bool   `json:"EnableLiveTvAccess"`
	EnablePublicSharing              bool   `json:"EnablePublicSharing"`
	BlockUnratedItems                []any  `json:"BlockUnratedItems"`
	BlockedTags                      []any  `json:"BlockedTags"`
	AllowedTags                      []any  `json:"AllowedTags"`
	BlockedMediaFolders              []any  `json:"BlockedMediaFolders"`
	BlockedChannels                  []any  `json:"BlockedChannels"`
	AccessSchedules                  []any  `json:"AccessSchedules"`
	InvalidLoginAttemptCount         int    `json:"InvalidLoginAttemptCount"`
	LoginAttemptsBeforeLockout       int    `json:"LoginAttemptsBeforeLockout"`
	MaxActiveSessions                int    `json:"MaxActiveSessions"`
	RemoteClientBitrateLimit         int    `json:"RemoteClientBitrateLimit"`
	AuthenticationProviderId         string `json:"AuthenticationProviderId"`
	PasswordResetProviderId          string `json:"PasswordResetProviderId"`
	SyncPlayAccess                   string `json:"SyncPlayAccess"`
	SimultaneousStreamLimit          int    `json:"SimultaneousStreamLimit"`
}

func newPolicyDTO(isStaff, isActive bool) policyDTO {
	return policyDTO{
		IsAdministrator:                  isStaff,
		IsHidden:                         false,
		IsDisabled:                       !isActive,
		EnableCollectionManagement:       false,
		EnableSubtitleManagement:         false,
		EnableLyricManagement:            false,
		EnableContentDeletion:            isStaff,
		EnableContentDeletionFromFolders: []any{},
		EnableContentDownloading:         true,
		EnableMediaPlayback:              true,
		EnableAudioPlaybackTranscoding:   true,
		EnableVideoPlaybackTranscoding:   false,
		EnablePlaybackRemuxing:           true,
		ForceRemoteSourceTranscoding:     false,
		EnableSyncTranscoding:            true,
		EnableMediaConversion:            true,
		EnableAllDevices:                 true,
		EnabledDevices:                   []any{},
		EnableAllFolders:                 true,
		EnabledFolders:                   []any{},
		EnableAllChannels:                true,
		EnabledChannels:                  []any{},
		EnableUserPreferenceAccess:       true,
		EnableRemoteControlOfOtherUsers:  false,
		EnableSharedDeviceControl:        true,
		EnableRemoteAccess:               true,
		EnableLiveTvManagement:           true,
		EnableLiveTvAccess:               true,
		EnablePublicSharing:              false,
		BlockUnratedItems:                []any{},
		BlockedTags:                      []any{},
		AllowedTags:                      []any{},
		BlockedMediaFolders:              []any{},
		BlockedChannels:                  []any{},
		AccessSchedules:                  []any{},
		InvalidLoginAttemptCount:         0,
		LoginAttemptsBeforeLockout:       10,
		MaxActiveSessions:                0,
		RemoteClientBitrateLimit:         0,
		AuthenticationProviderId:         "Emby",
		PasswordResetProviderId:          "Emby",
		SyncPlayAccess:                   "CreateAndJoinGroups",
		SimultaneousStreamLimit:          3,
	}
}

// userConfiguration 对齐 _user_dto 的 Configuration 常量块。
type userConfiguration struct {
	SubtitleLanguagePreference string `json:"SubtitleLanguagePreference"`
	AudioLanguagePreference    string `json:"AudioLanguagePreference"`
	PlayDefaultAudioTrack      bool   `json:"PlayDefaultAudioTrack"`
	DisplayMissingEpisodes     bool   `json:"DisplayMissingEpisodes"`
	GroupedFolders             []any  `json:"GroupedFolders"`
	DisplayCollectionsView     bool   `json:"DisplayCollectionsView"`
	EnableLocalPassword        bool   `json:"EnableLocalPassword"`
	OrderedViews               []any  `json:"OrderedViews"`
	LatestItemsExcludes        []any  `json:"LatestItemsExcludes"`
	MyMediaExcludes            []any  `json:"MyMediaExcludes"`
	HidePlayedInLatest         bool   `json:"HidePlayedInLatest"`
	RememberAudioSelections    bool   `json:"RememberAudioSelections"`
	RememberSubtitleSelections bool   `json:"RememberSubtitleSelections"`
	EnableNextEpisodeAutoPlay  bool   `json:"EnableNextEpisodeAutoPlay"`
}

func newUserConfiguration() userConfiguration {
	return userConfiguration{
		SubtitleLanguagePreference: "chi",
		AudioLanguagePreference:    "chi",
		PlayDefaultAudioTrack:      true,
		DisplayMissingEpisodes:     false,
		GroupedFolders:             []any{},
		DisplayCollectionsView:     false,
		EnableLocalPassword:        false,
		OrderedViews:               []any{},
		LatestItemsExcludes:        []any{},
		MyMediaExcludes:            []any{},
		HidePlayedInLatest:         true,
		RememberAudioSelections:    true,
		RememberSubtitleSelections: true,
		EnableNextEpisodeAutoPlay:  true,
	}
}

// userDTO 对齐 api._user_dto。
type userDTO struct {
	Id                    string            `json:"Id"`
	Name                  string            `json:"Name"`
	ServerId              string            `json:"ServerId"`
	HasPassword           bool              `json:"HasPassword"`
	HasConfiguredPassword bool              `json:"HasConfiguredPassword"`
	PrimaryImageTag       any               `json:"PrimaryImageTag"`
	IsAdministrator       bool              `json:"IsAdministrator"`
	Policy                policyDTO         `json:"Policy"`
	Configuration         userConfiguration `json:"Configuration"`
}

// userRow 是 web_users 的 DTO 所需列（含 readapi.User 没有的
// emby_username；鉴权本身仍走 readapi 桥，这里只是 DTO 取数）。
type userRow struct {
	ID           int64
	Username     string
	EmbyUsername string // 可空，NULL 读为 ""
	IsActive     bool
	IsStaff      bool
}

func (s *Server) userRowByID(ctx context.Context, id int64) (*userRow, error) {
	var row userRow
	var embyName *string
	var isActive, isStaff *bool
	err := s.pool.QueryRow(ctx,
		`SELECT id, username, emby_username, is_active, is_staff
		 FROM web_users WHERE id = $1`, id).
		Scan(&row.ID, &row.Username, &embyName, &isActive, &isStaff)
	if err != nil {
		return nil, err
	}
	// is_active/is_staff 可空口径：NULL 落 false（L-056 同族硬化）。
	if isActive != nil {
		row.IsActive = *isActive
	}
	if isStaff != nil {
		row.IsStaff = *isStaff
	}
	if embyName != nil {
		row.EmbyUsername = *embyName
	}
	return &row, nil
}

func (s *Server) allActiveUsers(ctx context.Context) ([]*userRow, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT id, username, emby_username, is_active, is_staff
		 FROM web_users WHERE is_active = true`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*userRow
	for rows.Next() {
		var row userRow
		var embyName *string
		var isActive, isStaff *bool
		if err := rows.Scan(&row.ID, &row.Username, &embyName, &isActive, &isStaff); err != nil {
			return nil, err
		}
		// is_active/is_staff 可空口径：NULL 落 false（L-056 同族硬化）。
		if isActive != nil {
			row.IsActive = *isActive
		}
		if isStaff != nil {
			row.IsStaff = *isStaff
		}
		if embyName != nil {
			row.EmbyUsername = *embyName
		}
		out = append(out, &row)
	}
	return out, rows.Err()
}

func (s *Server) dtoFor(row *userRow) userDTO {
	return userDTO{
		Id:                    strconv.FormatInt(row.ID, 10),
		Name:                  row.Username,
		ServerId:              s.shared.ServerID(),
		HasPassword:           true,
		HasConfiguredPassword: true,
		PrimaryImageTag:       nil,
		IsAdministrator:       row.IsStaff,
		Policy:                newPolicyDTO(row.IsStaff, row.IsActive),
		Configuration:         newUserConfiguration(),
	}
}

// callerRow 把已鉴权的调用者（readapi.User）补齐为 userRow。
func (s *Server) callerRow(ctx context.Context, r *http.Request) (*userRow, error) {
	u := authUser(r)
	return s.userRowByID(ctx, u.ID)
}

// handleUsersMe 对齐 api.users_me：回调用者本人 DTO。
func (s *Server) handleUsersMe(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	row, err := s.callerRow(r.Context(), r)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	writeJSON(w, http.StatusOK, s.dtoFor(row))
}

// handleUsersList 对齐 api.users_list：非 staff → 403 Forbidden；
// staff → 全部 is_active 用户的 DTO 列表（Python 无 ORDER BY，
// 此处同口径不加排序）。
func (s *Server) handleUsersList(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	if !authUser(r).IsStaff {
		writeDetail(w, http.StatusForbidden, "Forbidden")
		return
	}
	rows, err := s.allActiveUsers(r.Context())
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	out := make([]userDTO, 0, len(rows))
	for _, row := range rows {
		out = append(out, s.dtoFor(row))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleGetUser 对齐 api.get_user：路径 user_id 必须属于
// {本人 id 字符串, "me", 本人 emby_username, 本人 username}，
// 否则 403 Forbidden；返回的恒是调用者本人 DTO。
func (s *Server) handleGetUser(w http.ResponseWriter, r *http.Request, params map[string]string) {
	row, err := s.callerRow(r.Context(), r)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	target := params["user_id"]
	if target != strconv.FormatInt(row.ID, 10) && target != "me" &&
		target != row.EmbyUsername && target != row.Username {
		writeDetail(w, http.StatusForbidden, "Forbidden")
		return
	}
	writeJSON(w, http.StatusOK, s.dtoFor(row))
}

// handleGetUserPolicy 对齐 compat.get_user_policy：不校验路径
// user_id 与本人的关系，直接回调用者本人的策略 DTO。
func (s *Server) handleGetUserPolicy(w http.ResponseWriter, r *http.Request, _ map[string]string) {
	row, err := s.callerRow(r.Context(), r)
	if err != nil {
		writeDetail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	writeJSON(w, http.StatusOK, newPolicyDTO(row.IsStaff, row.IsActive))
}
