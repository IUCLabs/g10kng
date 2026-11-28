package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/IUCLabs/g10kng/internal/gitauth"
	"github.com/IUCLabs/g10kng/internal/gitauth/githubtest"
)

func TestParseCredentials(t *testing.T) {
	key := githubtest.KeyFile(t)
	cfg, err := Parse([]byte(minimal + `
g10kng:
  credentials:
    - match: https://github.com/IUCLabs/
      github_app:
        app_id: 123456
        installation_id: 7890123
        private_key_file: ` + key + `
    - match: https://ghe.example.com/
      github_app: {app_id: 1, private_key_file: ` + key + `, api_url: https://ghe.example.com/api/v3}
    - match: https://git.example.com/
      credential_helper: ["/usr/bin/some-helper", "--x"]
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []gitauth.Rule{
		{Match: "https://github.com/IUCLabs/", App: &gitauth.App{AppID: 123456, InstallationID: 7890123, PrivateKeyFile: key}},
		{Match: "https://ghe.example.com/", App: &gitauth.App{AppID: 1, PrivateKeyFile: key, APIURL: "https://ghe.example.com/api/v3"}},
		{Match: "https://git.example.com/", Helper: []string{"/usr/bin/some-helper", "--x"}},
	}
	if got := cfg.GitAuthRules(); !reflect.DeepEqual(got, want) {
		t.Errorf("rules:\n got %+v\nwant %+v", got, want)
	}
}

func TestParseCredentialErrors(t *testing.T) {
	key := githubtest.KeyFile(t)
	unreadable := filepath.Join(t.TempDir(), "missing.pem")
	junk := filepath.Join(t.TempDir(), "junk.pem")
	if err := os.WriteFile(junk, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ entry, want string }{
		"empty match":    {"{credential_helper: [h]}", "credentials[0].match is required"},
		"non-http match": {"{match: git@github.com:, credential_helper: [h]}", `match "git@github.com:": parse`},
		"userinfo match": {"{match: 'https://u:p@github.com/', credential_helper: [h]}", "without credentials"},
		"http match":     {"{match: 'http://git.example.com/', credential_helper: [h]}", "must be https"},
		"dot segment":    {"{match: 'https://x/a/../b', credential_helper: [h]}", ". or .. segments"},
		"neither":        {"{match: https://x/}", "one of github_app or credential_helper is required"},
		"both":           {"{match: https://x/, credential_helper: [h], github_app: {app_id: 1, private_key_file: " + key + "}}", "mutually exclusive"},
		"empty helper":   {"{match: https://x/, credential_helper: ['']}", "credential_helper: command is empty"},
		"no app_id":      {"{match: https://x/, github_app: {private_key_file: " + key + "}}", "github_app.app_id is required"},
		"no key file":    {"{match: https://x/, github_app: {app_id: 1}}", "github_app.private_key_file is required"},
		"unreadable key": {"{match: https://x/, github_app: {app_id: 1, private_key_file: " + unreadable + "}}", "no such file"},
		"invalid key":    {"{match: https://x/, github_app: {app_id: 1, private_key_file: " + junk + "}}", "no PEM block"},
		"bad api_url":    {"{match: https://x/, github_app: {app_id: 1, private_key_file: " + key + ", api_url: ftp://x}}", "must be https"},
		"http api_url":   {"{match: https://x/, github_app: {app_id: 1, private_key_file: " + key + ", api_url: 'http://ghe.example.com/api/v3'}}", "must be https"},
		"unknown key":    {"{match: https://x/, github_app: {app_id: 1, private_key_file: " + key + ", app_key: x}}", `unknown key "app_key"`},
	} {
		_, err := Parse([]byte(minimal + "g10kng:\n  credentials:\n    - " + tc.entry + "\n"))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}

	_, err := Parse([]byte(minimal + "g10kng:\n  credentials:\n    - {match: https://x/, credential_helper: [h]}\n    - {match: 'https://X:443', credential_helper: [h]}\n"))
	if err == nil || !strings.Contains(err.Error(), "duplicate match") {
		t.Errorf("duplicate match: err = %v", err)
	}
}
