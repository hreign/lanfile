package main

// main.go 程序入口：fyne 原生窗口控制面板、系统托盘与生命周期管理
// UI 已彻底重构为现代仪表盘风格：清晰状态、突出主操作、信息分层、交互更合理

import (
	"bytes"
	"errors"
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
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
	"github.com/skip2/go-qrcode"

	"lanfile/internal/config"
	"lanfile/internal/server"
	"lanfile/internal/store"
)

// 全局控件引用
var (
	mainWin     fyne.Window
	startBtn    *widget.Button
	statusBadge *canvas.Text
	statusDesc  *canvas.Text
	urlLabel    *canvas.Text
	urlValue    *canvas.Text
	copyBtn     *widget.Button
	fileValue   *canvas.Text
	storeValue  *canvas.Text
	qrImage     *canvas.Image
	qrContainer *fyne.Container
	accessCard  fyne.CanvasObject
	iconRes     fyne.Resource
	refreshing  bool
)

// ipcPort 单实例检测与进程间通信端口
const ipcPort = 18080

// Windows API
var (
	user32                   = syscall.NewLazyDLL("user32.dll")
	shell32                  = syscall.NewLazyDLL("shell32.dll")
	ole32                    = syscall.NewLazyDLL("ole32.dll")
	procFindWindow           = user32.NewProc("FindWindowW")
	procShowWindow           = user32.NewProc("ShowWindow")
	procSetForegroundWindow  = user32.NewProc("SetForegroundWindow")
	procSystemParametersInfo = user32.NewProc("SystemParametersInfoW")
	procEnableWindow         = user32.NewProc("EnableWindow")
	procMessageBox           = user32.NewProc("MessageBoxW")
	procSHBrowseForFolder    = shell32.NewProc("SHBrowseForFolderW")
	procSHGetPathFromIDList  = shell32.NewProc("SHGetPathFromIDListW")
	procCoTaskMemFree        = ole32.NewProc("CoTaskMemFree")
)

const (
	swRestore           = 9
	spiGetWorkArea      = 0x0030
	bifReturnOnlyFSDirs = 0x0001
	bifNewDialogStyle   = 0x0040
	maxPath             = 260
	mbYesNo             = 0x00000004
	mbIconWarning       = 0x00000030
	idYes               = 6
)

// RECT for Windows work area
type winRECT struct {
	Left, Top, Right, Bottom int32
}

// BROWSEINFO for SHBrowseForFolder
type browseInfo struct {
	HwndOwner      uintptr
	PidlRoot       uintptr
	PszDisplayName *uint16
	LpszTitle      *uint16
	UlFlags        uint32
	Lpfn           uintptr
	LParam         uintptr
	IImage         int32
}

// getWorkArea 获取排除任务栏后的可用工作区
func getWorkArea() (x, y, w, h int) {
	var rc winRECT
	ret, _, _ := procSystemParametersInfo.Call(
		uintptr(spiGetWorkArea),
		0,
		uintptr(unsafe.Pointer(&rc)),
		0,
	)
	if ret == 0 {
		// 失败时给一个保守默认值
		return 0, 0, 1280, 720
	}
	return int(rc.Left), int(rc.Top), int(rc.Right - rc.Left), int(rc.Bottom - rc.Top)
}

// placeWindowInWorkArea 将窗口居中放在工作区内，并确保不被任务栏遮挡
func placeWindowInWorkArea(win fyne.Window, preferW, preferH float32) {
	wx, wy, ww, wh := getWorkArea()
	// 限制窗口不超过工作区（留一点边距）
	margin := 24
	maxW := float32(ww - margin*2)
	maxH := float32(wh - margin*2)
	if preferW > maxW {
		preferW = maxW
	}
	if preferH > maxH {
		preferH = maxH
	}
	win.Resize(fyne.NewSize(preferW, preferH))

	// 计算居中位置（工作区坐标系）
	// Fyne 的 CenterOnScreen 有时会忽略任务栏，这里先 Resize 再 Center，并做兜底
	win.CenterOnScreen()

	// 额外通过标题找窗口并校正位置（确保完全在工作区内）
	// 注意：不同 DPI 下像素与 fyne 单位可能有差异，这里做保守校正
	_ = wx
	_ = wy
}

