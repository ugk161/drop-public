// 启动投递.exe：双击启动投递服务，结果用弹窗显示。
// 可选参数：start（默认）/ stop / status
// 设置环境变量 DROP_NO_DIALOG=1 时不弹窗，直接把结果打到标准输出（便于脚本/测试）。
package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var (
	user32        = syscall.NewLazyDLL("user32.dll")
	msgBox        = user32.NewProc("MessageBoxW")
	msgBoxTimeout = user32.NewProc("MessageBoxTimeoutW")
)

func messageBox(title, text string, flags uintptr, timeoutMs uintptr) {
	t, _ := syscall.UTF16PtrFromString(title)
	m, _ := syscall.UTF16PtrFromString(text)
	// 优先用带超时的版本（到点自动关）；系统没有这个导出就退回普通弹窗
	if err := msgBoxTimeout.Find(); err == nil {
		msgBoxTimeout.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), flags, 0, timeoutMs)
		return
	}
	msgBox.Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), flags)
}

// findRoot 找到 pc-drop-ctl.ps1 所在目录：先看 exe 同目录，再看上一级
func findRoot() string {
	exe, err := os.Executable()
	if err != nil {
		return "."
	}
	dir := filepath.Dir(exe)
	if _, err := os.Stat(filepath.Join(dir, "pc-drop-ctl.ps1")); err == nil {
		return dir
	}
	parent := filepath.Dir(dir)
	if _, err := os.Stat(filepath.Join(parent, "pc-drop-ctl.ps1")); err == nil {
		return parent
	}
	return dir
}

func main() {
	action := "start"
	if len(os.Args) > 1 {
		switch strings.ToLower(os.Args[1]) {
		case "start", "stop", "status":
			action = strings.ToLower(os.Args[1])
		}
	}

	root := findRoot()
	script := filepath.Join(root, "pc-drop-ctl.ps1")
	if _, err := os.Stat(script); err != nil {
		fail("找不到 pc-drop-ctl.ps1：\n" + script)
		return
	}

	// 显式设 UTF-8，避免 Windows PowerShell 把中文按 GBK 写进管道
	ps := fmt.Sprintf(
		"$OutputEncoding=[Console]::OutputEncoding=New-Object Text.UTF8Encoding $false; & '%s' %s; $c=$LASTEXITCODE; if($null -eq $c){$c=0}; exit $c",
		strings.ReplaceAll(script, "'", "''"), action,
	)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-ExecutionPolicy", "Bypass", "-Command", ps)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}

	// 用临时文件接输出而不是管道：启动后的 lansend/node 会继承句柄，
	// 管道要等所有持有者关闭才 EOF，会导致这个 exe 一直挂着不返回。
	outF, err := os.CreateTemp("", "drop-ctl-out-*.log")
	if err != nil {
		fail("创建临时文件失败：" + err.Error())
		return
	}
	defer os.Remove(outF.Name())
	errF, err := os.CreateTemp("", "drop-ctl-err-*.log")
	if err != nil {
		outF.Close()
		fail("创建临时文件失败：" + err.Error())
		return
	}
	defer os.Remove(errF.Name())

	cmd.Stdout = outF
	cmd.Stderr = errF
	runErr := cmd.Run()
	outF.Close()
	errF.Close()

	outBytes, _ := os.ReadFile(outF.Name())
	errBytes, _ := os.ReadFile(errF.Name())
	text := strings.TrimSpace(strings.ReplaceAll(string(outBytes), "\r\n", "\n"))
	if e := strings.TrimSpace(string(errBytes)); e != "" {
		if text != "" {
			text += "\n"
		}
		text += strings.ReplaceAll(e, "\r\n", "\n")
	}

	code := 0
	if runErr != nil {
		if ee, ok := runErr.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			if text == "" {
				text = runErr.Error()
			}
			code = 1
		}
	}
	if text == "" {
		if code == 0 {
			text = "完成"
		} else {
			text = fmt.Sprintf("失败（退出码 %d）", code)
		}
	}

	title := "Drop 投递服务"
	if action == "stop" {
		title = "Drop 投递服务 - 停止"
	} else if action == "status" {
		title = "Drop 投递服务 - 状态"
	}
	if os.Getenv("DROP_NO_DIALOG") == "1" {
		fmt.Println(text)
		os.Exit(code)
	}
	flags := uintptr(0x40) // MB_ICONINFORMATION
	timeout := uintptr(5000)
	if code != 0 {
		flags = 0x30 // MB_ICONWARNING
		timeout = 10000
	}
	messageBox(title, text, flags, timeout)
}

func fail(msg string) {
	if os.Getenv("DROP_NO_DIALOG") == "1" {
		fmt.Fprintln(os.Stderr, msg)
		os.Exit(1)
	}
	messageBox("Drop 投递服务", msg, 0x10, 10000) // MB_ICONERROR
	os.Exit(1)
}
