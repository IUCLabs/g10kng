package config

import "regexp"

var nonWord = regexp.MustCompile(`\W`)

// SanitizeEnvName replaces every non-word character with "_", as r10k's
// correct_and_warn branch handling does (benvin/foo-bar -> benvin_foo_bar).
func SanitizeEnvName(name string) string {
	return nonWord.ReplaceAllString(name, "_")
}

// EnvName maps a branch of this source to its environment directory name.
func (s Source) EnvName(branch string) string {
	if s.Prefix != "" {
		branch = s.Prefix + "_" + branch
	}
	return SanitizeEnvName(branch)
}
