package fswatcher

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"sync"
	"syscall"
)

// inotify 递归监听（标准库 syscall）：每目录一个 watch，新建子
// 目录动态加 watch；事件只做记账（onFileEvent），与 watchdog 的
// recursive Observer 在追新口径下等价。

const watchMask = syscall.IN_ATTRIB | syscall.IN_CLOSE_WRITE |
	syscall.IN_CREATE | syscall.IN_DELETE | syscall.IN_MODIFY |
	syscall.IN_MOVED_FROM | syscall.IN_MOVED_TO |
	syscall.IN_MOVE_SELF | syscall.IN_DELETE_SELF

type wdInfo struct {
	libID int64
	root  string
	dir   string
}

type inotifySet struct {
	fd   int
	mu   sync.Mutex
	wds  map[int]wdInfo
	byLib map[int64]map[int]bool
	done chan struct{}
}

func newInotifySet() (*inotifySet, error) {
	fd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return &inotifySet{
		fd: fd, wds: map[int]wdInfo{},
		byLib: map[int64]map[int]bool{}, done: make(chan struct{}),
	}, nil
}

func (s *inotifySet) close() {
	select {
	case <-s.done:
	default:
		close(s.done)
	}
	syscall.Close(s.fd)
}

// addTree 给 root 及其全部子目录建 watch（遍历口径与
// _count_subdirs_capped 相同：stat 跟随防环、子项不跟随判目录）。
func (s *inotifySet) addTree(r *Runner, libID int64, root string) error {
	return s.addTreeFrom(r, libID, root, root)
}

// addTreeFrom 从 startDir 起建 watch，wdInfo 的 root 仍记整棵树的根。
func (s *inotifySet) addTreeFrom(r *Runner, libID int64, root, startDir string) error {
	var firstErr error
	stack := []string{startDir}
	seen := map[[2]int64]bool{}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		st, err := os.Stat(cur)
		if err != nil {
			continue
		}
		stat := st.Sys().(*syscall.Stat_t)
		key := [2]int64{int64(stat.Dev), int64(stat.Ino)}
		if seen[key] {
			continue
		}
		seen[key] = true
		wd, err := syscall.InotifyAddWatch(s.fd, cur, watchMask)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		s.mu.Lock()
		s.wds[wd] = wdInfo{libID: libID, root: root, dir: cur}
		if s.byLib[libID] == nil {
			s.byLib[libID] = map[int]bool{}
		}
		s.byLib[libID][wd] = true
		s.mu.Unlock()
		entries, err := os.ReadDir(cur)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				stack = append(stack, filepath.Join(cur, e.Name()))
			}
		}
	}
	return firstErr
}

func (s *inotifySet) addOne(r *Runner, libID int64, root, dir string) {
	wd, err := syscall.InotifyAddWatch(s.fd, dir, watchMask)
	if err != nil {
		return
	}
	s.mu.Lock()
	s.wds[wd] = wdInfo{libID: libID, root: root, dir: dir}
	if s.byLib[libID] == nil {
		s.byLib[libID] = map[int]bool{}
	}
	s.byLib[libID][wd] = true
	s.mu.Unlock()
}

func (s *inotifySet) removeLib(libID int64) {
	s.mu.Lock()
	wds := s.byLib[libID]
	delete(s.byLib, libID)
	for wd := range wds {
		delete(s.wds, wd)
	}
	s.mu.Unlock()
	for wd := range wds {
		syscall.InotifyRmWatch(s.fd, uint32(wd))
	}
}

func (s *inotifySet) dropWD(wd int) {
	s.mu.Lock()
	if info, ok := s.wds[wd]; ok {
		delete(s.wds, wd)
		if set := s.byLib[info.libID]; set != nil {
			delete(set, wd)
		}
	}
	s.mu.Unlock()
}

// readLoop 读事件：目录事件只做动态 watch 维护，文件事件记账。
func (s *inotifySet) readLoop(r *Runner) {
	buf := make([]byte, 64*1024)
	for {
		n, err := syscall.Read(s.fd, buf)
		if err != nil {
			select {
			case <-s.done:
				return
			default:
			}
			if err == syscall.EINTR {
				continue
			}
			return
		}
		if n <= 0 {
			return
		}
		offset := 0
		for offset+16 <= n {
			ev := parsedEvent{
				wd:   int(int32(binary.LittleEndian.Uint32(buf[offset:]))),
				mask: binary.LittleEndian.Uint32(buf[offset+4:]),
				len:  int(binary.LittleEndian.Uint32(buf[offset+12:])),
			}
			name := ""
			if ev.len > 0 && offset+16+ev.len <= n {
				raw := buf[offset+16 : offset+16+ev.len]
				if i := indexByte(raw, 0); i >= 0 {
					raw = raw[:i]
				}
				name = string(raw)
			}
			s.handle(r, ev, name)
			offset += 16 + ev.len
		}
	}
}

func indexByte(b []byte, c byte) int {
	for i, v := range b {
		if v == c {
			return i
		}
	}
	return -1
}

type parsedEvent struct {
	wd   int
	mask uint32
	len  int
}

func (s *inotifySet) handle(r *Runner, ev parsedEvent, name string) {
	wd := ev.wd
	if ev.mask&syscall.IN_Q_OVERFLOW != 0 {
		return
	}
	if ev.mask&syscall.IN_IGNORED != 0 {
		s.dropWD(wd)
		return
	}
	s.mu.Lock()
	info, ok := s.wds[wd]
	s.mu.Unlock()
	if !ok {
		return
	}
	if name == "" {
		// 被监听目录自身的事件（属性/移动/删除）：目录级，忽略记账
		return
	}
	full := info.dir + "/" + name
	if ev.mask&syscall.IN_ISDIR != 0 {
		// 新目录动态加 watch（后续文件事件才报得到）
		if ev.mask&(syscall.IN_CREATE|syscall.IN_MOVED_TO) != 0 {
			_ = s.addTreeFrom(r, info.libID, info.root, full)
		}
		return
	}
	r.onFileEvent(full)
}
