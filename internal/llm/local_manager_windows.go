//go:build windows

package llm

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
)

func configureDetachedLlamaCmd(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: 0x08000000, // CREATE_NO_WINDOW
	}
}

func killExternalLlamaOnPort(port int) error {
	if port <= 0 {
		return nil
	}
	psScript := fmt.Sprintf(
		`Get-NetTCPConnection -LocalPort %d -State Listen -ErrorAction SilentlyContinue | ForEach-Object { $p = Get-Process -Id $_.OwningProcess -ErrorAction SilentlyContinue; if ($p -and $p.ProcessName -eq 'llama-server') { Stop-Process -Id $p.Id -Force -ErrorAction SilentlyContinue } }`,
		port,
	)
	cmd := exec.Command("powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", psScript)
	configureDetachedLlamaCmd(cmd)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	// Фолбэк через netstat + tasklist, если командлет NetTCPConnection недоступен.
	nsCmd := exec.Command("netstat", "-ano", "-p", "tcp")
	configureDetachedLlamaCmd(nsCmd)
	nsOut, nsErr := nsCmd.Output()
	if nsErr != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	suffix := ":" + strconv.Itoa(port)
	seen := make(map[string]bool)
	for _, line := range strings.Split(string(nsOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || !strings.EqualFold(fields[3], "LISTENING") {
			continue
		}
		if !strings.HasSuffix(fields[1], suffix) {
			continue
		}
		pid := fields[4]
		if pid == "" || pid == "0" || seen[pid] {
			continue
		}
		seen[pid] = true
		tlCmd := exec.Command("tasklist", "/FI", "PID eq "+pid, "/FO", "CSV", "/NH")
		configureDetachedLlamaCmd(tlCmd)
		if tlOut, tlErr := tlCmd.Output(); tlErr == nil && strings.Contains(strings.ToLower(string(tlOut)), "llama-server.exe") {
			tkCmd := exec.Command("taskkill", "/PID", pid, "/T", "/F")
			configureDetachedLlamaCmd(tkCmd)
			_ = tkCmd.Run()
		}
	}
	return nil
}
