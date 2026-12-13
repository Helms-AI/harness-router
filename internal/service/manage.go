package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"github.com/Helms-AI/harness-router/internal/config"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const Label = "dev.harness-router"

type serviceFile struct{ path, content string }

func xmlText(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
func unitQuote(s string) string { return strconv.Quote(strings.ReplaceAll(s, "%", "%%")) }
func launchAgent(home, exe string, port bool) string {
	sockets := ""
	activation := ""
	if port {
		sockets = `<key>Sockets</key><dict><key>Listeners</key><dict><key>SockNodeName</key><string>127.0.0.1</string><key>SockFamily</key><string>IPv4</string><key>SockServiceName</key><string>80</string><key>SockType</key><string>stream</string></dict></dict>
<key>inetdCompatibility</key><dict><key>Wait</key><true/></dict>`
		activation = `<key>HARNESS_ROUTER_LAUNCHD_SOCKET</key><string>1</string>`
	} else {
		sockets = `<key>RunAtLoad</key><true/>
<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>`
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>
<key>ProgramArguments</key><array><string>%s</string><string>serve</string></array>
<key>EnvironmentVariables</key><dict><key>HARNESS_ROUTER_HOME</key><string>%s</string>%s</dict>
%s
<key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`, Label, xmlText(exe), xmlText(home), activation, sockets, xmlText(filepath.Join(home, "daemon.log")))
}
func linuxUnits(home, exe string, port bool) (string, string) {
	service := fmt.Sprintf("[Unit]\nDescription=Harness Router local gateway\n[Service]\nType=simple\nExecStart=%s serve\nEnvironment=%s\nRestart=on-failure\nRestartSec=2\nUMask=0077\n[Install]\nWantedBy=default.target\n", unitQuote(exe), unitQuote("HARNESS_ROUTER_HOME="+home))
	if !port {
		return service, ""
	}
	return service, "[Unit]\nDescription=Harness Router loopback socket\n[Socket]\nListenStream=127.0.0.1:80\nService=harness-router.service\n[Install]\nWantedBy=sockets.target\n"
}
func windowsTask(home, exe, username string, port bool) string {
	args := "serve"
	if port {
		args += " --port-80"
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<Task version="1.4" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo><Description>Harness Router local gateway</Description></RegistrationInfo>
  <Triggers><LogonTrigger><Enabled>true</Enabled><UserId>%[1]s</UserId></LogonTrigger></Triggers>
  <Principals><Principal id="Owner"><UserId>%[1]s</UserId><LogonType>InteractiveToken</LogonType><RunLevel>LeastPrivilege</RunLevel></Principal></Principals>
  <Settings><MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy><DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries><StopIfGoingOnBatteries>false</StopIfGoingOnBatteries><ExecutionTimeLimit>PT0S</ExecutionTimeLimit></Settings>
  <Actions Context="Owner"><Exec><Command>%s</Command><Arguments>%s</Arguments><WorkingDirectory>%s</WorkingDirectory></Exec></Actions>
</Task>
`, xmlText(username), xmlText(exe), args, xmlText(home))
}
func filesFor(platform, profile, home, exe, username string, port bool) []serviceFile {
	switch platform {
	case "darwin":
		return []serviceFile{{filepath.Join(profile, "Library", "LaunchAgents", Label+".plist"), launchAgent(home, exe, port)}}
	case "linux":
		d := os.Getenv("XDG_CONFIG_HOME")
		if d == "" {
			d = filepath.Join(profile, ".config")
		}
		s, k := linuxUnits(home, exe, port)
		result := []serviceFile{{filepath.Join(d, "systemd/user/harness-router.service"), s}}
		if k != "" {
			result = append(result, serviceFile{filepath.Join(d, "systemd/user/harness-router.socket"), k})
		}
		return result
	case "windows":
		return []serviceFile{{filepath.Join(home, "task.xml"), windowsTask(home, exe, username, port)}}
	}
	return nil
}
func osCommand(ctx context.Context, args ...string) (string, error) {
	out, e := exec.CommandContext(ctx, args[0], args[1:]...).CombinedOutput()
	if e != nil {
		return string(out), fmt.Errorf("%s: %w: %s", strings.Join(args, " "), e, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
func Manage(ctx context.Context, action, home, exe string, port, dry bool) (string, error) {
	if action != "install" && action != "uninstall" && action != "status" {
		return "", errors.New("service expects install, uninstall or status")
	}
	profile, e := os.UserHomeDir()
	if e != nil {
		return "", e
	}
	u, e := user.Current()
	if e != nil {
		return "", e
	}
	files := filesFor(runtime.GOOS, profile, home, exe, u.Username, port)
	if len(files) == 0 {
		return "", errors.New("unsupported service manager")
	}
	var summary strings.Builder
	if dry {
		for _, f := range files {
			fmt.Fprintf(&summary, "%s\n%s\n", f.path, f.content)
		}
		return summary.String(), nil
	}
	if action == "status" {
		switch runtime.GOOS {
		case "darwin":
			return osCommand(ctx, "launchctl", "print", "gui/"+u.Uid+"/"+Label)
		case "linux":
			return osCommand(ctx, "systemctl", "--user", "status", "harness-router.service", "--no-pager")
		case "windows":
			return osCommand(ctx, "schtasks", "/Query", "/TN", Label, "/FO", "LIST")
		}
	}
	domain := "gui/" + u.Uid
	removeRegistration := func(strict bool) error {
		var e error
		switch runtime.GOOS {
		case "darwin":
			_, e = osCommand(ctx, "launchctl", "bootout", domain+"/"+Label)
		case "linux":
			for _, target := range []string{"harness-router.socket", "harness-router.service"} {
				p := filepath.Join(filepath.Dir(files[0].path), target)
				if _, stat := os.Stat(p); stat == nil {
					if _, err := osCommand(ctx, "systemctl", "--user", "disable", "--now", target); err != nil {
						e = errors.Join(e, err)
					}
				}
			}
		case "windows":
			_, e = osCommand(ctx, "schtasks", "/Delete", "/TN", Label, "/F")
		}
		if strict {
			return e
		}
		return nil
	}
	if action == "uninstall" {
		if e = removeRegistration(true); e != nil {
			return "", e
		}
		for _, f := range filesFor(runtime.GOOS, profile, home, exe, u.Username, true) {
			if e := os.Remove(f.path); e != nil && !os.IsNotExist(e) {
				return "", e
			}
		}
		if runtime.GOOS == "linux" {
			_, e = osCommand(ctx, "systemctl", "--user", "daemon-reload")
		}
		return "OS auto-start removed", e
	}
	_ = removeRegistration(false)
	for _, f := range files {
		if e = os.MkdirAll(filepath.Dir(f.path), 0700); e != nil {
			return "", e
		}
		if e = config.Atomic(f.path, []byte(f.content), 0600); e != nil {
			return "", e
		}
		fmt.Fprintln(&summary, f.path)
	}
	switch runtime.GOOS {
	case "darwin":
		_, e = osCommand(ctx, "launchctl", "bootstrap", domain, files[0].path)
	case "linux":
		if _, e = osCommand(ctx, "systemctl", "--user", "daemon-reload"); e == nil {
			target := "harness-router.service"
			if port {
				target = "harness-router.socket"
			}
			_, e = osCommand(ctx, "systemctl", "--user", "enable", "--now", target)
		}
	case "windows":
		_, e = osCommand(ctx, "schtasks", "/Create", "/TN", Label, "/XML", files[0].path, "/F")
	}
	if e != nil && port && runtime.GOOS != "windows" {
		original := e
		fallback, err := Manage(ctx, "install", home, exe, false, false)
		if err != nil {
			return summary.String(), errors.Join(original, err)
		}
		return fallback + "Port 80 socket activation unavailable; installed ordinary loopback service.\n" + original.Error(), nil
	}
	return summary.String(), e
}
