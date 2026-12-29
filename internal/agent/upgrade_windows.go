//go:build windows

package agent

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// replaceExecutable works around the Windows image lock: the running .exe can
// be renamed on the same volume but not overwritten, so move it aside first,
// then copy the new binary into the now-free original path.
func replaceExecutable(exePath, newPath string) (string, error) {
	ext := filepath.Ext(exePath)
	bak := filepath.Join(filepath.Dir(exePath),
		fmt.Sprintf("opsmini.bak.%s%s", time.Now().Format("20060102-150405"), ext))
	if err := os.Rename(exePath, bak); err != nil {
		return "", fmt.Errorf("重命名当前 exe 失败（Windows 映像锁）：%w", err)
	}
	if err := copyFile(newPath, exePath); err != nil {
		_ = os.Rename(bak, exePath)
		return "", fmt.Errorf("写入新 exe 失败：%w", err)
	}
	pruneBackups(exePath)
	log.Printf("upgrade: 已备份旧二进制到 %s", bak)
	return bak, nil
}

// restoreExecutable swaps the backup back in. The currently running (new) exe
// is renamed out of the way first — Windows only permits the rename, not an
// in-place overwrite.
func restoreExecutable(exePath, backupPath string) error {
	tmp := exePath + ".broken"
	_ = os.Remove(tmp)
	if err := os.Rename(exePath, tmp); err != nil {
		return fmt.Errorf("移开当前 exe 失败：%w", err)
	}
	if err := copyFile(backupPath, exePath); err != nil {
		_ = os.Rename(tmp, exePath)
		return err
	}
	_ = os.Remove(tmp)
	return nil
}

// restartSelf lets the Service Control Manager restart the service. There is
// no exec() on Windows, and a clean exit would leave the service stopped, so we
// install a recovery action first and then terminate with a non-zero code:
// the SCM treats that as an unexpected termination and starts the service
// again with the new binary. Service runs as LocalSystem, so sc.exe is allowed.
func restartSelf() error {
	cmd := exec.Command("sc.exe", "failure", "OpsMini",
		"reset=", "86400", "actions=", "restart/5000")
	if out, err := cmd.CombinedOutput(); err != nil {
		log.Printf("upgrade: 配置服务恢复策略失败（SCM 可能仍不会重启）：%v %s", err, string(out))
	}
	log.Printf("upgrade: 退出以触发 SCM 重启（code=%d）", upgradeRestartExitCode)
	os.Exit(upgradeRestartExitCode)
	return nil
}
