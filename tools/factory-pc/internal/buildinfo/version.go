package buildinfo

import "strings"

// 以下变量由 build.sh 在编译期通过 -ldflags "-X ..." 注入。
var (
	Version   = "dev"
	Commit    = ""
	BuildTime = ""
)

// Display 返回面向界面的简短版本标识（如 "v3.0.4" 或 "dev"）。
func Display() string {
	v := strings.TrimSpace(Version)
	if v == "" || v == "dev" {
		return "dev"
	}
	if strings.HasPrefix(v, "v") || strings.HasPrefix(v, "V") {
		return v
	}
	return "v" + v
}

// Full 返回带 commit 与构建时间的完整版本字符串，供日志与 -version 使用。
func Full() string {
	d := Display()
	var meta []string
	if c := strings.TrimSpace(Commit); c != "" {
		meta = append(meta, c)
	}
	if t := strings.TrimSpace(BuildTime); t != "" {
		meta = append(meta, t)
	}
	if len(meta) == 0 {
		return d
	}
	return d + " (" + strings.Join(meta, ", ") + ")"
}
