package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-macos/launchagent"
)

// AgentLabel is the launchd label of the user agent.
const AgentLabel = "io.github.go-macos.tartrunner"

// WriteAgent writes ~/Library/LaunchAgents/<label>.plist and returns its path.
// The agent runs as the user (no root) and holds no secret: the token stays in
// the token file, named here by path only. The plist itself is written by
// go-macos/launchagent; home must be the user's home directory, which is where
// that package keeps agents.
func WriteAgent(home, exe string, uid int, org, group, image string, slots int, tokenFile string) (string, error) {
	if !filepath.IsAbs(exe) || !filepath.IsAbs(tokenFile) {
		return "", fmt.Errorf("the executable and the token file must be absolute paths")
	}
	// Path fails only when $HOME is unset, which leaves want empty and so
	// fails the comparison below: one refusal, not two.
	want, _ := launchagent.Path(AgentLabel)
	if exp := filepath.Join(home, "Library", "LaunchAgents", AgentLabel+".plist"); want != exp {
		return "", fmt.Errorf("launchagent keeps agents at %s, not under %s", want, home)
	}
	logPath := filepath.Join(home, "Library", "Logs", "tartrunner.log")
	// launchd opens the log itself and does not create its directory.
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return "", err
	}
	return launchagent.Install(launchagent.Spec{
		Label:   AgentLabel,
		Program: exe,
		Args: []string{"run", "--org", org, "--group", group, "--image", image,
			"--slots", fmt.Sprint(slots), "--token-file", tokenFile},
		RunAtLoad:        true,
		KeepAlive:        true,
		ThrottleInterval: 30,
		Environment:      map[string]string{"PATH": "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"},
		StdoutPath:       logPath,
		StderrPath:       logPath,
	})
}
