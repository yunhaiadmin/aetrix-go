package driveauth

import "strings"

// DriveRemote 是一个 Drive 盘与其 rclone remote 名列表（同一共享盘可被
// 多个 remote 指向）。对应 drive_changes.discover_drives 的返回值
// {drive_id: [remote, ...]}，这里用有序切片保首次出现顺序（Python
// dict 插入序），调用方迭代顺序与 Python 一致。
type DriveRemote struct {
	DriveID string
	Remotes []string
}

// DiscoverDrives 解析 rclone.conf，找出所有 type=drive 的 remote 并按
// team_drive 分组（对应 drive_changes.discover_drives）：
//
//   - type 比较先 strip 再小写（Python .strip().lower() == "drive"）；
//   - 有 team_drive（strip 后非空）→ 以 team_drive 为盘键；
//   - 无 team_drive → 个人盘，键为 "myDrive:<remote 名>"（Changes API
//     调个人盘不能传 driveId，见 IsPersonalDriveKey）。
//
// 解析走本包既有的 parseRcloneConf（全仓唯一一份 rclone.conf 解析，
// 键名小写化与 configparser 的 optionxform 口径一致）。文件不存在 →
// 返回 error，调用方按 Python 口径记日志并当作无盘处理（Python 是
// isfile 先判 + 解析异常吞掉回 {}）。
func DiscoverDrives(confPath string) ([]DriveRemote, error) {
	conf, err := parseRcloneConf(confPath)
	if err != nil {
		return nil, err
	}
	var out []DriveRemote
	index := map[string]int{}
	for _, section := range conf.sectionNames() {
		kv := conf.section(section)
		if strings.ToLower(strings.TrimSpace(kv["type"])) != "drive" {
			continue
		}
		teamDrive := strings.TrimSpace(kv["team_drive"])
		key := teamDrive
		if key == "" {
			key = "myDrive:" + section
		}
		if i, ok := index[key]; ok {
			out[i].Remotes = append(out[i].Remotes, section)
		} else {
			index[key] = len(out)
			out = append(out, DriveRemote{DriveID: key, Remotes: []string{section}})
		}
	}
	return out, nil
}
