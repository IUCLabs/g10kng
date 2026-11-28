package gitauth

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

var (
	helperTimeout = 30 * time.Second
	// helperWaitDelay bounds how long a helper's leftover children may hold
	// its stdout after it exits or is killed.
	helperWaitDelay = 10 * time.Second
)

// runHelper speaks git's credential-helper protocol: "get" with the request
// on stdin, username= and password= lines back on stdout. Its stderr is
// discarded since a helper may echo secrets there.
func runHelper(ctx context.Context, argv []string, u *url.URL) (string, string, error) {
	path := strings.TrimPrefix(u.Path, "/")
	if strings.ContainsAny(u.Host, "\n\r\x00") || strings.ContainsAny(path, "\n\r\x00") {
		return "", "", fmt.Errorf("credential helper %s: remote host or path contains a newline or NUL", argv[0])
	}
	ctx, cancel := context.WithTimeout(ctx, helperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], append(append([]string(nil), argv[1:]...), "get")...)
	cmd.Stdin = strings.NewReader(fmt.Sprintf("protocol=%s\nhost=%s\npath=%s\n\n", u.Scheme, u.Host, path))
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = helperWaitDelay
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", "", fmt.Errorf("credential helper %s: %w: %w", argv[0], ctx.Err(), err)
		}
		return "", "", fmt.Errorf("credential helper %s: %w", argv[0], err)
	}
	var user, pass string
	sc := bufio.NewScanner(&stdout)
	for sc.Scan() {
		k, v, _ := strings.Cut(strings.TrimSuffix(sc.Text(), "\r"), "=")
		switch k {
		case "username":
			user = v
		case "password":
			pass = v
		}
	}
	if err := sc.Err(); err != nil {
		return "", "", fmt.Errorf("credential helper %s: read output: %w", argv[0], err)
	}
	if pass == "" {
		return "", "", fmt.Errorf("credential helper %s: no password returned", argv[0])
	}
	return user, pass, nil
}
