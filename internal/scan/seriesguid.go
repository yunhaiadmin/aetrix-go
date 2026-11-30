package scan

// seriesguid.go —— _series_name_of / _series_guid_of 的移植。
//
// series 名绝不从 episode 文件名猜：取文件所在目录名，季目录逐层
// 往上跳（双季文件夹、年季都要认）；目录名尾年份在集文件名无年份
// 时回填 parsed.Year（函数会改写入参 parsed）。series guid 由剧集
// 目录推导：本机取目录的父目录再跳季目录；远端对 dir_rel 同口径；
// byos:// 按入库路径目录段推导（分账天然成立）。

import (
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// SeriesNameOf _series_name_of（会回填 parsed.Year）。
func SeriesNameOf(sf *ScanFile, parsed *Parsed) string {
	var directoryName string
	if sf.LocalDir != "" {
		directory := strings.TrimRight(sf.LocalDir, "/\\")
		leaf := filepath.Base(directory)
		parent := filepath.Dir(directory)
		for IsSeasonDir(leaf) && parent != "" && parent != directory {
			directory = parent
			leaf = filepath.Base(directory)
			parent = filepath.Dir(directory)
		}
		directoryName = leaf
	} else {
		directory := strings.TrimRight(sf.DirRel, "/")
		if directory == "" {
			directory = "/"
		}
		leaf := path.Base(directory)
		parent := path.Dir(directory)
		for IsSeasonDir(leaf) && parent != "" && parent != "/" && parent != directory {
			directory = parent
			leaf = path.Base(directory)
			parent = path.Dir(directory)
		}
		directoryName = leaf
	}
	name := TidyName(directoryName, nil)
	if parsed.Year != nil {
		if strings.Contains(name, strconv.Itoa(*parsed.Year)) {
			name = StripYear(name, *parsed.Year, true)
		}
	} else {
		if clean, y, ok := SplitTrailingYear(name); ok {
			name = clean
			yy := y
			parsed.Year = &yy
		}
	}
	if IsSeasonLikeName(name) {
		name = ""
	}
	parsedName := TidyName(parsed.Name, nil)
	if IsSeasonLikeName(parsedName) {
		parsedName = ""
	}
	if name != "" {
		return name
	}
	if parsedName != "" {
		return parsedName
	}
	return "未知剧集"
}

// SeriesGUIDOf _series_guid_of。
func SeriesGUIDOf(sf *ScanFile) string {
	if sf.LocalDir != "" {
		dirpath := strings.TrimRight(sf.LocalDir, "/")
		seriesDir := filepath.Dir(dirpath)
		for seriesDir != "" && seriesDir != "/" && IsSeasonDir(filepath.Base(seriesDir)) {
			seriesDir = filepath.Dir(seriesDir)
		}
		if seriesDir == "" || seriesDir == "/" {
			return ItemGUID(filepath.Dir(sf.Path))
		}
		return ItemGUID(seriesDir)
	}
	stored := sf.Path
	if strings.HasPrefix(stored, "byos://") {
		d := path.Dir(strings.TrimRight(stored, "/"))
		for d != "/" && IsSeasonDir(path.Base(d)) {
			d = path.Dir(d)
		}
		return ItemGUID(d)
	}
	d := strings.TrimRight(sf.DirRel, "/")
	if d == "" {
		d = "/"
	}
	for d != "/" && IsSeasonDir(path.Base(d)) {
		d = path.Dir(d)
	}
	if sf.MountID != nil {
		return ItemGUID(MountPathStr(*sf.MountID, d))
	}
	return ItemGUID(d)
}

// scanFileForStoredPath 由入库路径反推 ScanFile 的目录面
// （claim 的 scan_title 回填推导用：本机路径走 LocalDir、挂载路径
// 走 DirRel、byos 走存储路径目录段）。
func scanFileForStoredPath(p string) *ScanFile {
	sf := &ScanFile{Path: p}
	if strings.HasPrefix(p, "mount://") {
		rest := strings.TrimPrefix(p, "mount://")
		if i := strings.Index(rest, "/"); i >= 0 {
			if id, err := strconv.ParseInt(rest[:i], 10, 64); err == nil {
				sf.MountID = &id
			}
			sf.DirRel = path.Dir("/" + rest[i+1:])
		}
		return sf
	}
	if strings.HasPrefix(p, "byos://") {
		sf.DirRel = path.Dir(p)
		return sf
	}
	sf.LocalDir = filepath.Dir(p)
	return sf
}
