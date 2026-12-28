//go:build windows

package updater

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	updateReadyEnv    = "EASYPROXIES_UPDATE_READY_FILE"
	updateReadySuffix = ".update-ready"
)

func cleanupSuccessfulBackup(logger *log.Logger) {
	marker := strings.TrimSpace(os.Getenv(updateReadyEnv))
	if marker == "" {
		return
	}
	defer os.Unsetenv(updateReadyEnv)

	executable, err := resolvedExecutable()
	if err != nil {
		logger.Printf("update: cannot resolve readiness marker: %v", err)
		return
	}
	expected := filepath.Clean(executable + updateReadySuffix)
	if !strings.EqualFold(filepath.Clean(marker), expected) {
		logger.Printf("update: ignored unexpected readiness marker %s", marker)
		return
	}
	f, err := os.OpenFile(expected, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		logger.Printf("update: cannot create readiness marker: %v", err)
		return
	}
	if _, err := f.WriteString("ready\n"); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(expected)
		logger.Printf("update: cannot persist readiness marker: %v", err)
	}
}

func TryRollbackFailedStartup() (bool, error) {
	// The PowerShell update helper owns rollback on Windows while the executable is locked.
	return false, nil
}

func preflightApply(executable string) error {
	info, err := os.Stat(executable)
	if err != nil {
		return fmt.Errorf("inspect executable %s: %w", executable, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("executable %s is not a regular file", executable)
	}
	dir := filepath.Dir(executable)
	probe, err := os.CreateTemp(dir, ".easy-proxies-preflight-*")
	if err != nil {
		return fmt.Errorf("install directory %s is not writable: %w", dir, err)
	}
	probePath := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probePath)
	return nil
}

func (u *Updater) replaceProcess(newBinaryPath, tag, expectedHash string) error {
	executable, err := resolvedExecutable()
	if err != nil {
		return err
	}
	if err := preflightApply(executable); err != nil {
		return fmt.Errorf("preflight check failed: %w", err)
	}
	// Anti-TOCTOU: re-hash the staged binary right before handing it off.
	if err := verifyFileDigest(newBinaryPath, expectedHash); err != nil {
		return fmt.Errorf("verify downloaded binary: %w", err)
	}
	powershell, err := exec.LookPath("powershell.exe")
	if err != nil {
		return fmt.Errorf("find powershell.exe: %w", err)
	}
	workingDirectory, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	script, err := os.CreateTemp(filepath.Dir(newBinaryPath), ".easy-proxies-update-*.ps1")
	if err != nil {
		return fmt.Errorf("create update helper: %w", err)
	}
	scriptPath := script.Name()
	content := "\ufeff" + windowsUpdateScript(executable, newBinaryPath, scriptPath, workingDirectory, os.Args[1:], os.Getpid())
	if _, err := script.WriteString(content); err != nil {
		_ = script.Close()
		_ = os.Remove(scriptPath)
		return fmt.Errorf("write update helper: %w", err)
	}
	if err := script.Close(); err != nil {
		_ = os.Remove(scriptPath)
		return fmt.Errorf("close update helper: %w", err)
	}

	if u.hooks.BeforeExec != nil {
		if err := u.hooks.BeforeExec(tag); err != nil {
			_ = os.Remove(scriptPath)
			return fmt.Errorf("prepare restart: %w", err)
		}
	}

	process, err := os.StartProcess(powershell, []string{
		powershell,
		"-NoProfile",
		"-NonInteractive",
		"-ExecutionPolicy", "Bypass",
		"-File", scriptPath,
	}, &os.ProcAttr{
		Dir:   workingDirectory,
		Env:   os.Environ(),
		Files: []*os.File{os.Stdin, os.Stdout, os.Stderr},
	})
	if err != nil {
		_ = os.Remove(scriptPath)
		return fmt.Errorf("start update helper: %w", err)
	}
	_ = process.Release()

	u.markApplyComplete()
	u.logger.Printf("update: handed %s to Windows update helper", tag)
	os.Exit(0)
	return nil
}