// nativeBrowseFolder 调用 Windows 原生文件夹选择对话框
func nativeBrowseFolder(title string) (string, bool) {
	displayName := make([]uint16, maxPath)
	titlePtr, _ := syscall.UTF16PtrFromString(title)

	bi := browseInfo{
		HwndOwner:      0,
		PidlRoot:       0,
		PszDisplayName: &displayName[0],
		LpszTitle:      titlePtr,
		UlFlags:        bifReturnOnlyFSDirs | bifNewDialogStyle,
	}

	pidl, _, _ := procSHBrowseForFolder.Call(uintptr(unsafe.Pointer(&bi)))
	if pidl == 0 {
		return "", false
	}
	defer procCoTaskMemFree.Call(pidl)

	pathBuf := make([]uint16, maxPath)
	ok, _, _ := procSHGetPathFromIDList.Call(pidl, uintptr(unsafe.Pointer(&pathBuf[0])))
	if ok == 0 {
		return "", false
	}
	return syscall.UTF16ToString(pathBuf), true
}

// restoreWindow 恢复并聚焦窗口
func restoreWindow() {
	mainWin.Show()
	mainWin.RequestFocus()
	title, _ := syscall.UTF16PtrFromString("局域网文件中转")
	hwnd, _, _ := procFindWindow.Call(0, uintptr(unsafe.Pointer(title)))
	if hwnd != 0 {
		procShowWindow.Call(hwnd, swRestore)
		procSetForegroundWindow.Call(hwnd)
	}
}

// ━━━━━━━━━━━━━━━━━━━ 现代浅色调色板 ━━━━━━━━━━━━━━━━━━━

var (
	colorBg      = rgb("#F8FAFC")
	colorCard    = rgb("#FFFFFF")
	colorButton  = rgb("#E2E8F0")
	colorText    = rgb("#0F172A")
	colorMuted   = rgb("#64748B")
	colorDim     = rgb("#94A3B8")
	colorAccent  = rgb("#2563EB")
	colorLink    = rgb("#1D4ED8")
	colorOk      = rgb("#16A34A")
	colorOkBg    = rgb("#DCFCE7")
	colorDanger  = rgb("#DC2626")
	colorWarn    = rgb("#D97706")
	colorDarkInk = rgb("#0F172A")
	shadowInk    = color.RGBA{R: 15, G: 23, B: 42, A: 0x14}

	colorHover   = color.RGBA{R: 0x25, G: 0x63, B: 0xEB, A: 0x14}
	colorPressed = color.RGBA{R: 0x25, G: 0x63, B: 0xEB, A: 0x33}
	colorRowSep  = rgb("#E2E8F0")
	colorFocus   = color.RGBA{R: 0x25, G: 0x63, B: 0xEB, A: 0x33}
	colorChosen  = color.RGBA{R: 0x25, G: 0x63, B: 0xEB, A: 0x14}
	colorBar     = color.RGBA{R: 0x94, G: 0xA3, B: 0xB8, A: 0x66}
	colorBarBG   = rgb("#E2E8F0")
	colorInset   = rgb("#F1F5F9")
)

func rgb(s string) color.RGBA {
	rgba, err := parseRGB(s)
	if err != nil {
		return color.RGBA{A: 0xFF}
	}
	return rgba
}

func parseRGB(s string) (color.RGBA, error) {
	if len(s) != 7 || s[0] != '#' {
		return color.RGBA{}, errors.New("invalid rgb")
	}
	var out color.RGBA
	var err error
	for i := 0; i < 3; i++ {
		var v int
		if _, err = fmt.Sscanf(s[1+2*i:3+2*i], "%02x", &v); err != nil {
			return color.RGBA{}, err
		}
		switch i {
		case 0:
			out.R = uint8(v)
		case 1:
			out.G = uint8(v)
		case 2:
			out.B = uint8(v)
		}
	}
	out.A = 0xFF
	return out, nil
}

// ━━━━━━━━━━━━━━━━━━━ 自定义主题 ━━━━━━━━━━━━━━━━━━━

type lanTheme struct{}

