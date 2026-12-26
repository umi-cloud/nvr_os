package factoryctl

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LEDController 统一封装 sysfs LED 状态切换，切态前强制先写 trigger=none 防残留闪烁。
type LEDController struct {
	SysfsDir string
}

// Set 将 LED 切换至目标状态（off / busy / finish_wait / aging / pass / fail）。
func (l LEDController) Set(state string) error {
	dir := strings.TrimSpace(l.SysfsDir)
	if dir == "" {
		return nil
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil
	}

	writeSys := func(name, val string) error {
		return os.WriteFile(filepath.Join(dir, name), []byte(val+"\n"), 0o644)
	}

	// 每次切态前无条件先清空 trigger=none，彻底根除 heartbeat/timer 残留
	_ = writeSys("trigger", "none")

	switch strings.ToLower(strings.TrimSpace(state)) {
	case "off":
		return writeSys("brightness", "0")
	case "busy":
		if err := writeSys("trigger", "timer"); err != nil {
			return err
		}
		_ = writeSys("delay_on", "100")
		_ = writeSys("delay_off", "100")
		return nil
	case "finish_wait":
		if err := writeSys("trigger", "timer"); err != nil {
			return err
		}
		_ = writeSys("delay_on", "500")
		_ = writeSys("delay_off", "500")
		return nil
	case "aging":
		return writeSys("trigger", "heartbeat")
	case "pass":
		if err := writeSys("trigger", "default-on"); err != nil {
			// 部分内核未编译 ledtrig-default-on 时回退直接点亮 brightness
			maxVal := "1"
			if b, rerr := os.ReadFile(filepath.Join(dir, "max_brightness")); rerr == nil {
				if s := strings.TrimSpace(string(b)); s != "" {
					maxVal = s
				}
			}
			return writeSys("brightness", maxVal)
		}
		return nil
	case "fail":
		if err := writeSys("trigger", "timer"); err != nil {
			return err
		}
		_ = writeSys("delay_on", "1000")
		_ = writeSys("delay_off", "1000")
		return nil
	default:
		return fmt.Errorf("unknown led state: %q", state)
	}
}
