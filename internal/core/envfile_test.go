package core

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Sethu-madhav/modalbox/internal/types"
)

func TestParseEnvReaderValidSyntax(t *testing.T) {
	input := "\xef\xbb\xbf" + strings.Join([]string{
		"",
		"   # Leading comment",
		"# Another comment",
		"SIMPLE=value",
		"  SPACED_KEY =  trimmed_val  ",
		"export EXPORTED=yes",
		"export\tTAB_EXPORT=ok",
		"export=literal_export_key",
		"EMPTY=",
		"EMPTY_WITH_COMMENT=   # nothing here",
		"HASH_AT_START=# comment only",
		"INLINE_COMMENT=hello world   # trailing comment",
		"INLINE_TAB=hello\t# tab comment",
		"URL_WITH_HASH=https://example.com/page#section",
		"SINGLE='literal \\n \\t \"quotes\" # not a comment'",
		"SINGLE_TRAILING='keep # hash' # comment after single quote",
		`DOUBLE="line1\nline2\r\t\"quoted\"\\slash # kept" # comment after double quote`,
		`DOUBLE_UNKNOWN_ESC="keep \x and \$var"`,
		`MULTILINE_DOUBLE="first`,
		`second"`,
		`MULTILINE_SINGLE='alpha`,
		`beta'`,
		"OVERRIDE=first",
		"OVERRIDE=second",
		"_UNDERSCORE_123=ok",
	}, "\r\n")

	got, err := ParseEnvReader(strings.NewReader(input))
	if err != nil {
		t.Fatalf("ParseEnvReader error = %v", err)
	}

	want := map[string]string{
		"SIMPLE":             "value",
		"SPACED_KEY":         "trimmed_val",
		"EXPORTED":           "yes",
		"TAB_EXPORT":         "ok",
		"export":             "literal_export_key",
		"EMPTY":              "",
		"EMPTY_WITH_COMMENT": "",
		"HASH_AT_START":      "",
		"INLINE_COMMENT":     "hello world",
		"INLINE_TAB":         "hello",
		"URL_WITH_HASH":      "https://example.com/page#section",
		"SINGLE":             `literal \n \t "quotes" # not a comment`,
		"SINGLE_TRAILING":    "keep # hash",
		"DOUBLE":             "line1\nline2\r\t\"quoted\"\\slash # kept",
		"DOUBLE_UNKNOWN_ESC": `keep \x and \$var`,
		"MULTILINE_DOUBLE":   "first\nsecond",
		"MULTILINE_SINGLE":   "alpha\nbeta",
		"OVERRIDE":           "second",
		"_UNDERSCORE_123":    "ok",
	}

	if !reflect.DeepEqual(got, want) {
		for k, wv := range want {
			if gv, ok := got[k]; !ok || gv != wv {
				t.Errorf("key %q = %q (ok=%v), want %q", k, gv, ok, wv)
			}
		}
		for k, gv := range got {
			if _, ok := want[k]; !ok {
				t.Errorf("unexpected key %q = %q", k, gv)
			}
		}
	}
}

func TestParseEnvReaderErrors(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"missing equals", "JUST_A_TOKEN\n"},
		{"empty key", "=value\n"},
		{"starts with digit", "1BAD=value\n"},
		{"hyphen in key", "BAD-KEY=value\n"},
		{"dot in key", "BAD.KEY=value\n"},
		{"space in key", "BAD KEY=value\n"},
		{"reserved MODALBOX_AUTH_TOKEN", "MODALBOX_AUTH_TOKEN=hijack\n"},
		{"reserved MODALBOX_PORT", "MODALBOX_PORT=9999\n"},
		{"reserved MODALBOX_USER_ENV_B64", "MODALBOX_USER_ENV_B64=abc\n"},
		{"reserved export MODALBOX_SERVICES", "export MODALBOX_SERVICES=t3\n"},
		{"unterminated single quote", "A='hello\n"},
		{"unterminated double quote", "A=\"hello\n"},
		{"unterminated double quote trailing backslash", "A=\"hello\\"},
		{"trailing garbage after single quote", "A='hello' extra\n"},
		{"trailing garbage after double quote", "A=\"hello\" extra\n"},
		{"nul byte in unquoted value", "A=hel\x00lo\n"},
		{"nul byte in single quoted value", "A='hel\x00lo'\n"},
		{"nul byte in double quoted value", "A=\"hel\x00lo\"\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseEnvReader(strings.NewReader(tc.input))
			if err == nil {
				t.Fatalf("ParseEnvReader(%q) expected error, got nil", tc.input)
			}
			if !errors.Is(err, types.ErrInvalidConfig) {
				t.Fatalf("ParseEnvReader(%q) error = %v, want %v", tc.input, err, types.ErrInvalidConfig)
			}
		})
	}
}