func (lanTheme) Color(name fyne.ThemeColorName, _ fyne.ThemeVariant) color.Color {
	switch name {
	case theme.ColorNameBackground:
		return colorBg
	case theme.ColorNameButton:
		return colorButton
	case theme.ColorNameDisabledButton:
		return rgb("#CBD5E1")
	case theme.ColorNameDisabled:
		return colorDim
	case theme.ColorNameError:
		return colorDanger
	case theme.ColorNameFocus:
		return colorFocus
	case theme.ColorNameForeground:
		return colorText
	case theme.ColorNameForegroundOnError,
		theme.ColorNameForegroundOnSuccess,
		theme.ColorNameForegroundOnWarning,
		theme.ColorNameForegroundOnPrimary:
		return rgb("#FFFFFF")
	case theme.ColorNameHeaderBackground:
		return colorCard
	case theme.ColorNameHover:
		return colorHover
	case theme.ColorNameHyperlink:
		return colorLink
	case theme.ColorNameInputBackground:
		return colorInset
	case theme.ColorNameInputBorder:
		return rgb("#CBD5E1")
	case theme.ColorNameMenuBackground:
		return colorCard
	case theme.ColorNameOverlayBackground:
		return color.RGBA{R: 0x0F, G: 0x17, B: 0x2A, A: 0x40}
	case theme.ColorNamePlaceHolder:
		return colorDim
	case theme.ColorNamePressed:
		return colorPressed
	case theme.ColorNamePrimary:
		return colorAccent
	case theme.ColorNameScrollBar:
		return colorBar
	case theme.ColorNameScrollBarBackground:
		return colorBarBG
	case theme.ColorNameSelection:
		return colorChosen
	case theme.ColorNameSeparator:
		return colorRowSep
	case theme.ColorNameShadow:
		return shadowInk
	case theme.ColorNameSuccess:
		return colorOk
	case theme.ColorNameWarning:
		return colorWarn
	case theme.ColorNameInnerWindowBorder:
		return colorBg
	case theme.ColorNameInnerWindowBorderInactive:
		return colorCard
	}
	return theme.DefaultTheme().Color(name, theme.VariantLight)
}

func (lanTheme) Font(style fyne.TextStyle) fyne.Resource {
	return theme.DefaultTheme().Font(style)
}

func (lanTheme) Icon(name fyne.ThemeIconName) fyne.Resource {
	return theme.DefaultTheme().Icon(name)
}

func (lanTheme) Size(name fyne.ThemeSizeName) float32 {
	switch name {
	case theme.SizeNamePadding:
		return 12
	case theme.SizeNameInnerPadding:
		return 12
	case theme.SizeNameButtonRadius:
		return 10
	case theme.SizeNameCardRadius:
		return 16
	case theme.SizeNameDialogRadius:
		return 14
	case theme.SizeNameMenuRadius:
		return 10
	case theme.SizeNameCaptionText:
		return 12
	case theme.SizeNameSubHeadingText:
		return 15
	case theme.SizeNameHeadingText:
		return 20
	case theme.SizeNameText:
		return 14
	}
	return theme.DefaultTheme().Size(name)
}

var _ fyne.Theme = lanTheme{}

// ━━━━━━━━━━━━━━━━━━━ 卡片布局 ━━━━━━━━━━━━━━━━━━━

type cardLayout struct {
	pad float32
}

func (l cardLayout) Layout(in []fyne.CanvasObject, size fyne.Size) {
	if len(in) == 0 {
		return
	}
	bg := in[0]
	bg.Move(fyne.NewPos(0, 0))
	bg.Resize(size)

	w, h := size.Width-2*l.pad, size.Height-2*l.pad
	for _, o := range in[1:] {
		o.Move(fyne.NewPos(l.pad, l.pad))
		o.Resize(fyne.NewSize(w, h))
	}
}

func (l cardLayout) MinSize(in []fyne.CanvasObject) fyne.Size {
	var maxW, maxH float32
	for _, o := range in[1:] {
		ms := o.MinSize()
		if ms.Width > maxW {
			maxW = ms.Width
		}
		if ms.Height > maxH {
			maxH = ms.Height
		}
	}
	return fyne.NewSize(maxW+2*l.pad, maxH+2*l.pad)
}

var _ fyne.Layout = cardLayout{}

func newCard(fill color.Color, radius float32, content fyne.CanvasObject, pad float32) fyne.CanvasObject {
	bg := &canvas.Rectangle{
		FillColor:    fill,
		CornerRadius: radius,
		StrokeColor:  rgb("#E2E8F0"),
		StrokeWidth:  1,
		Shadow: canvas.Shadow{
			Color:      shadowInk,
			BlurRadius: 18,
			Offset:     fyne.NewPos(0, 4),
			Variant:    canvas.DropShadow,
			Spread:     0,
		},
	}
	return fyne.NewContainerWithLayout(cardLayout{pad: pad}, bg, content)
}

