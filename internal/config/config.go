// Package config 是 Go 侧的配置加载层，与现行 Python 后端口径对齐：
//
//   - 同一套 .env 键名（DATABASE_URL、DB_POOL_SIZE、EMBY_IMAGE_WEBP_QUALITY 等），
//     不另发明键名；
//   - 进程环境变量优先于 .env 文件（与现行部署一致）。
//
// 数据库里的 SystemConfig（system_configs 表）是另一条配置通道，由后续步骤
// 在 core 包落地，本包只管 .env/环境变量这一条。
package config

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

// Config 是加载后的键值视图（只读）。
type Config struct {
	values map[string]string
}

// Load 读取 envFile（不存在时不报错，视为空配置），再叠加进程环境变量。
func Load(envFile string) (*Config, error) {
	values := make(map[string]string)
	if envFile != "" {
		f, err := os.Open(envFile)
		switch {
		case err == nil:
			defer f.Close()
			sc := bufio.NewScanner(f)
			sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" || strings.HasPrefix(line, "#") {
					continue
				}
				line = strings.TrimPrefix(line, "export ")
				k, v, ok := strings.Cut(line, "=")
				if !ok {
					continue
				}
				values[strings.TrimSpace(k)] = unquote(strings.TrimSpace(v))
			}
			if err := sc.Err(); err != nil {
				return nil, err
			}
		case os.IsNotExist(err):
			// 没有 .env 文件是合法状态（纯环境变量部署）。
		default:
			return nil, err
		}
	}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		values[k] = v
	}
	return &Config{values: values}, nil
}

func unquote(v string) string {
	if len(v) >= 2 {
		if (v[0] == 0x27 && v[len(v)-1] == 0x27) || (v[0] == 0x22 && v[len(v)-1] == 0x22) { // 0x27=single-quote 0x22=double-quote
			return v[1 : len(v)-1]
		}
	}
	return v
}

// Get 返回键值，缺失时返回 def。
func (c *Config) Get(key, def string) string {
	if v, ok := c.values[key]; ok && v != "" {
		return v
	}
	return def
}

// GetInt 返回整数键值，缺失或非法时返回 def。
func (c *Config) GetInt(key string, def int) int {
	if v, ok := c.values[key]; ok && v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return def
}

// DatabaseURL 与 Python 侧 database.py 同键：DATABASE_URL。
func (c *Config) DatabaseURL() string { return c.Get("DATABASE_URL", "") }

// DBPoolSize 与 Python 侧同键：DB_POOL_SIZE（Python 缺省 25，API 进程缺省 45；
// Go 侧骨架先取 25，后续步骤按进程角色区分）。
func (c *Config) DBPoolSize() int { return c.GetInt("DB_POOL_SIZE", 25) }

// ImageWebPQuality 是示例业务键：与 Python 侧条目图 WebP 化同键
// EMBY_IMAGE_WEBP_QUALITY（缺省 85），证明业务键走同一条加载通道。
func (c *Config) ImageWebPQuality() int { return c.GetInt("EMBY_IMAGE_WEBP_QUALITY", 85) }
