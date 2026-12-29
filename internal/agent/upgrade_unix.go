//go:build !windows

package agent

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// replaceExecutable backs up the running binary and atomically swaps in the new
// one. On Unix an executable can be renamed over while it is running: the old
// inode stays mapped until the process image is replaced.
func replaceExecutable(exePath, newPath string) (string, error) {
	ext := filepath.Ext(exePath)
	bak := filepath.Join(filepath.Dir(exePath),
		fmt.Sprintf("opsmini.bak.%s%s", time.Now().Format("20060102-150405"), ext))
	if err := copyFile(exePath, bak); err != nil {
		return "", fmt.Errorf("备份当前二进制失败：%w", err)
	}
	if err := os.Chmod(newPath, 0755); err != nil {
		return "", fmt.Errorf("设置新二进制权限失败：%w", err)
	}
	if err := os.Rename(newPath, exePath); err != nil {
		return "", fmt.Errorf("替换二进制失败：%w", err)
	}
	pruneBackups(exePath)
	log.Printf("upgrade: 已备份旧二进制到 %s", bak)
	return bak, nil
}

// restoreExecutable puts the backup back in place for a watchdog rollback.
func restoreExecutable(exePath, backupPath string) error {
	tmp := exePath + ".rollback"
	_ = os.Remove(tmp)
	if err := copyFile(backupPath, tmp); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0755); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, exePath)
}

// restartSelf replaces this process image with the freshly installed binary.
// The PID and the systemd unit stay untouched, so no init-system cooperation
// (and no root shell) is needed. It never returns on success.
func restartSelf() error {
	exe, err := executablePath()
	if err != nil {
		return err
	}
	log.Printf("upgrade: exec %s %v", exe, os.Args)
	return syscall.Exec(exe, os.Args, os.Environ())
}
