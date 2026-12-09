package server

// server.go 局域网访客 HTTP 服务：上传文件、凭取件码下载、二维码生成

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/skip2/go-qrcode"

	"lanfile/internal/config"
	"lanfile/internal/store"
)

//go:embed web/guest.html
var webFS embed.FS

var (
	srvMu     sync.Mutex
	lanServer *http.Server
	lanAddr   string
)

// writeJSON 输出 JSON 响应
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// servePage 渲染内嵌 HTML 页面
func servePage(w http.ResponseWriter, name string) {
	raw, err := webFS.ReadFile("web/" + name)
	if err != nil {
		http.Error(w, "页面缺失", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(raw)
}

// GuestHandler 访客页面
func GuestHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	servePage(w, "guest.html")
}

// UploadHandler 处理多文件上传，成功返回取件码
func UploadHandler(w http.ResponseWriter, r *http.Request) {
	cfg := config.Get()
	maxFile := int64(cfg.MaxFileSizeMB) * 1024 * 1024
	if maxFile > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, maxFile+10*1024*1024)
	} else {
		r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024*1024)
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "上传请求无效或超出大小限制"})
		return
	}
	forms := r.MultipartForm.File
	if len(forms) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "未选择文件"})
		return
	}
	var stored []store.StoredFile
	for _, headers := range forms {
		for _, fh := range headers {
			if maxFile > 0 && fh.Size > maxFile {
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error": fmt.Sprintf("文件 %s 超出单文件大小限制", fh.Filename)})
				return
			}
			src, err := fh.Open()
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取上传文件失败"})
				return
			}
			id := fmt.Sprintf("%d", time.Now().UnixNano())
			dstPath := filepath.Join(config.StorageDir(), "incoming", id)
			_ = os.MkdirAll(filepath.Dir(dstPath), 0755)
			dst, err := os.Create(dstPath)
			if err != nil {
				src.Close()
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "写入磁盘失败"})
				return
			}
			n, copyErr := io.Copy(dst, src)
			dst.Close()
			src.Close()
			if copyErr != nil {
				_ = os.Remove(dstPath)
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "保存文件失败"})
				return
			}
			stored = append(stored, store.StoredFile{ID: id, Name: fh.Filename, Size: n})
		}
	}
	t, err := store.NewTransfer(stored)
	if err != nil {
		for _, f := range stored {
			_ = os.Remove(filepath.Join(config.StorageDir(), "incoming", f.ID))
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	codeDir := filepath.Join(config.StorageDir(), t.Code)
	_ = os.MkdirAll(codeDir, 0755)
	for _, f := range t.Files {
		_ = os.Rename(filepath.Join(config.StorageDir(), "incoming", f.ID), filepath.Join(codeDir, f.ID))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"code":        t.Code,
		"files":       t.Files,
		"expireAt":    t.ExpireAt.Unix(),
		"expireAtStr": t.ExpireAt.Format("2006-01-02 15:04:05"),
	})
}

// RetrieveHandler 校验取件码并返回文件清单
func RetrieveHandler(w http.ResponseWriter, r *http.Request) {
	var req struct{ Code string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求无效"})
		return
	}
	t := store.GetTransfer(strings.ToUpper(strings.TrimSpace(req.Code)))
	if t == nil || time.Now().After(t.ExpireAt) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "取件码无效或已过期"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"code": t.Code, "files": t.Files, "expireAt": t.ExpireAt.Unix()})
}

// DownloadHandler 通过取件码下载单个文件
func DownloadHandler(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != 3 {
		http.NotFound(w, r)
		return
	}
	code, fileID := parts[1], parts[2]
	t := store.GetTransfer(strings.ToUpper(code))
	if t == nil || time.Now().After(t.ExpireAt) {
		http.Error(w, "取件码无效或已过期", http.StatusNotFound)
		return
	}
	var found *store.StoredFile
	for i := range t.Files {
		if t.Files[i].ID == fileID {
			found = &t.Files[i]
			break
		}
	}
	if found == nil {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(config.StorageDir(), t.Code, fileID)
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+utf8Filename(found.Name))
	http.ServeFile(w, r, path)
}

// utf8Filename 生成 RFC5987 编码的下载文件名
func utf8Filename(name string) string {
	var b strings.Builder
	for _, c := range name {
		if c > 127 || c == '"' || c == '\\' || c == '%' {
			b.WriteString(fmt.Sprintf("%%%02X", c))
		} else {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// QRHandler 生成二维码，支持 text 参数，缺省使用访问地址
func QRHandler(w http.ResponseWriter, r *http.Request) {
	text := strings.TrimSpace(r.URL.Query().Get("text"))
	if text == "" {
		text = URL()
		if text == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "服务未启动"})
			return
		}
	}
	if len(text) > 512 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "内容过长"})
		return
	}
	b, err := qrcode.New(text, qrcode.Medium)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成二维码失败"})
		return
	}
	png, err := b.PNG(256)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "生成二维码失败"})
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(png)
}

// ConfigHandler 返回前端需要的配置信息
func ConfigHandler(w http.ResponseWriter, r *http.Request) {
	cfg := config.Get()
	writeJSON(w, http.StatusOK, map[string]any{
		"retainHours": cfg.RetainHours,
		"expireText":  fmt.Sprintf("%d 小时", cfg.RetainHours),
	})
}

// Start 启动局域网服务
func Start(port int) (string, error) {
	srvMu.Lock()
	defer srvMu.Unlock()
	if lanServer != nil {
		return lanAddr, nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", GuestHandler)
	mux.HandleFunc("/api/upload", UploadHandler)
	mux.HandleFunc("/api/retrieve", RetrieveHandler)
	mux.HandleFunc("/api/config", ConfigHandler)
	mux.HandleFunc("/api/qrcode", QRHandler)
	mux.HandleFunc("/download/", DownloadHandler)
	addr := fmt.Sprintf(":%d", port)
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 30 * time.Second}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	lanServer = srv
	lanAddr = ln.Addr().String()
	go func() { _ = srv.Serve(ln) }()
	return lanAddr, nil
}

// Stop 停止局域网服务
func Stop() {
	srvMu.Lock()
	srv := lanServer
	lanServer = nil
	lanAddr = ""
	srvMu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
}

// Running 是否正在运行
func Running() bool {
	srvMu.Lock()
	defer srvMu.Unlock()
	return lanServer != nil
}

// URL 获取局域网访问地址
func URL() string {
	srvMu.Lock()
	defer srvMu.Unlock()
	if lanServer == nil {
		return ""
	}
	ifaces, _ := net.Interfaces()
	for _, it := range ifaces {
		if it.Flags&net.FlagUp == 0 || it.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := it.Addrs()
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP.To4() == nil || !ipNet.IP.IsPrivate() {
				continue
			}
			return fmt.Sprintf("http://%s:%s/", ipNet.IP.String(), portOf(lanAddr))
		}
	}
	return fmt.Sprintf("http://127.0.0.1:%s/", portOf(lanAddr))
}

// portOf 从地址中提取端口
func portOf(addr string) string {
	if i := strings.LastIndex(addr, ":"); i >= 0 {
		return addr[i+1:]
	}
	return addr
}