package factoryctl

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Auto 根据 /run/factory-ctl/mode 执行本阶段自动化产测流程（由 systemd factory-ctl.service 或 SysV S22factory 调用）。
func (c *Controller) Auto(ctx context.Context) error {
	_ = os.MkdirAll(c.Paths.RunDir, 0o755)
	_ = AtomicWriteFile(c.Paths.AutoPIDFile(), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644)
	defer func() { _ = os.Remove(c.Paths.AutoPIDFile()) }()

	// 无显示器/无 vtcon 时 0ms 直接跳过（彻底消除旧版 3s 空等窗口）
	c.maybeActivateFBConsole(ctx)

	modeRaw, _ := os.ReadFile(c.Paths.ModeFile())
	mode := strings.TrimSpace(string(modeRaw))

	switch mode {
	case "pcba":
		_, err := c.RunTests(ctx, nil)
		return err
	case "aging":
		return c.Aging(ctx, AgingRunOptions{})
	case "finish":
		return c.RunQC(ctx, true)
	case "novendor":
		c.setLED("fail", true)
		return fmt.Errorf("vendor storage not ready this boot (mode=novendor)")
	default:
		c.setLED("fail", true)
		return fmt.Errorf("unknown factory mode %q", mode)
	}
}

// maybeActivateFBConsole 仅在存在真实 framebuffer vtconsole 且板型启用显示器时等待绑定，
// 无 vtcon（如 rv1126b-sata）时 0ms 立即返回。
func (c *Controller) maybeActivateFBConsole(ctx context.Context) {
	if c.Cfg != nil && !c.Cfg.Capabilities.HasDisplay {
		return
	}
	vtcons, _ := filepath.Glob(c.Paths.InRoot("/sys/class/vtconsole/vtcon*"))
	var fbVT string
	for _, v := range vtcons {
		name, err := os.ReadFile(filepath.Join(v, "name"))
		if err == nil && strings.Contains(string(name), "frame buffer") {
			fbVT = v
			break
		}
	}
	if fbVT == "" {
		return
	}
	for i := 0; i < 30; i++ {
		if b, err := os.ReadFile(filepath.Join(fbVT, "bind")); err == nil && strings.TrimSpace(string(b)) == "1" {
			break
		}
		if err := c.sleep(ctx, 100*time.Millisecond); err != nil {
			return
		}
	}
}
