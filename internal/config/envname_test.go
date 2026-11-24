package config

import "testing"

func TestSanitizeEnvName(t *testing.T) {
	tests := []struct{ in, want string }{
		{"production", "production"},
		{"benvin/foo-bar", "benvin_foo_bar"},
		{"feature.x+y", "feature_x_y"},
		{"under_score_ok", "under_score_ok"},
		{"MiXeD123", "MiXeD123"},
		{"a//b", "a__b"},
		{"émoji", "_moji"},
	}
	for _, tt := range tests {
		if got := SanitizeEnvName(tt.in); got != tt.want {
			t.Errorf("SanitizeEnvName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestSourceEnvName(t *testing.T) {
	tests := []struct {
		name   string
		prefix string
		branch string
		want   string
	}{
		{"no prefix", "", "benvin/foo-bar", "benvin_foo_bar"},
		{"prefix", "unkin", "main", "unkin_main"},
		{"prefix sanitised too", "team-a", "fix/x", "team_a_fix_x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := (Source{Prefix: tt.prefix}).EnvName(tt.branch); got != tt.want {
				t.Errorf("EnvName(%q) = %q, want %q", tt.branch, got, tt.want)
			}
		})
	}
}
