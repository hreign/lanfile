package store

// store.go 文件中转存储：取件码管理、磁盘容量检测与过期清理

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"lanfile/internal/config"
)

// StoredFile 单个已存文件信息
type StoredFile struct {
	ID   string `json:"id"`   // 文件标识
	Name string `json:"name"` // 原始文件名
	Size int64  `json:"size"` // 字节数
}

// Transfer 一次上传对应一个取件码
type Transfer struct {
	Code     string       `json:"code"`
	Files    []StoredFile `json:"files"`
	ExpireAt time.Time    `json:"expireAt"`
}

var (
	mu        sync.Mutex
	transfers = map[string]*Transfer{}
	metaFile  string
)

// ErrTooLarge 超出大小限制
var ErrTooLarge = errors.New("文件超出大小限制")

// ErrQuotaFull 超出总存储上限
var ErrQuotaFull = errors.New("总存储空间已满")

// diskSpace 通过 GetDiskFreeSpaceExW 查询磁盘容量
func diskSpace(dir string) (total, free uint64, err error) {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	proc := kernel32.NewProc("GetDiskFreeSpaceExW")
	pathPtr, _ := syscall.UTF16PtrFromString(dir)
	var avail, t, f uint64
	r, _, e := proc.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		uintptr(unsafe.Pointer(&avail)),
		uintptr(unsafe.Pointer(&t)),
		uintptr(unsafe.Pointer(&f)),
	)
	if r == 0 {
		err = e
	}
	return t, f, err
}

// QuotaBytes 计算总存储上限字节数（-1 表示磁盘 75%）
func QuotaBytes(cfg config.Config) uint64 {
	if cfg.MaxTotalGB > 0 {
		return uint64(cfg.MaxTotalGB) * 1024 * 1024 * 1024
	}
	total, _, err := diskSpace(config.StorageDir())
	if err != nil {
		return 0
	}
	return total * 75 / 100
}

// Init 初始化存储目录并恢复元数据
func Init() {
	_ = os.MkdirAll(config.StorageDir(), 0755)
	metaFile = filepath.Join(config.StorageDir(), "meta.json")
	raw, err := os.ReadFile(metaFile)
	if err != nil {
		return
	}
	var list []*Transfer
	if json.Unmarshal(raw, &list) == nil {
		mu.Lock()
		for _, t := range list {
			if time.Now().Before(t.ExpireAt) {
				transfers[t.Code] = t
			} else {
				_ = os.RemoveAll(filepath.Join(config.StorageDir(), t.Code))
			}
		}
		mu.Unlock()
	}
}

// persistLocked 将元数据写入磁盘（需持有锁）
func persistLocked() {
	list := make([]*Transfer, 0, len(transfers))
	for _, t := range transfers {
		list = append(list, t)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Code < list[j].Code })
	raw, _ := json.MarshalIndent(list, "", "  ")
	_ = os.WriteFile(metaFile, raw, 0644)
}

// genCode 生成 6 位无歧义字符取件码
func genCode() string {
	const chars = "23456789ABCDEFGHJKLMNPQRSTUVWXYZ"
	max := big.NewInt(int64(len(chars)))
	code := make([]byte, 6)
	for i := range code {
		n, _ := rand.Int(rand.Reader, max)
		code[i] = chars[n.Int64()]
	}
	return string(code)
}

// NewTransfer 保存上传文件并生成取件码
func NewTransfer(files []StoredFile) (*Transfer, error) {
	cfg := config.Get()
	now := time.Now()
	quota := QuotaBytes(cfg)
	mu.Lock()
	defer mu.Unlock()
	if quota > 0 {
		var sum int64
		for _, t := range transfers {
			for _, f := range t.Files {
				sum += f.Size
			}
		}
		for _, f := range files {
			sum += f.Size
		}
		if uint64(sum) > quota {
			return nil, ErrQuotaFull
		}
	}
	var code string
	for {
		code = genCode()
		if _, ok := transfers[code]; !ok {
			break
		}
	}
	t := &Transfer{Code: code, Files: files, ExpireAt: now.Add(time.Duration(cfg.RetainHours) * time.Hour)}
	transfers[code] = t
	persistLocked()
	return t, nil
}

// GetTransfer 查询取件码对应的记录
func GetTransfer(code string) *Transfer {
	mu.Lock()
	defer mu.Unlock()
	return transfers[code]
}

// CleanupOnce 清理过期记录及文件，返回清理数量
func CleanupOnce() int {
	now := time.Now()
	mu.Lock()
	var expired []*Transfer
	for code, t := range transfers {
		if now.After(t.ExpireAt) {
			expired = append(expired, t)
			delete(transfers, code)
		}
	}
	if len(expired) > 0 {
		persistLocked()
	}
	mu.Unlock()
	for _, t := range expired {
		_ = os.RemoveAll(filepath.Join(config.StorageDir(), t.Code))
	}
	return len(expired)
}

// StartCleaner 启动周期清理协程
func StartCleaner() {
	go func() {
		for {
			CleanupOnce()
			time.Sleep(time.Minute)
		}
	}()
}

// Stats 汇总服务统计信息
func Stats() (files int, total int64) {
	mu.Lock()
	defer mu.Unlock()
	for _, t := range transfers {
		files += len(t.Files)
		for _, f := range t.Files {
			total += f.Size
		}
	}
	return
}

// FmtBytes 人类可读字节数
func FmtBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.2f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.2f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}