func resolvedExecutable() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve executable path: %w", err)
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return "", fmt.Errorf("resolve executable symlinks: %w", err)
	}
	return executable, nil
}

func windowsUpdateScript(executable, newBinary, scriptPath, workingDirectory string, args []string, pid int) string {
	backup := executable + ".bak"
	ready := executable + updateReadySuffix
	return strings.Join([]string{
		"$ErrorActionPreference = 'Stop'",
		"$oldPath = " + psQuote(executable),
		"$newPath = " + psQuote(newBinary),
		"$backupPath = " + psQuote(backup),
		"$readyPath = " + psQuote(ready),
		"$scriptPath = " + psQuote(scriptPath),
		"$workingDirectory = " + psQuote(workingDirectory),
		"$arguments = " + psArray(args),
		"$processId = " + strconv.Itoa(pid),
		"Wait-Process -Id $processId -ErrorAction SilentlyContinue",
		"if (Test-Path -LiteralPath $backupPath) { Remove-Item -LiteralPath $backupPath -Force }",
		"if (Test-Path -LiteralPath $readyPath) { Remove-Item -LiteralPath $readyPath -Force }",
		"Move-Item -LiteralPath $oldPath -Destination $backupPath -Force",
		"$newProcess = $null",
		"try {",
		"  Move-Item -LiteralPath $newPath -Destination $oldPath -Force",
		"  $env:" + updateReadyEnv + " = $readyPath",
		"  $newProcess = Start-Process -FilePath $oldPath -ArgumentList $arguments -WorkingDirectory $workingDirectory -PassThru",
		"  $deadline = (Get-Date).AddSeconds(60)",
		"  while (-not (Test-Path -LiteralPath $readyPath)) {",
		"    Start-Sleep -Milliseconds 250",
		"    $newProcess.Refresh()",
		"    if ($newProcess.HasExited) { throw 'updated process exited before confirming health' }",
		"    if ((Get-Date) -ge $deadline) { throw 'updated process did not confirm health within 60 seconds' }",
		"  }",
		"  Remove-Item -LiteralPath $readyPath -Force",
		"  Remove-Item -LiteralPath $backupPath -Force",
		"  Remove-Item -LiteralPath $scriptPath -Force -ErrorAction SilentlyContinue",
		"} catch {",
		"  if ($null -ne $newProcess) {",
		"    $newProcess.Refresh()",
		"    if (-not $newProcess.HasExited) {",
		"      Stop-Process -Id $newProcess.Id -Force -ErrorAction SilentlyContinue",
		"      Wait-Process -Id $newProcess.Id -ErrorAction SilentlyContinue",
		"    }",
		"  }",
		"  Remove-Item Env:" + updateReadyEnv + " -ErrorAction SilentlyContinue",
		"  if (Test-Path -LiteralPath $readyPath) { Remove-Item -LiteralPath $readyPath -Force -ErrorAction SilentlyContinue }",
		"  if (Test-Path -LiteralPath $oldPath) { Remove-Item -LiteralPath $oldPath -Force }",
		"  if (Test-Path -LiteralPath $backupPath) {",
		"    Move-Item -LiteralPath $backupPath -Destination $oldPath -Force",
		"    Start-Process -FilePath $oldPath -ArgumentList $arguments -WorkingDirectory $workingDirectory",
		"  }",
		"  Remove-Item -LiteralPath $scriptPath -Force -ErrorAction SilentlyContinue",
		"  throw",
		"}",
		"",
	}, "\r\n")
}

func psQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func psArray(values []string) string {
	if len(values) == 0 {
		return "@()"
	}
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = psQuote(syscall.EscapeArg(value))
	}
	return "@(" + strings.Join(quoted, ", ") + ")"
}
