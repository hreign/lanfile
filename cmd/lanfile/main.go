package main

// main.go 程序入口：fyne 原生窗口控制面板、系统托盘与生命周期管理

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/driver/desktop"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/widget"
	"github.com/skip2/go-qrcode"

	"lanfile/internal/config"
	"lanfile/internal/server"
	"lanfile/internal/store"
)

// 全局控件引用
var (
	mainWin    fyne.Window
	startBtn   *widget.Button
	statusText *canvas.Text
	urlLbl     *widget.Label
	fileLbl    *widget.Label
	storeLbl   *widget.Label
	qrImage    *canvas.Image
	refreshing bool
)

// ipcPort 单实例检测与进程间通信端口
const ipcPort = 18080

// Windows API：用于恢复最小化窗口
var (
	user32                    = syscall.NewLazyDLL("user32.dll")
	procFindWindow            = user32.NewProc("FindWindowW")
	procShowWindow            = user32.NewProc("ShowWindow")
	procSetForegroundWindow   = user32.NewProc("SetForegroundWindow")
)

const swRestore = 9

// restoreWindow 恢复并聚焦窗口（处理最小化在任务栏和隐藏在托盘两种状态）
func restoreWindow() {
	mainWin.Show()
	mainWin.RequestFocus()
	// 通过 Windows API 强制恢复最小化窗口并置于前台
	title, _ := syscall.UTF16PtrFromString("局域网文件中转")
	hwnd, _, _ := procFindWindow.Call(0, uintptr(unsafe.Pointer(title)))
	if hwnd != 0 {
		procShowWindow.Call(hwnd, swRestore)
		procSetForegroundWindow.Call(hwnd)
	}
}

func main() {
	// 单实例检测：尝试监听 IPC 端口，失败说明已有实例运行
	listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(ipcPort))
	if err != nil {
		// 已有实例运行，通知其显示窗口后退出
		notifyExistingInstance()
		return
	}
	defer listener.Close()

	config.Load()
	store.Init()
	store.StartCleaner()

	a := app.NewWithID("lanfile")
	a.SetIcon(makeAppIcon())

	mainWin = a.NewWindow("局域网文件中转")
	mainWin.SetMaster()
	mainWin.Resize(fyne.NewSize(480, 640))

	// 系统托盘：设置图标、菜单和关联窗口
	if deskApp, ok := a.(desktop.App); ok {
		deskApp.SetSystemTrayIcon(makeAppIcon())
		deskApp.SetSystemTrayWindow(mainWin)
		menu := fyne.NewMenu("",
			fyne.NewMenuItem("显示窗口", func() {
				restoreWindow()
			}),
			fyne.NewMenuItem("退出", func() {
				server.Stop()
				mainWin.Close()
			}),
		)
		deskApp.SetSystemTrayMenu(menu)
	}

	// 标题
	title := widget.NewLabelWithStyle("局域网文件中转",
		fyne.TextAlignCenter, fyne.TextStyle{Bold: true})

	// 启动按钮
	startBtn = widget.NewButton("一键启动", toggleService)
	startBtn.Importance = widget.HighImportance

	// 状态文字（用 canvas.Text 支持颜色）
	statusText = canvas.NewText("未启动", color.RGBA{0x94, 0xA3, 0xB8, 0xFF})
	statusText.TextStyle = fyne.TextStyle{Bold: true}

	urlLbl = widget.NewLabel("—")
	fileLbl = widget.NewLabel("0 个")
	storeLbl = widget.NewLabel("0 B / —")

	infoGrid := container.NewGridWithColumns(2,
		widget.NewLabel("状态"), statusText,
		widget.NewLabel("访问地址"), urlLbl,
		widget.NewLabel("在途文件"), fileLbl,
		widget.NewLabel("存储用量"), storeLbl,
	)

	infoCard := container.NewVBox(
		widget.NewLabelWithStyle("服务信息",
			fyne.TextAlignLeading, fyne.TextStyle{Bold: true}),
		infoGrid,
	)

	// 二维码区域
	qrImage = canvas.NewImageFromImage(nil)
	qrImage.SetMinSize(fyne.NewSize(200, 200))
	qrImage.FillMode = canvas.ImageFillContain

	qrCard := container.NewVBox(
		widget.NewLabelWithStyle("扫码访问",
			fyne.TextAlignCenter, fyne.TextStyle{Bold: true}),
		container.NewCenter(qrImage),
	)

	// 设置按钮
	settingsBtn := widget.NewButton("设置", openSettings)
	settingsBtn.Importance = widget.LowImportance

	// 主布局
	content := container.NewVBox(
		container.NewPadded(title),
		startBtn,
		container.NewPadded(infoCard),
		container.NewPadded(qrCard),
		layout.NewSpacer(),
		container.NewHBox(layout.NewSpacer(), settingsBtn),
	)

	mainWin.SetContent(container.NewPadded(content))

	// 关闭窗口行为：驻留后台或退出
	mainWin.SetCloseIntercept(func() {
		if config.Get().StayBackground {
			mainWin.Hide()
		} else {
			server.Stop()
			mainWin.Close()
		}
	})

	go listenIPC(listener)
	go refreshLoop()
	mainWin.ShowAndRun()
}

