package backend

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
	"wails-chdman-gui/backend/utility"
	util "wails-chdman-gui/backend/utility"
	"wails-chdman-gui/backend/utility/process"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// ChdmanService 負責處理 CHD 相關操作，例如解析檔案路徑、Extract CD，以及 Create CD
type ChdmanService struct {
	App    *application.App
	mutex  sync.Mutex
	cancel context.CancelFunc
}

var extractingRegexp = regexp.MustCompile(`Extracting,\s*([0-9]+(?:\.[0-9]+)?)%\s*complete`)
var creatingRegexp = regexp.MustCompile(`Compressing,\s*([0-9]+(?:\.[0-9]+)?)%\s*complete.*\(ratio=([0-9]+(?:\.[0-9]+)?)%\)`)
var firstDataTrackRegexp = regexp.MustCompile(`TRACK:\d+\s+TYPE:(MODE\d_RAW|MODE\d/\d+)`)

// ServiceShutdown 是 Wails v3 的 service lifecycle hook
//
// 當 Wails App 關閉時會自動呼叫，例如使用者按下視窗 X、Cmd+Q 或系統登出；這裡取消目前任務的 context，讓 exec.CommandContext 終止還在執行的 FFmpeg
func (service *ChdmanService) ServiceShutdown() error {
	return service.Cancel()
}

// ParseFilePath 解析輸入的檔案路徑，並將目錄、檔名與副檔名包裝成 ParseFilePathResult 回傳
func (service *ChdmanService) ParseFilePath(filepath string) ParseFilePathResult {
	dir, fileName, ext := util.ParseFilePath(filepath)
	return ParseFilePathResult{Dir: dir, FileName: fileName, Ext: ext}
}

// 使用 chdman 的 extractcd 指令，將 CHD 檔案解開成 CUE/BIN 檔案
func (service *ChdmanService) ExtractCD(inputPath string, platform util.PlatformType) (string, error) {

	dir, fileName, _ := util.ParseFilePath(inputPath)
	_ = service.Cancel()

	if err := util.CheckInputFile(inputPath); err != nil {
		return "", fmt.Errorf("輸入檔案錯誤：%v", err)
	}

	ctx, cancel := util.CreateCancelContext(0)
	service.cancel = cancel
	defer cancel()

	args := utility.ExtractArgs(inputPath, dir, fileName, platform)

	fmt.Print(args)

	command := process.CmdName()
	cmd, err := utility.CreateCommandContext(ctx, command, args)

	if err != nil {
		return "", fmt.Errorf("建立指令失敗：%v", err)
	}

	start := time.Now()

	err = utility.RunCommandStream(
		cmd,
		func(source string, text string) {

			if source != "stderr" {
				return
			}

			matches := extractingRegexp.FindStringSubmatch(text)
			if len(matches) < 2 {
				return
			}

			progress := matches[1] + " %"

			service.App.Event.Emit("extract-progress", map[string]string{
				"progress": progress,
			})
		},
	)

	if err != nil {
		return "", fmt.Errorf("轉檔失敗：%v", err)
	}

	message := fmt.Sprintf("耗時：%s", time.Since(start).Round(time.Millisecond))
	return message, nil
}

// CreateCD 使用 chdman 的 createcd 指令，將 ISO/CUE/BIN 檔案建立成 CHD 檔案
//
// 回傳值：
//   - string：執行成功後的訊息，例如處理耗時
//   - error：執行過程中發生的錯誤
func (service *ChdmanService) CreateCD(inputPath string, isDVD bool) (string, error) {

	dir, fileName, _ := util.ParseFilePath(inputPath)
	_ = service.Cancel()

	if err := util.CheckInputFile(inputPath); err != nil {
		return "", fmt.Errorf("輸入檔案錯誤：%v", err)
	}

	ctx, cancel := util.CreateCancelContext(0)
	service.cancel = cancel
	defer cancel()

	args := utility.CreateArgs(inputPath, dir, fileName, isDVD)
	command := process.CmdName()
	cmd, err := utility.CreateCommandContext(ctx, command, args)

	if err != nil {
		return "", fmt.Errorf("建立指令失敗：%v", err)
	}

	start := time.Now()
	ratio := "0.0 %"

	err = utility.RunCommandStream(
		cmd,
		func(source string, text string) {

			if source != "stderr" {
				return
			}

			matches := creatingRegexp.FindStringSubmatch(text)
			if len(matches) < 3 {
				return
			}

			progress := matches[1] + " %"
			ratio = matches[2] + " %"

			service.App.Event.Emit("create-progress", map[string]string{
				"progress": progress,
				"ratio":    ratio,
			})
		},
	)

	if err != nil {
		return "", fmt.Errorf("轉檔失敗：%v", err)
	}

	message := fmt.Sprintf("耗時：%s, 壓縮率：%s", time.Since(start).Round(time.Millisecond), ratio)
	return message, nil
}

// DetectPlatform 以 chdman info 的 metadata tag 判斷平台。
//   - "DVD "           => PS2
//   - "CHGD" / "CHGT"  => DC
//   - "CHT2" / "CHTR"  => CD 型，依第一個資料軌的 TYPE 區分 PS / SS
//
// 注意：PS 與 SS 共用 CHT2，只能以軌道模式推測：
// MODE2_RAW 視為 PS，MODE1_RAW 視為 SS，無法保證 100% 準確。
func (service *ChdmanService) DetectPlatform(chdPath string) (util.PlatformType, error) {

	out, err := exec.Command(process.CmdName(), "info", "-i", chdPath).Output()

	if err != nil {
		return util.PlatformUnknown, fmt.Errorf("無法讀取 CHD 資訊: %w", err)
	}

	info := string(out)

	switch {
	case strings.Contains(info, "Tag='DVD '"):
		return util.PlatformPS2, nil
	case strings.Contains(info, "Tag='CHGD'"), strings.Contains(info, "Tag='CHGT'"):
		return util.PlatformDC, nil
	case strings.Contains(info, "Tag='CHT2'"), strings.Contains(info, "Tag='CHTR'"):
		return detectCDPlatform(info), nil
	}
	return util.PlatformUnknown, nil
}

// 判斷是不是DVD
func (service *ChdmanService) CheckDVD(chdPath string) (bool, error) {
	platform, err := service.DetectPlatform(chdPath)
	return platform == util.PlatformPS2, err
}

// Cancel 供 Wails 前端呼叫，主動停止目前正在執行的 chdman 任務
func (service *ChdmanService) Cancel() error {

	service.mutex.Lock()
	defer service.mutex.Unlock()

	if service.cancel != nil {
		service.cancel()
		return nil
	}

	return errors.New("no running compose task")
}

func detectCDPlatform(info string) util.PlatformType {

	for _, match := range firstDataTrackRegexp.FindAllStringSubmatch(info, -1) {
		switch {
		case strings.HasPrefix(match[1], "MODE2"):
			return util.PlatformPS
		case strings.HasPrefix(match[1], "MODE1"):
			return util.PlatformSS
		}
	}

	return util.PlatformUnknown
}
