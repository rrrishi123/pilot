package main

import (
	"os"
	"path/filepath"
	"testing"
)

func writeKeyFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "api-keys.env")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func clearAnthropicEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_KEY_A", "ANTHROPIC_KEY_B", "PILOT_ANTHROPIC_KEY_ENV", "MY_CUSTOM_KEY"} {
		t.Setenv(k, "")
	}
}

func TestResolveAnthropicKey(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		keyEnv  string
		file    string
		wantKey string
		wantSrc string
	}{
		{
			name:    "env ANTHROPIC_API_KEY wins over files",
			env:     map[string]string{"ANTHROPIC_API_KEY": "sk-test-env", "ANTHROPIC_KEY_A": "sk-test-A"},
			file:    "ANTHROPIC_KEY_A=sk-test-A\n",
			wantKey: "sk-test-env",
			wantSrc: "ANTHROPIC_API_KEY",
		},
		{
			name:    "-key-env name read from file",
			keyEnv:  "MY_CUSTOM_KEY",
			file:    "export MY_CUSTOM_KEY=\"sk-test-custom\"\n# comment\n",
			wantKey: "sk-test-custom",
			wantSrc: "MY_CUSTOM_KEY (api-keys.env)",
		},
		{
			name:    "-key-env name read from env",
			env:     map[string]string{"MY_CUSTOM_KEY": "sk-test-envcustom"},
			keyEnv:  "MY_CUSTOM_KEY",
			wantKey: "sk-test-envcustom",
			wantSrc: "MY_CUSTOM_KEY",
		},
		{
			name:    "PILOT_ANTHROPIC_KEY_ENV indirection",
			env:     map[string]string{"PILOT_ANTHROPIC_KEY_ENV": "MY_CUSTOM_KEY"},
			file:    "MY_CUSTOM_KEY=sk-test-indirect\n",
			wantKey: "sk-test-indirect",
			wantSrc: "MY_CUSTOM_KEY (api-keys.env)",
		},
		{
			name:    "default falls back to ANTHROPIC_KEY_A",
			file:    "ANTHROPIC_KEY_A=sk-test-A\nANTHROPIC_KEY_B=sk-test-B\n",
			wantKey: "sk-test-A",
			wantSrc: "ANTHROPIC_KEY_A (api-keys.env)",
		},
		{
			name:    "default falls back to ANTHROPIC_KEY_B when A is absent",
			file:    "ANTHROPIC_KEY_B=sk-test-B\n",
			wantKey: "sk-test-B",
			wantSrc: "ANTHROPIC_KEY_B (api-keys.env)",
		},
		{
			name:    "empty result when nothing is set",
			file:    "OTHER=sk-test-other\n",
			wantKey: "",
			wantSrc: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearAnthropicEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			var files []string
			if tc.file != "" {
				files = []string{writeKeyFile(t, tc.file)}
			}
			key, src := resolveAnthropicKey(tc.keyEnv, files)
			if key != tc.wantKey || src != tc.wantSrc {
				t.Fatalf("got (%q, %q), want (%q, %q)", key, src, tc.wantKey, tc.wantSrc)
			}
		})
	}
}

func TestResolveAnthropicKeyDoesNotExportToEnv(t *testing.T) {
	clearAnthropicEnv(t)
	files := []string{writeKeyFile(t, "ANTHROPIC_KEY_A=sk-test-A\n")}
	if key, _ := resolveAnthropicKey("", files); key != "sk-test-A" {
		t.Fatalf("expected sk-test-A, got %q", key)
	}
	if v := os.Getenv("ANTHROPIC_KEY_A"); v != "" {
		t.Fatalf("key leaked into process env: %q", v)
	}
}
