//go:build !linux

package terminal

// scopePrelude 只在 Linux 的 systemd 服务里有内容，见 scope_linux.go。
func scopePrelude() string { return "" }