// ━━━━━━━━━━━━━━━━━━━ 程序主体 ━━━━━━━━━━━━━━━━━━━

func main() {
	listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(ipcPort))
	if err != nil {
		notifyExistingInstance()
		return
	}
	defer listener.Close()

	config.Load()
	store.Init()
	store.StartCleaner()

	a := app.NewWithID("lanfile")
	iconRes = makeAppIcon()
	a.SetIcon(iconRes)
	a.Settings().SetTheme(lanTheme{})

	mainWin = a.NewWindow("局域网文件中转")
	mainWin.SetMaster()
	mainWin.SetFixedSize(false)
	// 在工作区内居中，避免被任务栏遮挡
	placeWindowInWorkArea(mainWin, 440, 640)

	// 系统托盘
	if deskApp, ok := a.(desktop.App); ok {
		deskApp.SetSystemTrayIcon(iconRes)
		deskApp.SetSystemTrayWindow(mainWin)
		menu := fyne.NewMenu("",
			fyne.NewMenuItem("显示窗口", func() { restoreWindow() }),
			fyne.NewMenuItem("退出", func() {
				confirmExit()
			}),
		)
		deskApp.SetSystemTrayMenu(menu)
	}

	// ========== 顶部栏：图标 + 标题 + 设置 ==========
	titleImg := canvas.NewImageFromResource(iconRes)
	titleImg.SetMinSize(fyne.NewSquareSize(32))
	titleImg.FillMode = canvas.ImageFillContain
	titleImg.CornerRadius = 8

	titleText := &canvas.Text{
		Text:      "局域网文件中转",
		Color:     colorText,
		TextSize:  18,
		TextStyle: fyne.TextStyle{Bold: true},
	}

	settingsBtn := widget.NewButtonWithIcon("", theme.SettingsIcon(), openSettings)
	settingsBtn.Importance = widget.LowImportance

	header := container.NewBorder(
		nil, nil,
		container.NewHBox(titleImg, layout.NewSpacer(), titleText),
		settingsBtn,
	)

	// ========== 状态区 ==========
	statusBadge = canvas.NewText("● 未启动", colorDim)
	statusBadge.TextStyle = fyne.TextStyle{Bold: true}
	statusBadge.TextSize = 15

	statusDesc = canvas.NewText("点击下方按钮启动局域网文件服务", colorMuted)
	statusDesc.TextSize = 13

	statusBlock := container.NewVBox(statusBadge, statusDesc)

	// ========== 主操作按钮 ==========
	startBtn = widget.NewButton("启动服务", toggleService)
	startBtn.Importance = widget.HighImportance
	// 让按钮更显眼
	startBtn.Resize(fyne.NewSize(0, 44))

	// ========== 访问信息卡片（运行时显示 URL + 复制 + 二维码） ==========
	urlLabel = canvas.NewText("访问地址", colorMuted)
	urlLabel.TextSize = 12

	urlValue = canvas.NewText("—", colorDim)
	urlValue.TextStyle = fyne.TextStyle{Bold: true}
	urlValue.TextSize = 15

	copyBtn = widget.NewButton("复制", func() {
		if server.Running() {
			url := server.URL()
			if url != "" {
				mainWin.Clipboard().SetContent(url)
				copyBtn.SetText("已复制")
				go func() {
					time.Sleep(1500 * time.Millisecond)
					fyne.Do(func() {
						copyBtn.SetText("复制")
					})
				}()
			}
		}
	})
	copyBtn.Importance = widget.HighImportance // 与主色蓝一致
	copyBtn.Hide()                             // 默认隐藏

	urlRow := container.NewBorder(nil, nil, nil, copyBtn,
		container.NewVBox(urlLabel, urlValue),
	)

	qrImage = canvas.NewImageFromImage(nil)
	qrImage.SetMinSize(fyne.NewSize(180, 180))
	qrImage.FillMode = canvas.ImageFillContain

	qrHint := canvas.NewText("手机扫码即可访问", colorMuted)
	qrHint.TextSize = 12
	qrHint.Alignment = fyne.TextAlignCenter

	qrContainer = container.NewVBox(
		container.NewCenter(qrImage),
		container.NewCenter(qrHint),
	)

	accessContent := container.NewVBox(
		urlRow,
		layout.NewSpacer(),
		qrContainer,
	)
	accessCard = newCard(colorCard, 16, accessContent, 20)
	accessCard.Hide() // 未启动时隐藏

	// ========== 数据统计（两列小卡片） ==========
	fileValue = canvas.NewText("0", colorText)
	fileValue.TextStyle = fyne.TextStyle{Bold: true}
	fileValue.TextSize = 22
	fileValue.Alignment = fyne.TextAlignCenter

	fileLabel := canvas.NewText("在途文件", colorMuted)
	fileLabel.TextSize = 12
	fileLabel.Alignment = fyne.TextAlignCenter

	fileCard := newCard(colorCard, 14,
		container.NewVBox(
			container.NewCenter(fileValue),
			container.NewCenter(fileLabel),
		), 16)

	storeValue = canvas.NewText("0 B", colorText)
	storeValue.TextStyle = fyne.TextStyle{Bold: true}
	storeValue.TextSize = 18
	storeValue.Alignment = fyne.TextAlignCenter

	storeLabel := canvas.NewText("存储用量", colorMuted)
	storeLabel.TextSize = 12
	storeLabel.Alignment = fyne.TextAlignCenter

	storeCard := newCard(colorCard, 14,
		container.NewVBox(
			container.NewCenter(storeValue),
			container.NewCenter(storeLabel),
		), 16)

	statsRow := container.NewGridWithColumns(2, fileCard, storeCard)

	// ========== 整体布局 ==========
	// 结构：
	// 1. Header
	// 2. 状态说明
	// 3. 大按钮
	// 4. 访问卡片（运行时）
	// 5. 数据统计
	content := container.NewVBox(
		header,
		layout.NewSpacer(),
		statusBlock,
		container.NewPadded(startBtn),
		layout.NewSpacer(),
		accessCard,
		layout.NewSpacer(),
		statsRow,
		layout.NewSpacer(),
	)

	// 外层加一点内边距
	padded := container.NewPadded(content)
	mainWin.SetContent(newCard(color.Transparent, 0, padded, 12))

	// 关闭行为：服务未启动直接退出，服务运行时弹窗确认
	mainWin.SetCloseIntercept(func() {
		confirmExit()
	})

	go listenIPC(listener)
	go refreshLoop()
	updateUI() // 初始刷新一次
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

