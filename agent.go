package main

import (
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
)

// AgentLabel is the launchd label of the user agent.
const AgentLabel = "io.github.go-macos.tartrunner"

// WriteAgent writes ~/Library/LaunchAgents/<label>.plist and returns its path.
// The agent runs as the user (no root) and holds no secret: the token stays in
// the token file, named here by path only.
func WriteAgent(home, exe string, uid int, org, group, image string, slots int, tokenFile string) (string, error) {
	if !filepath.IsAbs(exe) || !filepath.IsAbs(tokenFile) {
		return "", fmt.Errorf("the executable and the token file must be absolute paths")
	}
	args := []string{exe, "run", "--org", org, "--group", group, "--image", image,
		"--slots", fmt.Sprint(slots), "--token-file", tokenFile}
	var sb strings.Builder
	sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>` + AgentLabel + `</string>
<key>ProgramArguments</key><array>
`)
	for _, a := range args {
		sb.WriteString("<string>" + html.EscapeString(a) + "</string>\n")
	}
	logPath := filepath.Join(home, "Library", "Logs", "tartrunner.log")
	sb.WriteString(`</array>
<key>RunAtLoad</key><true/>
<key>KeepAlive</key><true/>
<key>ThrottleInterval</key><integer>30</integer>
<key>EnvironmentVariables</key><dict><key>PATH</key><string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin</string></dict>
<key>StandardErrorPath</key><string>` + html.EscapeString(logPath) + `</string>
<key>StandardOutPath</key><string>` + html.EscapeString(logPath) + `</string>
</dict></plist>
`)
	dir := filepath.Join(home, "Library", "LaunchAgents")
	if err := mkdirs(dir, filepath.Dir(logPath)); err != nil {
		return "", err
	}
	p := filepath.Join(dir, AgentLabel+".plist")
	return p, os.WriteFile(p, []byte(sb.String()), 0o644)
}

// mkdirs creates every directory, stopping at the first failure.
func mkdirs(dirs ...string) error {
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return nil
}
