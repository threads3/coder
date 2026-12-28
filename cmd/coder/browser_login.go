package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/threads3/coder/internal/browserauth"
	"github.com/threads3/coder/internal/workspace"
)

func authorizeBrowserCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("coder authorize-browser", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", "127.0.0.1:7788", "local service address")
	remember := fs.Bool("remember", false, "allow this browser to reconnect for 30 days")
	file := fs.String("token-file", "", "custom operator token file used by the running service")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if fs.NArg() != 1 {
		return commandError(ctx, stderr, errors.New("usage: coder authorize-browser [--addr host:port] [--remember] <request from your browser>"))
	}
	if *file == "" {
		state, err := workspace.StateDir()
		if err != nil {
			return commandError(ctx, stderr, err)
		}
		*file = filepath.Join(state, "threads3", "sessions", "service", "operator-token")
	}
	info, err := os.Lstat(*file)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 4096 {
		return commandError(ctx, stderr, errors.New("cannot read a private operator credential here; check the service state or --token-file"))
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		return commandError(ctx, stderr, err)
	}
	if err := browserauth.Approve(ctx, *addr, strings.TrimSpace(string(raw)), fs.Arg(0), *remember); err != nil {
		return commandError(ctx, stderr, err)
	}
	fmt.Fprintln(stdout, "Approval sent. Check the connection in your browser.")
	return 0
}

// Auto only opts into a system dialog for an interactive local terminal.
// Daemons, the desktop child, SSH and CI keep out-of-band CLI approval.
// A local GUI launcher can request native confirmation explicitly.
func localInteractiveDesktop(stdout io.Writer) bool {
	if os.Getenv("CI") != "" || os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" {
		return false
	}
	f, ok := stdout.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 || os.Getenv("TERM") == "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	switch runtime.GOOS {
	case "darwin":
		_, err := exec.LookPath("/usr/bin/osascript")
		return err == nil
	case "linux":
		_, err := exec.LookPath("/usr/bin/zenity")
		return err == nil && (os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "")
	default:
		return false
	}
}

// Never pass a key, token, URL, untrusted browser description or shell code
// to the system prompt. Native confirmation always defaults to Cancel.
func confirmBrowser(ctx context.Context, a browserauth.Approval) bool {
	if len(a.Code) != 6 {
		return false
	}
	code := a.Code[:3] + " " + a.Code[3:]
	scope := "Only this tab, up to 8 hours."
	if a.Remember {
		scope = "Trust this browser for 30 days."
	}
	msg := fmt.Sprintf("Allow %s to manage Coder tasks on this computer?\n\nMatch the number in your browser: %s\n%s\n\nCancel if you did not request this connection.", a.Browser, code, scope)
	cancel, allow := "Cancel", "Allow connection"
	if a.Chinese {
		cancel, allow = "取消", "允许连接"
		scope = "仅此标签页有效，最长 8 小时。"
		if a.Remember {
			scope = "信任此浏览器 30 天。"
		}
		msg = fmt.Sprintf("允许 %s 连接本机 Coder 并管理任务吗？\n\n请核对网页上的数字　%s\n%s\n\n如果你没有发起连接，请取消。", a.Browser, code, scope)
	}
	return systemBrowserPrompt(ctx, msg, cancel, allow)
}

func systemBrowserPrompt(ctx context.Context, message, cancel, allow string) bool {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "/usr/bin/osascript", "-", message, cancel, allow)
		cmd.Stdin = strings.NewReader(`on run argv
    set dismiss to item 2 of argv
    set permit to item 3 of argv
    set resultBox to display dialog (item 1 of argv) with title "Coder" buttons {dismiss, permit} default button 1 cancel button 1 giving up after 110
    if (gave up of resultBox) then return "timeout"
    if (button returned of resultBox) is permit then return "approved"
end run`)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		answer, err := cmd.Output()
		return err == nil && strings.TrimSpace(string(answer)) == "approved"
	case "linux":
		cmd = exec.CommandContext(ctx, "/usr/bin/zenity", "--question", "--no-markup", "--default-cancel", "--timeout=110", "--title=Coder", "--text="+message, "--ok-label="+allow, "--cancel-label="+cancel)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		for _, name := range []string{"HOME", "LANG", "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"} {
			if value := os.Getenv(name); value != "" {
				cmd.Env = append(cmd.Env, name+"="+value)
			}
		}
		return cmd.Run() == nil
	default:
		return false
	}
}