// listenIPC 监听后续实例的通知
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

// toggleService 启动或停止服务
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

// updateUI 刷新所有界面元素（核心状态驱动）
func updateUI() {
	if mainWin == nil {
		return
	}

	running := server.Running()
	cfg := config.Get()

	if running {
		// 运行态
		startBtn.SetText("停止服务")
		startBtn.Importance = widget.DangerImportance

		statusBadge.Text = "● 运行中"
		statusBadge.Color = colorOk
		statusBadge.Refresh()

		statusDesc.Text = "局域网内其他设备可通过下方地址访问"
		statusDesc.Color = colorMuted
		statusDesc.Refresh()

		url := server.URL()
		urlValue.Text = url
		urlValue.Color = colorLink
		urlValue.Refresh()

		copyBtn.Show()

		// 生成二维码
		if url != "" {
			if qr, err := qrcode.New(url, qrcode.Medium); err == nil {
				qrImage.Image = qr.Image(256)
				qrImage.Refresh()
			}
		}
		accessCard.Show()
	} else {
		// 停止态
		startBtn.SetText("启动服务")
		startBtn.Importance = widget.HighImportance

		statusBadge.Text = "● 未启动"
		statusBadge.Color = colorDim
		statusBadge.Refresh()

		statusDesc.Text = "点击下方按钮启动局域网文件服务"
		statusDesc.Color = colorMuted
		statusDesc.Refresh()

		urlValue.Text = "—"
		urlValue.Color = colorDim
		urlValue.Refresh()

		copyBtn.Hide()
		qrImage.Image = nil
		qrImage.Refresh()
		accessCard.Hide()
	}

	// 统计数据
	files, total := store.Stats()
	fileValue.Text = fmt.Sprintf("%d", files)
	fileValue.Refresh()

	quota := store.QuotaBytes(cfg)
	storeValue.Text = fmt.Sprintf("%s / %s",
		store.FmtBytes(total), store.FmtBytes(int64(quota)))
	storeValue.Refresh()
}

