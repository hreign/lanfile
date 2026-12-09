package config

// config.go 应用配置的加载、保存与默认值管理

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// Config 应用配置
type Config struct {
	ConsolePort    int    `json:"consolePort"`    // 控制台端口（已废弃，保留兼容）
	ServicePort    int    `json:"servicePort"`    // 局域网服务端口
	MaxFileSizeMB  int    `json:"maxFileSizeMB"`  // 单文件大小上限(MB)，0 不限制
	MaxTotalGB     int    `json:"maxTotalGB"`     // 总存储上限(GB)，-1 表示按磁盘 75%
	RetainHours    int    `json:"retainHours"`    // 取件码有效期(小时)
	StayBackground bool   `json:"stayBackground"` // 关闭窗口后驻留后台
	StorageDir     string `json:"storageDir"`     // 文件存储目录，空则用 exe 同级 lanfile_storage
}

var (
	mu      sync.Mutex
	current *Config
	baseDir string
)

// Default 返回默认配置
func Default() *Config {
	return &Config{
		ConsolePort:    18080,
		ServicePort:    8899,
		MaxFileSizeMB:  0,
		MaxTotalGB:     -1,
		RetainHours:    24,
		StayBackground: true,
		StorageDir:     "",
	}
}

// StorageDir 返回文件存储目录，优先使用配置值，否则用 exe 同级 lanfile_storage
func StorageDir() string {
	mu.Lock()
	defer mu.Unlock()
	if current != nil && current.StorageDir != "" {
		return current.StorageDir
	}
	return filepath.Join(baseDir, "lanfile_storage")
}

// ConfigPath 返回配置文件路径
func ConfigPath() string {
	return filepath.Join(baseDir, "config.json")
}

// Load 从磁盘加载配置，不存在则写入默认值
func Load() *Config {
	mu.Lock()
	defer mu.Unlock()
	baseDir, _ = os.Executable()
	baseDir = filepath.Dir(baseDir)

	cfg := Default()
	raw, err := os.ReadFile(ConfigPath())
	if err == nil {
		_ = json.Unmarshal(raw, cfg)
	}
	current = cfg
	// 直接计算目录，避免调用 StorageDir() 导致死锁
	dir := cfg.StorageDir
	if dir == "" {
		dir = filepath.Join(baseDir, "lanfile_storage")
	}
	_ = os.MkdirAll(dir, 0755)
	if err != nil {
		saveLocked()
	}
	return cfg
}

// Get 获取当前配置副本
func Get() Config {
	mu.Lock()
	defer mu.Unlock()
	return *current
}

// Update 更新并持久化配置
func Update(cfg Config) {
	mu.Lock()
	defer mu.Unlock()
	*current = cfg
	saveLocked()
}

// saveLocked 保存配置到磁盘（需持有锁）
func saveLocked() {
	raw, _ := json.MarshalIndent(current, "", "  ")
	_ = os.WriteFile(ConfigPath(), raw, 0644)
}