// notifyExistingInstance 通知已有实例显示窗口
func notifyExistingInstance() {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(ipcPort), 2*time.Second)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.Write([]byte("show"))
}

// listenIPC 监听后续实例的通知，收到 "show" 时显示窗口
func listenIPC(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 16)
		n, _ := conn.Read(buf)
		conn.Close()
		if n > 0 && string(buf[:n]) == "show" {
			restoreWindow()
		}
	}
}

// toggleService 启动或停止局域网 HTTP 服务
func toggleService() {
	if server.Running() {
		server.Stop()
	} else {
		cfg := config.Get()
		if _, err := server.Start(cfg.ServicePort); err != nil {
			dialog.ShowInformation("错误", "端口被占用或无法监听", mainWin)
		}
	}
	updateUI()
}

// updateUI 刷新所有界面元素
func updateUI() {
	if mainWin == nil {
		return
	}
	running := server.Running()
	if running {
		startBtn.SetText("停止服务")
		statusText.Text = "运行中"
		statusText.Color = color.RGBA{0x22, 0xC5, 0x5E, 0xFF}
		statusText.Refresh()
		urlLbl.SetText(server.URL())
	} else {
		startBtn.SetText("一键启动")
		statusText.Text = "未启动"
		statusText.Color = color.RGBA{0x94, 0xA3, 0xB8, 0xFF}
		statusText.Refresh()
		urlLbl.SetText("—")
	}
	files, total := store.Stats()
	fileLbl.SetText(fmt.Sprintf("%d 个", files))
	cfg := config.Get()
	quota := store.QuotaBytes(cfg)
	storeLbl.SetText(fmt.Sprintf("%s / %s",
		store.FmtBytes(total), store.FmtBytes(int64(quota))))

	if running {
		url := server.URL()
		if url != "" {
			if qr, err := qrcode.New(url, qrcode.Medium); err == nil {
				qrImage.Image = qr.Image(256)
				qrImage.Refresh()
			}
		}
	} else {
		qrImage.Image = nil
		qrImage.Refresh()
	}
}

// refreshLoop 定时刷新状态信息
func refreshLoop() {
	for {
		time.Sleep(3 * time.Second)
		if mainWin != nil && !refreshing {
			refreshing = true
			updateUI()
			refreshing = false
		}
	}
}