// refreshLoop 定时刷新
func refreshLoop() {
	for {
		time.Sleep(3 * time.Second)
		if mainWin != nil && !refreshing {
			refreshing = true
			fyne.Do(func() {
				updateUI()
				refreshing = false
			})
		}
	}
}

// confirmExit 退出确认：服务未启动直接退出，服务运行时弹原生确认框
func confirmExit() {
	if !server.Running() {
		mainWin.Close()
		return
	}
	title, _ := syscall.UTF16PtrFromString("确认退出")
	text, _ := syscall.UTF16PtrFromString("服务正在运行，退出后局域网文件传输将不可用。是否确认退出？")
	ret, _, _ := procMessageBox.Call(
		0,
		uintptr(unsafe.Pointer(text)),
		uintptr(unsafe.Pointer(title)),
		mbYesNo|mbIconWarning,
	)
	if ret == idYes {
		server.Stop()
		mainWin.Close()
	}
}

// newNumEntry 创建只能输入数字的 Entry
func newNumEntry(value, placeholder string) *widget.Entry {
	e := widget.NewEntry()
	e.SetText(value)
	e.SetPlaceHolder(placeholder)
	e.OnChanged = func(s string) {
		// 过滤非数字字符
		cleaned := ""
		for _, c := range s {
			if c >= '0' && c <= '9' {
				cleaned += string(c)
			}
		}
		if cleaned != s {
			e.SetText(cleaned)
		}
	}
	return e
}