func TestParseEnvFile(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	content := "# project secrets\nANTHROPIC_API_KEY=\"sk-ant-123\"\nexport DEBUG=true # local\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	got, err := ParseEnvFile(envPath)
	if err != nil {
		t.Fatalf("ParseEnvFile error = %v", err)
	}
	want := map[string]string{
		"ANTHROPIC_API_KEY": "sk-ant-123",
		"DEBUG":             "true",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseEnvFile = %#v, want %#v", got, want)
	}

	_, err = ParseEnvFile(filepath.Join(dir, "missing.env"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ParseEnvFile(missing) error = %v, want %v", err, os.ErrNotExist)
	}
}

func TestEncodeUserEnvScriptDeterministicAndShellSafe(t *testing.T) {
	if got := EncodeUserEnvScript(nil); got != "" {
		t.Fatalf("EncodeUserEnvScript(nil) = %q, want empty", got)
	}
	if got := EncodeUserEnvScript(map[string]string{"MODALBOX_AUTH_TOKEN": "nope", "1BAD": "nope"}); got != "" {
		t.Fatalf("EncodeUserEnvScript(only invalid/reserved) = %q, want empty", got)
	}

	vars := map[string]string{
		"Z_KEY":               "last",
		"A_KEY":               "it's 'quoted'",
		"CMD_SUB":             "$(echo PWNED) `id` $HOME ${USER}",
		"MULTILINE":           "line1\nline2\t\"end\"\\",
		"SPECIALS":            "a;b|c&d>e<f*g?h#i",
		"EMPTY_VAL":           "",
		"MODALBOX_AUTH_TOKEN": "must-be-skipped",
	}

	script1 := EncodeUserEnvScript(vars)
	script2 := EncodeUserEnvScript(vars)
	if script1 != script2 {
		t.Fatalf("EncodeUserEnvScript is not deterministic:\n%s\nvs\n%s", script1, script2)
	}
	if strings.Contains(script1, "MODALBOX_AUTH_TOKEN") {
		t.Fatalf("EncodeUserEnvScript leaked reserved MODALBOX_* key:\n%s", script1)
	}

	// Verify ascending key ordering.
	wantOrder := []string{
		"export A_KEY='it'\\''s '\\''quoted'\\'''\n",
		"export CMD_SUB='$(echo PWNED) `id` $HOME ${USER}'\n",
		"export EMPTY_VAL=''\n",
		"export MULTILINE='line1\nline2\t\"end\"\\'\n",
		"export SPECIALS='a;b|c&d>e<f*g?h#i'\n",
		"export Z_KEY='last'\n",
	}
	wantScript := strings.Join(wantOrder, "")
	if script1 != wantScript {
		t.Fatalf("EncodeUserEnvScript mismatch:\ngot:\n%s\nwant:\n%s", script1, wantScript)
	}

	// End-to-end verification in real bash + python3 (if present) that sourcing the
	// script produces the exact values without executing command substitution.
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found on PATH")
	}
	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found on PATH")
	}

	envFile := filepath.Join(t.TempDir(), ".modalbox_env")
	if err := os.WriteFile(envFile, []byte(script1), 0o600); err != nil {
		t.Fatalf("write env file: %v", err)
	}

	cmd := exec.Command(bashBin, "-c", `. "$1" && "$2" -c 'import json, os; keys = ["A_KEY","CMD_SUB","EMPTY_VAL","MULTILINE","SPECIALS","Z_KEY"]; print(json.dumps({k: os.environ.get(k) for k in keys}))'`, "_", envFile, pyBin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bash sourcing failed: %v\n%s", err, string(out))
	}

	var parsed map[string]string
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal bash env output %q: %v", string(out), err)
	}
	for _, k := range []string{"A_KEY", "CMD_SUB", "EMPTY_VAL", "MULTILINE", "SPECIALS", "Z_KEY"} {
		if parsed[k] != vars[k] {
			t.Errorf("bash sourced %s = %q, want %q", k, parsed[k], vars[k])
		}
	}
}