// openSettings 打开设置对话框
func openSettings() {
	cfg := config.Get()

	portEntry := widget.NewEntry()
	portEntry.SetText(fmt.Sprintf("%d", cfg.ServicePort))

	maxFileEntry := widget.NewEntry()
	maxFileEntry.SetText(fmt.Sprintf("%d", cfg.MaxFileSizeMB))

	maxTotalEntry := widget.NewEntry()
	maxTotalEntry.SetText(fmt.Sprintf("%d", cfg.MaxTotalGB))

	retainEntry := widget.NewEntry()
	retainEntry.SetText(fmt.Sprintf("%d", cfg.RetainHours))

	stayCheck := widget.NewCheck("关闭窗口后驻留后台", nil)
	stayCheck.SetChecked(cfg.StayBackground)

	storageDirEntry := widget.NewEntry()
	storageDirEntry.SetText(cfg.StorageDir)
	storageDirEntry.SetPlaceHolder("留空则用 exe 同级 lanfile_storage")

	form := &widget.Form{
		Items: []*widget.FormItem{
			{Text: "服务端口", Widget: portEntry},
			{Text: "单文件上限(MB)", Widget: maxFileEntry},
			{Text: "总存储上限(GB)", Widget: maxTotalEntry},
			{Text: "取件码有效期(小时)", Widget: retainEntry},
			{Text: "存储目录", Widget: storageDirEntry},
			{Text: "驻留后台", Widget: stayCheck},
		},
	}

	dialog.ShowCustomConfirm("设置", "保存", "取消", form,
		func(save bool) {
			if !save {
				return
			}
			var port, maxFile, maxTotal, retain int
			fmt.Sscanf(portEntry.Text, "%d", &port)
			fmt.Sscanf(maxFileEntry.Text, "%d", &maxFile)
			fmt.Sscanf(maxTotalEntry.Text, "%d", &maxTotal)
			fmt.Sscanf(retainEntry.Text, "%d", &retain)

			if port < 1 || port > 65535 {
				dialog.ShowInformation("提示", "端口范围应为 1-65535", mainWin)
				return
			}
			if retain < 1 || retain > 720 {
				dialog.ShowInformation("提示", "有效期应为 1-720 小时", mainWin)
				return
			}

			config.Update(config.Config{
				ConsolePort:    cfg.ConsolePort,
				ServicePort:    port,
				MaxFileSizeMB:  maxFile,
				MaxTotalGB:     maxTotal,
				RetainHours:    retain,
				StayBackground: stayCheck.Checked,
				StorageDir:     storageDirEntry.Text,
			})
			updateUI()
		}, mainWin)
}

// makeAppIcon 生成应用图标
func makeAppIcon() fyne.Resource {
	const size = 32
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx, dy := x-16, y-16
			if dx*dx+dy*dy <= 196 {
				img.Set(x, y, color.RGBA{0x3B, 0x82, 0xF6, 0xFF})
			} else {
				img.Set(x, y, color.RGBA{0, 0, 0, 0})
			}
		}
	}
	for y := 12; y <= 19; y++ {
		for x := 8; x <= 23; x++ {
			if y == 12 || y == 19 || x == 8 || x == 23 || y == 16 {
				continue
			}
			img.Set(x, y, color.RGBA{0xFF, 0xFF, 0xFF, 0xFF})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		return fyne.NewStaticResource("icon.png", nil)
	}
	return fyne.NewStaticResource("icon.png", pngBuf.Bytes())
}

// iconBytes 生成 ICO 图标字节（用于系统托盘）
func iconBytes() []byte {
	const size = 32
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx, dy := x-16, y-16
			if dx*dx+dy*dy <= 196 {
				img.Set(x, y, color.RGBA{0x3B, 0x82, 0xF6, 0xFF})
			} else {
				img.Set(x, y, color.RGBA{0, 0, 0, 0})
			}
		}
	}
	for y := 12; y <= 19; y++ {
		for x := 8; x <= 23; x++ {
			if y == 12 || y == 19 || x == 8 || x == 23 || y == 16 {
				continue
			}
			img.Set(x, y, color.RGBA{0xFF, 0xFF, 0xFF, 0xFF})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		return nil
	}
	var out bytes.Buffer
	out.Write([]byte{0, 0, 1, 0, 1, 0})
	out.Write([]byte{size, size, 0, 0, 1, 0, 32, 0})
	n := uint32(pngBuf.Len())
	out.Write([]byte{byte(n), byte(n >> 8), byte(n >> 16), byte(n >> 24)})
	out.Write([]byte{22, 0, 0, 0})
	out.Write(pngBuf.Bytes())
	return out.Bytes()
}

// writeTempIcon 将图标写入临时文件（供系统托盘使用）
func writeTempIcon() string {
	path := filepath.Join(os.TempDir(), "lanfile_icon.ico")
	_ = os.WriteFile(path, iconBytes(), 0644)
	return path
}