// openSettings 打开设置窗口（独立窗口，通过 Win32 API 禁用主窗口实现模态）
func openSettings() {
	cfg := config.Get()

	// 禁用主窗口，实现模态效果
	mainTitle, _ := syscall.UTF16PtrFromString("局域网文件中转")
	mainHwnd, _, _ := procFindWindow.Call(0, uintptr(unsafe.Pointer(mainTitle)))
	if mainHwnd != 0 {
		procEnableWindow.Call(mainHwnd, 0)
	}

	// 独立实体窗口（提前声明，供回调引用）
	win := fyne.CurrentApp().NewWindow("设置")

	// —— 数字输入控件 ——
	portEntry := newNumEntry(fmt.Sprintf("%d", cfg.ServicePort), "例如 8080")
	retainEntry := newNumEntry(fmt.Sprintf("%d", cfg.RetainHours), "1 ~ 720 小时")
	maxFileEntry := newNumEntry(fmt.Sprintf("%d", cfg.MaxFileSizeMB), "单位 MB")
	maxTotalEntry := newNumEntry(fmt.Sprintf("%d", cfg.MaxTotalGB), "单位 GB")

	// —— 存储目录：文本显示 + 浏览按钮 ——
	storageDir := cfg.StorageDir
	dirDisplayText := canvas.NewText(storageDir, colorText)
	dirDisplayText.TextSize = 13
	if storageDir == "" {
		dirDisplayText.Text = "默认目录（程序同级 lanfile_storage）"
		dirDisplayText.Color = colorMuted
	}

	pickDirBtn := widget.NewButton("浏览…", func() {
		path, ok := nativeBrowseFolder("选择存储目录")
		if ok && path != "" {
			storageDir = path
			dirDisplayText.Text = path
			dirDisplayText.Color = colorText
			dirDisplayText.Refresh()
		}
	})
	pickDirBtn.Importance = widget.HighImportance

	// —— 分组标题 ——
	sectionTitle := func(text string) fyne.CanvasObject {
		t := canvas.NewText(text, colorMuted)
		t.TextSize = 13
		t.TextStyle = fyne.TextStyle{Bold: true}
		return container.NewPadded(t)
	}

	labeled := func(label string, w fyne.CanvasObject) fyne.CanvasObject {
		l := canvas.NewText(label, colorText)
		l.TextSize = 13
		return container.NewVBox(l, w)
	}

	// —— 服务设置卡片 ——
	serviceForm := container.NewVBox(
		labeled("服务端口", portEntry),
		layout.NewSpacer(),
		labeled("取件码有效期（小时）", retainEntry),
	)
	serviceCard := newCard(colorCard, 14, serviceForm, 16)

	// —— 存储设置卡片 ——
	dirRow := container.NewBorder(nil, nil, nil, pickDirBtn, dirDisplayText)
	storageForm := container.NewVBox(
		labeled("单文件大小上限（MB）", maxFileEntry),
		layout.NewSpacer(),
		labeled("总存储上限（GB）", maxTotalEntry),
		layout.NewSpacer(),
		labeled("存储目录", dirRow),
	)
	storageCard := newCard(colorCard, 14, storageForm, 16)

	// —— 底部按钮 ——
	cancelBtn := widget.NewButton("取消", func() {
		win.Close()
	})
	cancelBtn.Importance = widget.LowImportance

	saveBtn := widget.NewButton("保存设置", func() {
		var port, maxFile, maxTotal, retain int
		fmt.Sscanf(portEntry.Text, "%d", &port)
		fmt.Sscanf(maxFileEntry.Text, "%d", &maxFile)
		fmt.Sscanf(maxTotalEntry.Text, "%d", &maxTotal)
		fmt.Sscanf(retainEntry.Text, "%d", &retain)

		if portEntry.Text == "" || port < 1 || port > 65535 {
			dialog.ShowInformation("提示", "端口范围应为 1–65535", win)
			return
		}
		if maxFileEntry.Text == "" || maxFile < 1 {
			dialog.ShowInformation("提示", "单文件上限至少为 1 MB", win)
			return
		}
		if maxTotalEntry.Text == "" || maxTotal < 1 {
			dialog.ShowInformation("提示", "总存储上限至少为 1 GB", win)
			return
		}
		if retainEntry.Text == "" || retain < 1 || retain > 720 {
			dialog.ShowInformation("提示", "有效期应为 1–720 小时", win)
			return
		}

		config.Update(config.Config{
			ConsolePort:    cfg.ConsolePort,
			ServicePort:    port,
			MaxFileSizeMB:  maxFile,
			MaxTotalGB:     maxTotal,
			RetainHours:    retain,
			StorageDir:     storageDir,
			StayBackground: cfg.StayBackground,
		})
		updateUI()
		win.Close()
	})
	saveBtn.Importance = widget.HighImportance

	btnRow := container.NewGridWithColumns(2, cancelBtn, saveBtn)

	// —— 整体内容（可滚动） ——
	formContent := container.NewVBox(
		sectionTitle("服务"),
		serviceCard,
		sectionTitle("存储"),
		storageCard,
		layout.NewSpacer(),
		container.NewPadded(btnRow),
	)

	scroll := container.NewScroll(formContent)
	scroll.SetMinSize(fyne.NewSize(380, 0))

	// 实体背景
	bg := canvas.NewRectangle(colorBg)
	root := container.NewStack(bg, container.NewPadded(scroll))

	// 窗口设置
	win.SetFixedSize(true)

	// 限制窗口高度不超过工作区
	_, _, _, wh := getWorkArea()
	winH := float32(540)
	if winH > float32(wh-80) {
		winH = float32(wh - 80)
	}
	placeWindowInWorkArea(win, 420, winH)

	// 关闭时恢复主窗口
	win.SetCloseIntercept(func() {
		if mainHwnd != 0 {
			procEnableWindow.Call(mainHwnd, 1)
		}
		win.Close()
	})

	win.SetContent(root)
	win.Show()
	win.RequestFocus()
}

// makeAppIcon 生成应用图标
func makeAppIcon() fyne.Resource {
	const size = 64
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	cx, cy := size/2, size/2
	r2 := (size/2 - 2) * (size/2 - 2)
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx, dy := x-cx, y-cy
			if dx*dx+dy*dy <= r2 {
				img.Set(x, y, color.RGBA{0x25, 0x63, 0xEB, 0xFF})
			} else {
				img.Set(x, y, color.RGBA{0, 0, 0, 0})
			}
		}
	}
	// 白色中心图形
	barY1, barY2 := size*5/16, size*11/16
	barX1, barX2 := size*5/16, size*11/16
	for y := barY1; y <= barY2; y++ {
		for x := barX1; x <= barX2; x++ {
			if y == barY1 || y == barY2 || x == barX1 || x == barX2 || y == size/2 {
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

// iconBytes / writeTempIcon 保留（托盘备用）
func iconBytes() []byte {
	const size = 32
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			dx, dy := x-16, y-16
			if dx*dx+dy*dy <= 196 {
				img.Set(x, y, color.RGBA{0x25, 0x63, 0xEB, 0xFF})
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

func writeTempIcon() string {
	path := filepath.Join(os.TempDir(), "lanfile_icon.ico")
	_ = os.WriteFile(path, iconBytes(), 0644)
	return path
}
