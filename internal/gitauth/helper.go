package gitauth

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
)

// runHelper speaks git's credential-helper protocol: "get" with the request
// on stdin, username= and password= lines back on stdout. Its stderr is
// discarded since a helper may echo secrets there.
func runHelper(ctx context.Context, argv []string, u *url.URL) (string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, helperTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], append(append([]string(nil), argv[1:]...), "get")...)
	cmd.Stdin = strings.NewReader(fmt.Sprintf("protocol=%s\nhost=%s\npath=%s\n\n", u.Scheme, u.Host, strings.TrimPrefix(u.Path, "/")))
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", "", fmt.Errorf("credential helper %s: %w", argv[0], err)
	}
	var user, pass string
	sc := bufio.NewScanner(&stdout)
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), "=")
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
