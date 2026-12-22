package config

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"omp-telegram/internal/omp"
)

func configFixture(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIDGE_TEST_ROOT", root)
	t.Setenv("BRIDGE_TEST_OMP", exe)
	t.Setenv("BRIDGE_TEST_TOKEN", "test-secret")
	t.Setenv("OMP_TELEGRAM_PROGRESS_MODE", "")
	t.Setenv("OMP_TELEGRAM_ARGS", "")
	source := `[telegram]
token = "${BRIDGE_TEST_TOKEN}"
allowed_users = [7]
allowed_chats = [-10]

[omp]
binary = "$BRIDGE_TEST_OMP"

[storage]
data_dir = "${BRIDGE_TEST_ROOT}/data"
workspace_root = "$BRIDGE_TEST_ROOT"

[worker]
max_workers = 4
queue_capacity = 16
`
	return filepath.Join(root, "config.toml"), source
}

func setTOMLField(source, table, key, value string) string {
	header := "[" + table + "]"
	assignment := key + " = " + value
	headerStart := strings.Index(source, header+"\n")
	if headerStart < 0 {
		return strings.TrimRight(source, "\n") + "\n\n" + header + "\n" + assignment + "\n"
	}
	sectionStart := headerStart + len(header) + 1
	sectionEnd := len(source)
	if next := strings.Index(source[sectionStart:], "\n["); next >= 0 {
		sectionEnd = sectionStart + next + 1
	}
	section := source[sectionStart:sectionEnd]
	for lineStart := 0; lineStart < len(section); {
		lineEnd := strings.IndexByte(section[lineStart:], '\n')
		if lineEnd < 0 {
			lineEnd = len(section)
		} else {
			lineEnd += lineStart + 1
		}
		line := strings.TrimSpace(section[lineStart:lineEnd])
		if name, _, ok := strings.Cut(line, "="); ok && strings.TrimSpace(name) == key {
			return source[:sectionStart+lineStart] + assignment + "\n" + source[sectionStart+lineEnd:]
		}
		lineStart = lineEnd
	}
	prefix := source[:sectionEnd]
	if !strings.HasSuffix(prefix, "\n") {
		prefix += "\n"
	}
	return prefix + assignment + "\n" + source[sectionEnd:]
}
func loadSource(t *testing.T, path, source string) (Config, error) {
	t.Helper()
	return loadSourceAt(t, path, source, filepath.Dir(path))
}

func loadSourceAt(t *testing.T, path, source, baseDir string) (Config, error) {
	t.Helper()
	if err := os.WriteFile(path, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	return load(path, baseDir)
}

func TestTOMLAuthorization(t *testing.T) {
	path, source := configFixture(t)
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Authorized(7, -10) || c.Authorized(8, -10) || c.Authorized(7, -20) {
		t.Fatal("authorization must require both allowlists")
	}
}

func TestProgressMode(t *testing.T) {
	path, source := configFixture(t)
	c, err := loadSource(t, path, source)
	if err != nil || c.ProgressMode != "summary" {
		t.Fatalf("default progress mode = %q, err = %v", c.ProgressMode, err)
	}
	for _, mode := range []string{"off", "typing-only", "summary", "verbose"} {
		c, err = loadSource(t, path, setTOMLField(source, "telegram", "progress_mode", strconv.Quote(mode)))
		if err != nil || c.ProgressMode != mode {
			t.Fatalf("progress mode %q = %q, err = %v", mode, c.ProgressMode, err)
		}
	}
	c, err = loadSource(t, path, setTOMLField(source, "telegram", "progress_mode", `"detailed"`))
	if err != nil || c.ProgressMode != "summary" {
		t.Fatalf("invalid progress mode = %q, err = %v", c.ProgressMode, err)
	}
	empty := setTOMLField(source, "telegram", "progress_mode", `""`)
	c, err = loadSource(t, path, empty)
	if err != nil || c.ProgressMode != "summary" {
		t.Fatalf("empty progress mode = %q, err = %v", c.ProgressMode, err)
	}
}

func TestShowTodoDefaultsOn(t *testing.T) {
	path, source := configFixture(t)
	cfg, err := loadSource(t, path, source)
	if err != nil || !cfg.ShowTodo || cfg.ShowThinking || cfg.ProgressMode != "summary" || len(cfg.UnknownFields) != 0 {
		t.Fatalf("omitted show_todo = %t, thinking = %t, mode = %q, unknown = %v, err = %v", cfg.ShowTodo, cfg.ShowThinking, cfg.ProgressMode, cfg.UnknownFields, err)
	}
	cfg, err = loadSource(t, path, setTOMLField(source, "telegram", "show_todo", "false"))
	if err != nil || cfg.ShowTodo || cfg.ShowThinking || len(cfg.UnknownFields) != 0 {
		t.Fatalf("explicit show_todo = %t, thinking = %t, unknown = %v, err = %v", cfg.ShowTodo, cfg.ShowThinking, cfg.UnknownFields, err)
	}
	cfg, err = loadSource(t, path, setTOMLField(source, "telegram", "show_todo", "true"))
	if err != nil || !cfg.ShowTodo || cfg.ShowThinking || len(cfg.UnknownFields) != 0 {
		t.Fatalf("explicit show_todo = %t, thinking = %t, unknown = %v, err = %v", cfg.ShowTodo, cfg.ShowThinking, cfg.UnknownFields, err)
	}
}

func TestTodoMaxItems(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_TODO_LIMIT", "3")
	for _, tc := range []struct {
		value string
		want  int
	}{
		{"", 5}, {"1", 1}, {"100", 100}, {`"${BRIDGE_TEST_TODO_LIMIT}"`, 3},
	} {
		input := source
		if tc.value != "" {
			input = setTOMLField(source, "telegram", "todo_max_items", tc.value)
		}
		cfg, err := loadSource(t, path, input)
		if err != nil || cfg.TodoMaxItems != tc.want || len(cfg.UnknownFields) != 0 {
			t.Fatalf("todo_max_items %q: got %d, want %d, err = %v", tc.value, cfg.TodoMaxItems, tc.want, err)
		}
	}
	for _, value := range []string{"0", "-1", "101", "1.5", "true", `"private-value"`} {
		_, err := loadSource(t, path, setTOMLField(source, "telegram", "todo_max_items", value))
		if err == nil || !strings.Contains(err.Error(), "telegram.todo_max_items") || strings.Contains(err.Error(), "private-value") {
			t.Fatalf("expected a safe field error for todo_max_items: %v", err)
		}
	}
}

func TestShowThinkingOptIn(t *testing.T) {
	path, source := configFixture(t)
	cfg, err := loadSource(t, path, source)
	if err != nil || cfg.ShowThinking {
		t.Fatalf("omitted show_thinking = %t, err = %v", cfg.ShowThinking, err)
	}
	cfg, err = loadSource(t, path, setTOMLField(source, "telegram", "show_thinking", "true"))
	if err != nil || !cfg.ShowThinking || len(cfg.UnknownFields) != 0 {
		t.Fatalf("enabled show_thinking = %t, unknown = %v, err = %v", cfg.ShowThinking, cfg.UnknownFields, err)
	}
}

func TestThinkingMaxLength(t *testing.T) {
	path, source := configFixture(t)
	cfg, err := loadSource(t, path, source)
	if err != nil || cfg.ThinkingMaxLength != 1000 {
		t.Fatalf("omitted thinking_max_length = %d, err = %v", cfg.ThinkingMaxLength, err)
	}
	t.Setenv("BRIDGE_TEST_THINKING_LENGTH", "500")
	for _, tc := range []struct {
		value string
		want  int
	}{
		{"1", 1}, {"2200", 2200}, {"2201", 2200}, {"9223372036854775807", 2200},
		{`"$BRIDGE_TEST_THINKING_LENGTH"`, 500},
	} {
		cfg, err = loadSource(t, path, setTOMLField(source, "telegram", "thinking_max_length", tc.value))
		if err != nil || cfg.ThinkingMaxLength != tc.want || cfg.ShowThinking {
			t.Fatalf("thinking_max_length %s: got %d, enabled %t, err = %v", tc.value, cfg.ThinkingMaxLength, cfg.ShowThinking, err)
		}
	}
	for _, value := range []string{"-1", "0", "1.5", "true"} {
		_, err = loadSource(t, path, setTOMLField(source, "telegram", "thinking_max_length", value))
		if err == nil || !strings.Contains(err.Error(), "telegram.thinking_max_length") {
			t.Fatalf("expected field error for %s, got %v", value, err)
		}
	}
}

func TestProgressMessagesDisabled(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want bool
	}{
		{mode: "off", want: true},
		{mode: "typing-only", want: true},
		{mode: "summary", want: false},
		{mode: "verbose", want: false},
	} {
		if got := (Config{ProgressMode: tc.mode}).ProgressMessagesDisabled(); got != tc.want {
			t.Fatalf("ProgressMessagesDisabled(%q) = %v, want %v", tc.mode, got, tc.want)
		}
	}
}

func TestProgressModeEnvironmentReference(t *testing.T) {
	path, source := configFixture(t)
	source = setTOMLField(source, "telegram", "progress_mode", `"$OMP_TELEGRAM_PROGRESS_MODE"`)
	for _, tc := range []struct {
		name        string
		environment string
		want        string
	}{
		{name: "verbose", environment: "verbose", want: "verbose"},
		{name: "off", environment: "off", want: "off"},
		{name: "typing-only", environment: "typing-only", want: "typing-only"},
		{name: "empty", environment: "", want: "summary"},
		{name: "invalid", environment: "invalid", want: "summary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OMP_TELEGRAM_PROGRESS_MODE", tc.environment)
			c, err := loadSource(t, path, source)
			if err != nil || c.ProgressMode != tc.want {
				t.Fatalf("progress mode = %q, want %q, err = %v", c.ProgressMode, tc.want, err)
			}
		})
	}
}

func TestProgressModeEnvironmentExpansion(t *testing.T) {
	path, source := configFixture(t)
	configured := setTOMLField(source, "telegram", "progress_mode", `"${BRIDGE_TEST_PROGRESS}"`)
	t.Setenv("BRIDGE_TEST_PROGRESS", "verbose")
	c, err := loadSource(t, path, configured)
	if err != nil || c.ProgressMode != "verbose" {
		t.Fatalf("expanded progress mode=%q err=%v", c.ProgressMode, err)
	}
	t.Setenv("BRIDGE_TEST_PROGRESS", "${BRIDGE_TEST_SECOND_PROGRESS}")
	t.Setenv("BRIDGE_TEST_SECOND_PROGRESS", "off")
	c, err = loadSource(t, path, configured)
	if err != nil || c.ProgressMode != "summary" {
		t.Fatalf("nested progress mode = %q, err = %v", c.ProgressMode, err)
	}
	t.Setenv("BRIDGE_TEST_PROGRESS", "summary")
	escaped := setTOMLField(source, "telegram", "progress_mode", `"$${BRIDGE_TEST_PROGRESS}"`)
	c, err = loadSource(t, path, escaped)
	if err != nil || c.ProgressMode != "summary" {
		t.Fatalf("escaped progress mode = %q, err = %v", c.ProgressMode, err)
	}
	t.Setenv("BRIDGE_TEST_PROGRESS", "SECRET_INVALID_PROGRESS")
	c, err = loadSource(t, path, configured)
	if err != nil || c.ProgressMode != "summary" {
		t.Fatalf("invalid expanded progress mode = %q, err = %v", c.ProgressMode, err)
	}
	if err := os.Unsetenv("BRIDGE_TEST_PROGRESS"); err != nil {
		t.Fatal(err)
	}
	c, err = loadSource(t, path, configured)
	if err != nil || c.ProgressMode != "summary" {
		t.Fatalf("missing progress mode = %q, err = %v", c.ProgressMode, err)
	}
}

func TestProgressRecentTools(t *testing.T) {
	path, source := configFixture(t)
	c, err := loadSource(t, path, source)
	if err != nil || c.ProgressRecentTools != 5 {
		t.Fatalf("default recent tools = %d, err = %v", c.ProgressRecentTools, err)
	}
	for _, tc := range []struct {
		value string
		want  int
	}{
		{"1", 1},
		{"3", 3},
		{"100", 100},
		{`"12"`, 12},
	} {
		t.Run(tc.value, func(t *testing.T) {
			c, err := loadSource(t, path, setTOMLField(source, "telegram", "progress_recent_tools", tc.value))
			if err != nil || c.ProgressRecentTools != tc.want {
				t.Fatalf("recent tools = %d, want %d, err = %v", c.ProgressRecentTools, tc.want, err)
			}
		})
	}
	for _, value := range []string{"0", "-7", "101", "9223372036854775807", "true", "1.5", `[]`, `{secret = "private-value"}`, `"private-value"`, `""`} {
		t.Run(value, func(t *testing.T) {
			_, err := loadSource(t, path, setTOMLField(source, "telegram", "progress_recent_tools", value))
			if err == nil || !strings.Contains(err.Error(), "telegram.progress_recent_tools") {
				t.Fatalf("invalid recent tools did not produce a field error: %v", err)
			}
			if strings.Contains(err.Error(), "private-value") || strings.Contains(err.Error(), "9223372036854775807") {
				t.Fatalf("recent tools validation leaked a value: %v", err)
			}
		})
	}
}

func TestProgressRecentToolsEnvironment(t *testing.T) {
	path, source := configFixture(t)
	for _, reference := range []string{`"$BRIDGE_TEST_RECENT_TOOLS"`, `"${BRIDGE_TEST_RECENT_TOOLS}"`} {
		t.Run(reference, func(t *testing.T) {
			configured := setTOMLField(source, "telegram", "progress_recent_tools", reference)
			t.Setenv("BRIDGE_TEST_RECENT_TOOLS", "17")
			c, err := loadSource(t, path, configured)
			if err != nil || c.ProgressRecentTools != 17 {
				t.Fatalf("expanded recent tools = %d, err = %v", c.ProgressRecentTools, err)
			}
			for _, invalid := range []string{"", "0", "101", "4.5", "9223372036854775808", "private-value", "${BRIDGE_TEST_SECOND_RECENT_TOOLS}"} {
				t.Setenv("BRIDGE_TEST_RECENT_TOOLS", invalid)
				t.Setenv("BRIDGE_TEST_SECOND_RECENT_TOOLS", "3")
				_, err := loadSource(t, path, configured)
				if err == nil || !strings.Contains(err.Error(), "telegram.progress_recent_tools") {
					t.Fatalf("invalid expanded recent tools did not produce a field error: %v", err)
				}
				if strings.Contains(err.Error(), "private-value") || strings.Contains(err.Error(), "9223372036854775808") || strings.Contains(err.Error(), "SECOND_RECENT") {
					t.Fatalf("expanded recent tools leaked a value: %v", err)
				}
			}
			if err := os.Unsetenv("BRIDGE_TEST_RECENT_TOOLS"); err != nil {
				t.Fatal(err)
			}
			if _, err := loadSource(t, path, configured); err == nil || !strings.Contains(err.Error(), "telegram.progress_recent_tools") {
				t.Fatalf("unset recent tools environment reference was accepted: %v", err)
			}
		})
	}
}

func TestIdleTimeout(t *testing.T) {
	path, source := configFixture(t)
	c, err := loadSource(t, path, source)
	if err != nil || c.IdleTimeout != 30*time.Minute {
		t.Fatalf("default idle timeout = %v, error %v", c.IdleTimeout, err)
	}
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"\"0\"", 0},
		{"\"disabled\"", 0},
		{"\"30m\"", 30 * time.Minute},
		{"\"${BRIDGE_TEST_IDLE_TIMEOUT}\"", 45 * time.Second},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("BRIDGE_TEST_IDLE_TIMEOUT", "45s")
			c, err := loadSource(t, path, setTOMLField(source, "worker", "idle_timeout", tc.value))
			if err != nil || c.IdleTimeout != tc.want {
				t.Fatalf("idle timeout = %v, want %v, error %v", c.IdleTimeout, tc.want, err)
			}
		})
	}
	for _, value := range []string{"\"-1s\"", "\"bad\"", "\"1\""} {
		if _, err := loadSource(t, path, setTOMLField(source, "worker", "idle_timeout", value)); err == nil {
			t.Fatalf("invalid idle timeout accepted: %s", value)
		}
	}
}

func TestRelativeOMPPathIsMadeAbsoluteAfterValidation(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bin", "omp"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	path, source := configFixture(t)
	source = setTOMLField(source, "omp", "binary", `"./bin/omp"`)
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "bin", "omp")
	if c.OMP != want {
		t.Fatalf("omp path = %q, want validated executable %q", c.OMP, want)
	}
}

func TestOMPArgsRejectInvalidLaunchOverrides(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("OMP_TELEGRAM_TEST_MISSING_ARG", "")
	if err := os.Unsetenv("OMP_TELEGRAM_TEST_MISSING_ARG"); err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{
		`42`,
		`'--config ${OMP_TELEGRAM_TEST_MISSING_ARG}'`,
		`'--config "secret-unclosed'`,
		`'--mode=secret-invalid-mode'`,
		`'--cwd /tmp'`,
		`'--resume=secret-session'`,
		`'-rsecret-session'`,
		`'--continue'`,
		`'-c'`,
		`'--print'`,
		`'-p'`,
		`'--no-session'`,
		`'--'`,
	} {
		if _, err := loadSource(t, path, setTOMLField(source, "omp", "args", args)); err == nil {
			t.Fatalf("invalid omp.args accepted: %s", args)
		} else if strings.Contains(err.Error(), "secret-") {
			t.Fatal("argument value leaked into validation error")
		}
	}
}

func TestOMPArgsEnvironmentQuotingWithoutShellExpansion(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("OMP_TELEGRAM_ARGS", `--config "/tmp/config with spaces.yml" --append-system-prompt 'literal $HOME $(not-run)'`)
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--config", "/tmp/config with spaces.yml", "--append-system-prompt", "literal $HOME $(not-run)"}
	if len(c.OMPArgs) != 1 || !slices.Equal(c.OMPArgs[0], want) {
		t.Fatal("quoted values were split incorrectly")
	}
	// Explicit empty configuration opts out even when the optional environment is set.
	c, err = loadSource(t, path, setTOMLField(source, "omp", "args", `''`))
	if err != nil || len(c.OMPArgs) != 1 || len(c.OMPArgs[0]) != 0 {
		t.Fatal("explicit empty arguments did not override environment")
	}
	if err = os.Unsetenv("OMP_TELEGRAM_ARGS"); err != nil {
		t.Fatal(err)
	}
	c, err = loadSource(t, path, source)
	if err != nil || len(c.OMPArgs) != 1 || len(c.OMPArgs[0]) != 0 {
		t.Fatal("missing optional argument environment should preserve omp defaults")
	}
}

func TestMigrationExtensionDisabledDoesNotRequireCacheDirectory(t *testing.T) {
	path, source := configFixture(t)
	base, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base.DataDir, ".bridge-extensions"), []byte("unavailable"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{source, setTOMLField(source, "omp", "migration_extension", "false")} {
		if _, err := loadSource(t, path, input); err != nil {
			t.Fatalf("disabled migration unexpectedly required its cache directory: %v", err)
		}
	}
	_, err = loadSource(t, path, setTOMLField(source, "omp", "migration_extension", "true"))
	if err == nil || strings.Contains(err.Error(), base.DataDir) {
		t.Fatalf("enabled migration did not fail safely with an unavailable cache: %v", err)
	}
}

func TestMigrationExtensionRejectsCacheSymlinks(t *testing.T) {
	for _, kind := range []string{"directory", "file"} {
		t.Run(kind, func(t *testing.T) {
			path, source := configFixture(t)
			source = setTOMLField(source, "omp", "migration_extension", "true")
			c, err := loadSource(t, path, source)
			if err != nil {
				t.Fatal(err)
			}
			asset := c.OMPArgs[0][len(c.OMPArgs[0])-1]
			outside := t.TempDir()
			protected := filepath.Join(outside, filepath.Base(asset))
			const secret = "private user extension must not be replaced"
			if err := os.WriteFile(protected, []byte(secret), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(asset); err != nil {
				t.Fatal(err)
			}
			link, target := asset, protected
			if kind == "directory" {
				link, target = filepath.Dir(asset), outside
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if _, err := loadSource(t, path, source); err == nil || strings.Contains(err.Error(), protected) {
				t.Fatalf("cache symlink did not fail safely: %v", err)
			}
			contents, err := os.ReadFile(protected)
			if err != nil || string(contents) != secret {
				t.Fatalf("preparing migration changed a file outside its cache: %v", err)
			}
		})
	}
}

func TestOMPArgsLegacyScalarAndArrayFingerprint(t *testing.T) {
	path, source := configFixture(t)
	scalar, err := loadSource(t, path, setTOMLField(source, "omp", "args", `'--model scalar'`))
	if err != nil {
		t.Fatal(err)
	}
	array, err := loadSource(t, path, setTOMLField(source, "omp", "args", `["--model scalar"]`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--model", "scalar"}
	if len(scalar.OMPArgs) != 1 || !slices.Equal(scalar.OMPArgs[0], want) {
		t.Fatalf("legacy scalar preset = %#v", scalar.OMPArgs)
	}
	if len(array.OMPArgs) != 1 || !slices.Equal(array.OMPArgs[0], want) {
		t.Fatalf("single array preset = %#v", array.OMPArgs)
	}
	if scalar.OMPArgsFingerprint != array.OMPArgsFingerprint {
		t.Fatal("legacy scalar and one-element array fingerprints differ")
	}
	if len(scalar.OMPArgsFingerprint) != 64 || scalar.OMPArgsFingerprint != strings.ToLower(scalar.OMPArgsFingerprint) {
		t.Fatal("argument fingerprint is not lowercase SHA-256 hex")
	}
}

func TestOMPArgsPerTopicIsOptIn(t *testing.T) {
	path, source := configFixture(t)
	defaultConfig, err := loadSource(t, path, source)
	if err != nil || defaultConfig.OMPArgsPerTopic {
		t.Fatalf("default args scope must be global: %v", err)
	}
	optIn, err := loadSource(t, path, setTOMLField(source, "omp", "args_per_topic", "true"))
	if err != nil || !optIn.OMPArgsPerTopic || optIn.OMPArgsFingerprint != defaultConfig.OMPArgsFingerprint {
		t.Fatalf("opt-in did not preserve the configured presets: %v", err)
	}
}

func TestOMPArgsLabelsAreOptionalLiteralAndDoNotChangeFingerprint(t *testing.T) {
	path, source := configFixture(t)
	source = setTOMLField(source, "omp", "args", `["--model one", "--model two"]`)
	withoutLabels, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if len(withoutLabels.OMPArgsLabels) != 0 {
		t.Fatalf("unset args_labels = %v", withoutLabels.OMPArgsLabels)
	}

	t.Setenv("BRIDGE_TEST_LABEL", "expanded-secret")
	withLabelsSource := setTOMLField(source, "omp", "args_labels", `["Tiny", "${BRIDGE_TEST_LABEL}"]`)
	withLabels, err := loadSource(t, path, withLabelsSource)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(withLabels.OMPArgsLabels, []string{"Tiny", "${BRIDGE_TEST_LABEL}"}) {
		t.Fatalf("args_labels = %v", withLabels.OMPArgsLabels)
	}
	if withLabels.OMPArgsFingerprint != withoutLabels.OMPArgsFingerprint {
		t.Fatal("display labels changed the OMP argument fingerprint")
	}

	mismatchedSource := setTOMLField(source, "omp", "args_labels", `["Only one label"]`)
	mismatched, err := loadSource(t, path, mismatchedSource)
	if err != nil || !slices.Equal(mismatched.OMPArgsLabels, []string{"Only one label"}) {
		t.Fatalf("mismatched args_labels blocked config load: labels=%v, error=%v", mismatched.OMPArgsLabels, err)
	}
}

func TestOMPArgsArrayPresetsExpandOnceAndKeepOrder(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_CONFIG", "/tmp/config with spaces.yml")
	t.Setenv("BRIDGE_TEST_PROMPT", "$BRIDGE_TEST_NESTED")
	t.Setenv("BRIDGE_TEST_MODEL", "model with spaces")
	args := `[
		"--config \"${BRIDGE_TEST_CONFIG}\"",
		"--append-system-prompt '${BRIDGE_TEST_PROMPT}'",
		"--model \"${BRIDGE_TEST_MODEL}\"",
		"--literal 'literal $$HOME $$(not-run)'"
	]`
	c, err := loadSource(t, path, setTOMLField(source, "omp", "args", args))
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"--config", "/tmp/config with spaces.yml"},
		{"--append-system-prompt", "$BRIDGE_TEST_NESTED"},
		{"--model", "model with spaces"},
		{"--literal", "literal $HOME $(not-run)"},
	}
	if len(c.OMPArgs) != len(want) {
		t.Fatalf("preset count = %d, want %d", len(c.OMPArgs), len(want))
	}
	for i := range want {
		if !slices.Equal(c.OMPArgs[i], want[i]) {
			t.Fatalf("preset %d = %#v, want %#v", i+1, c.OMPArgs[i], want[i])
		}
	}
}

func TestOMPArgsEmptyPresetListNormalizesToOneEmptyPreset(t *testing.T) {
	path, source := configFixture(t)
	var fingerprint string
	for _, value := range []string{`[]`, `[""]`, `""`} {
		c, err := loadSource(t, path, setTOMLField(source, "omp", "args", value))
		if err != nil {
			t.Fatal(err)
		}
		if len(c.OMPArgs) != 1 || len(c.OMPArgs[0]) != 0 {
			t.Fatalf("empty source %s normalized to %#v", value, c.OMPArgs)
		}
		if fingerprint != "" && c.OMPArgsFingerprint != fingerprint {
			t.Fatal("equivalent empty argument sources have different fingerprints")
		}
		fingerprint = c.OMPArgsFingerprint
	}
}

func TestOMPArgsFingerprintTracksAllPresetsAndEnvironment(t *testing.T) {
	path, source := configFixture(t)
	firstSource := setTOMLField(source, "omp", "args", `["--model first", "--model second"]`)
	first, err := loadSource(t, path, firstSource)
	if err != nil {
		t.Fatal(err)
	}
	changedUnselected, err := loadSource(t, path, setTOMLField(source, "omp", "args", `["--model first", "--model changed"]`))
	if err != nil {
		t.Fatal(err)
	}
	if first.OMPArgsFingerprint == changedUnselected.OMPArgsFingerprint {
		t.Fatal("changing an unselected preset did not change the fingerprint")
	}
	environmentSource := setTOMLField(source, "omp", "args", `["--model first", "--model ${BRIDGE_TEST_PRESET}"]`)
	t.Setenv("BRIDGE_TEST_PRESET", "second")
	firstEnvironment, err := loadSource(t, path, environmentSource)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BRIDGE_TEST_PRESET", "third")
	secondEnvironment, err := loadSource(t, path, environmentSource)
	if err != nil {
		t.Fatal(err)
	}
	if firstEnvironment.OMPArgsFingerprint == secondEnvironment.OMPArgsFingerprint {
		t.Fatal("changing an environment-expanded preset did not change the fingerprint")
	}
	t.Setenv("OMP_TELEGRAM_ARGS", "--model default-one")
	firstDefault, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("OMP_TELEGRAM_ARGS", "--model default-two")
	secondDefault, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if firstDefault.OMPArgsFingerprint == secondDefault.OMPArgsFingerprint {
		t.Fatal("changing OMP_TELEGRAM_ARGS did not change the fingerprint")
	}
}

func TestOMPArgsRejectsWrongPresetTypesAndValidatesEveryPreset(t *testing.T) {
	path, source := configFixture(t)
	for _, value := range []string{`42`, `true`, `{option = "secret-config"}`, `["--model valid", 7]`, `[false]`} {
		if _, err := loadSource(t, path, setTOMLField(source, "omp", "args", value)); err == nil {
			t.Fatalf("invalid omp.args type accepted: %s", value)
		} else if strings.Contains(err.Error(), "secret-config") {
			t.Fatal("argument type error leaked configuration data")
		}
	}
	_, err := loadSource(t, path, setTOMLField(source, "omp", "args", `["--model valid", "--resume=secret-session"]`))
	if err == nil {
		t.Fatal("invalid lifecycle override in a later preset was accepted")
	}
	if strings.Contains(err.Error(), "secret-session") {
		t.Fatal("argument validation error leaked configuration data")
	}
}

func TestDefaultTokenDoesNotUseAnotherBotsEnvironment(t *testing.T) {
	path, source := configFixture(t)
	source = strings.Replace(source, "token = \"${BRIDGE_TEST_TOKEN}\"\n", "", 1)
	t.Setenv("TELEGRAM_BOT_TOKEN", "another-bots-token")
	t.Setenv("OMP_TELEGRAM_BOT_TOKEN", "")
	if err := os.Unsetenv("OMP_TELEGRAM_BOT_TOKEN"); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSource(t, path, source); err == nil {
		t.Fatal("loaded an unrelated bot's token")
	}
	t.Setenv("OMP_TELEGRAM_BOT_TOKEN", "this-bots-token")
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != "this-bots-token" {
		t.Fatal("selected the wrong bot credential")
	}
}

func TestConfiguredTelegramTokenVariableFollowsDenylist(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("TELEGRAM_BOT_TOKEN", "custom-bot-credential")
	t.Setenv("OMP_TELEGRAM_BOT_TOKEN", "bridge-bot-credential")
	source = setTOMLField(source, "telegram", "token", `"${TELEGRAM_BOT_TOKEN}"`)
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != "custom-bot-credential" {
		t.Fatal("custom Telegram token environment reference did not expand")
	}
	if value, ok := c.OMPEnvironment.Lookup("TELEGRAM_BOT_TOKEN"); !ok || value != "custom-bot-credential" {
		t.Fatal("custom Telegram token variable did not follow the denylist policy")
	}
	if value, ok := c.OMPEnvironment.Lookup("OMP_TELEGRAM_BOT_TOKEN"); !ok || value != "bridge-bot-credential" {
		t.Fatal("unlisted conventional token variable was filtered")
	}
	child := omp.ChildEnv(c.OMPEnvironment)
	if !slices.Contains(child, "TELEGRAM_BOT_TOKEN=custom-bot-credential") || !slices.Contains(child, "OMP_TELEGRAM_BOT_TOKEN=bridge-bot-credential") {
		t.Fatal("unlisted token variables did not follow the denylist policy")
	}
}

func TestDeniedTelegramTokenVariableStillExpandsInBridgeConfig(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("CUSTOM_TELEGRAM_TOKEN", "custom-bot-credential")
	source = setTOMLField(source, "telegram", "token", `"${CUSTOM_TELEGRAM_TOKEN}"`)
	source = setTOMLField(source, "omp.environment", "mode", `"denylist"`)
	source = setTOMLField(source, "omp.environment", "deny", `["CUSTOM_TELEGRAM_TOKEN"]`)
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != "custom-bot-credential" {
		t.Fatal("denied child variable did not expand in the bridge configuration")
	}
	if _, ok := c.OMPEnvironment.Lookup("CUSTOM_TELEGRAM_TOKEN"); ok {
		t.Fatal("denied Telegram token variable remained available to OMP")
	}
}

func TestEnvironmentValuesCannotInjectConfiguration(t *testing.T) {
	path, source := configFixture(t)
	token := "secret\"\nallowed_users = [666]\n# $UNEXPANDED \\"
	t.Setenv("BRIDGE_TEST_TOKEN", token)
	workspace := filepath.Join(filepath.Dir(path), "workspace\"\nwith $literal")
	t.Setenv("OMP_TELEGRAM_WORKSPACE_ROOT", workspace)
	source = setTOMLField(source, "storage", "workspace_root", `"${OMP_TELEGRAM_WORKSPACE_ROOT}"`)
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != token {
		t.Fatal("environment token was altered or recursively expanded")
	}
	if c.WorkspaceRoot != workspace {
		t.Fatal("environment path was parsed as TOML or expanded recursively")
	}
	if c.Authorized(666, -10) || !c.Authorized(7, -10) {
		t.Fatal("environment value injected configuration")
	}
}

func TestNumericEnvironmentValues(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_USER", "1234567890123")
	t.Setenv("BRIDGE_TEST_CHAT", "-1001234567890")
	t.Setenv("BRIDGE_TEST_WORKERS", "6")
	t.Setenv("BRIDGE_TEST_QUEUE", "9")
	source = setTOMLField(source, "telegram", "allowed_users", `[7, "${BRIDGE_TEST_USER}"]`)
	source = setTOMLField(source, "telegram", "allowed_chats", `[-10, "$BRIDGE_TEST_CHAT"]`)
	source = setTOMLField(source, "worker", "max_workers", `"${BRIDGE_TEST_WORKERS}"`)
	source = setTOMLField(source, "worker", "queue_capacity", `"$BRIDGE_TEST_QUEUE"`)
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Authorized(1234567890123, -1001234567890) || c.MaxWorkers != 6 || c.QueueCapacity != 9 {
		t.Fatal("numeric environment configuration not applied")
	}
	for _, bad := range []string{"", "4.5", "9223372036854775808", "secret-invalid-number"} {
		t.Setenv("BRIDGE_TEST_WORKERS", bad)
		_, err = loadSource(t, path, source)
		if err == nil {
			t.Fatalf("invalid integer accepted: %q", bad)
		}
		if bad != "" && strings.Contains(err.Error(), bad) {
			t.Fatal("expanded value leaked into error")
		}
	}
}

func TestWorkerLimits(t *testing.T) {
	path, source := configFixture(t)
	for _, tc := range []struct {
		table, key, value string
		limit             int
	}{
		{"worker", "max_workers", strconv.Itoa(MaxWorkersLimit), MaxWorkersLimit},
		{"worker", "queue_capacity", strconv.Itoa(MaxQueueCapacityLimit), MaxQueueCapacityLimit},
	} {
		c, err := loadSource(t, path, setTOMLField(source, tc.table, tc.key, tc.value))
		if err != nil {
			t.Fatalf("rejected safe %s: %v", tc.key, err)
		}
		if got := map[string]int{"max_workers": c.MaxWorkers, "queue_capacity": c.QueueCapacity}[tc.key]; got != tc.limit {
			t.Fatalf("%s = %d, want %d", tc.key, got, tc.limit)
		}
	}
	for _, tc := range []struct {
		table, key, value string
	}{
		{"worker", "max_workers", strconv.Itoa(MaxWorkersLimit + 1)},
		{"worker", "queue_capacity", strconv.Itoa(MaxQueueCapacityLimit + 1)},
	} {
		if _, err := loadSource(t, path, setTOMLField(source, tc.table, tc.key, tc.value)); err == nil {
			t.Fatalf("accepted unsafe %s", tc.key)
		}
	}
}

func TestDatabaseRetentionDays(t *testing.T) {
	path, source := configFixture(t)
	c, err := loadSource(t, path, source)
	if err != nil || c.DatabaseRetentionDays != 90 {
		t.Fatalf("default database retention = %d, error %v", c.DatabaseRetentionDays, err)
	}
	for _, tc := range []struct {
		value string
		want  int
	}{{"0", 0}, {"90", 90}, {`"${BRIDGE_TEST_RETENTION}"`, 180}} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("BRIDGE_TEST_RETENTION", "180")
			c, err := loadSource(t, path, setTOMLField(source, "storage", "database_retention_days", tc.value))
			if err != nil || c.DatabaseRetentionDays != tc.want {
				t.Fatalf("database retention = %d, error %v", c.DatabaseRetentionDays, err)
			}
		})
	}
	for _, value := range []string{"-1", "1.5", "true"} {
		if _, err := loadSource(t, path, setTOMLField(source, "storage", "database_retention_days", value)); err == nil {
			t.Fatalf("invalid retention accepted: %s", value)
		}
	}
}

func TestCommaSeparatedAllowlists(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("OMP_TELEGRAM_ALLOWED_USERS", " 8, 9 ")
	t.Setenv("OMP_TELEGRAM_ALLOWED_CHATS", "7, -1001234567890")
	source = setTOMLField(source, "telegram", "allowed_users", `[7, "${OMP_TELEGRAM_ALLOWED_USERS}"]`)
	source = setTOMLField(source, "telegram", "allowed_chats", `[-10, "${OMP_TELEGRAM_ALLOWED_CHATS}"]`)
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	for _, user := range []int64{7, 8, 9} {
		for _, chat := range []int64{-10, 7, -1001234567890} {
			if !c.Authorized(user, chat) {
				t.Fatalf("authorized pair denied: %d/%d", user, chat)
			}
		}
	}
	if c.Authorized(666, 7) || c.Authorized(8, -99) {
		t.Fatal("unauthorized user or chat accepted")
	}
	for _, field := range []string{"OMP_TELEGRAM_ALLOWED_USERS", "OMP_TELEGRAM_ALLOWED_CHATS"} {
		for _, bad := range []string{"", "7,", ",7", "7,,8", "7,secret-invalid", "7,9223372036854775808", "7,0"} {
			t.Run(field+"/"+bad, func(t *testing.T) {
				t.Setenv(field, bad)
				_, err := loadSource(t, path, source)
				if err == nil {
					t.Fatal("invalid allowlist accepted")
				}
				if strings.Contains(err.Error(), "secret-invalid") {
					t.Fatal("expanded value leaked")
				}
			})
		}
	}
}

func TestMissingEnvironmentAndLiteralDollar(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_MISSING", "present")
	if err := os.Unsetenv("BRIDGE_TEST_MISSING"); err != nil {
		t.Fatal(err)
	}
	_, err := loadSource(t, path, strings.Replace(source, "${BRIDGE_TEST_TOKEN}", "${BRIDGE_TEST_MISSING}", 1))
	if err == nil || !strings.Contains(err.Error(), "BRIDGE_TEST_MISSING") {
		t.Fatal("missing environment variable must produce a useful error")
	}
	literal := strings.Replace(source, `token = "${BRIDGE_TEST_TOKEN}"`, `token = 'literal$$TOKEN/$${BRIDGE_TEST_MISSING}'`, 1)
	c, err := loadSource(t, path, literal)
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != "literal$TOKEN/${BRIDGE_TEST_MISSING}" {
		t.Fatal("literal dollar escape failed")
	}
	for _, bad := range []string{"${}", "${BRIDGE_TEST_TOKEN", "$", "${BRIDGE_TEST_TOKEN:-fallback}", "$9"} {
		if _, err = loadSource(t, path, strings.Replace(source, "${BRIDGE_TEST_TOKEN}", bad, 1)); err == nil {
			t.Fatalf("invalid reference accepted: %s", bad)
		}
	}
}

func TestInvalidTOMLAndTypesDoNotLeakSecrets(t *testing.T) {
	path, source := configFixture(t)
	cases := []string{
		`token = "secret-value"` + "\ninvalid = [\n",
		setTOMLField(source, "telegram", "allowed_users", `[0]`),
		setTOMLField(source, "worker", "max_workers", `true`),
		setTOMLField(source, "worker", "max_workers", `1.5`),
		setTOMLField(source, "telegram", "token", `""`),
	}
	for _, input := range cases {
		_, err := loadSource(t, path, input)
		if err == nil {
			t.Fatal("invalid configuration accepted")
		}
		if strings.Contains(err.Error(), "secret-value") {
			t.Fatal("parser source leaked into error")
		}
	}
}

func TestWorkspaceRootSelection(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		env   string
		unset bool
		want  string
	}{
		{name: "omitted absent", unset: true, want: "workspace"},
		{name: "omitted empty", want: "workspace"},
		{name: "omitted configured", env: "environment", want: "environment"},
		{name: "reference absent", value: `"${OMP_TELEGRAM_WORKSPACE_ROOT}"`, unset: true, want: "workspace"},
		{name: "reference empty", value: `"$OMP_TELEGRAM_WORKSPACE_ROOT"`, want: "workspace"},
		{name: "explicit empty", value: `""`, env: "environment", want: "workspace"},
		{name: "explicit directory", value: `"configured/nested"`, env: "environment", want: "configured/nested"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, source := configFixture(t)
			baseDir := t.TempDir()
			cwd := t.TempDir()
			t.Chdir(cwd)
			t.Setenv("OMP_TELEGRAM_WORKSPACE_ROOT", tc.env)
			if tc.unset {
				if err := os.Unsetenv("OMP_TELEGRAM_WORKSPACE_ROOT"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.value == "" {
				source = strings.Replace(source, "workspace_root = \"$BRIDGE_TEST_ROOT\"\n", "", 1)
			} else {
				source = setTOMLField(source, "storage", "workspace_root", tc.value)
			}
			c, err := loadSourceAt(t, path, source, baseDir)
			if err != nil {
				t.Fatal(err)
			}
			want := filepath.Join(baseDir, tc.want)
			if c.WorkspaceRoot != want {
				t.Fatalf("workspace root = %q, want %q", c.WorkspaceRoot, want)
			}
			info, err := os.Stat(want)
			if err != nil {
				t.Fatal(err)
			}
			if !info.IsDir() || info.Mode().Perm() != 0700 {
				t.Fatalf("workspace root mode = %v", info.Mode())
			}
		})
	}
}

func TestBridgePathsIgnoreCallerAndConfigDirectories(t *testing.T) {
	for _, configLocation := range []string{"default", "absolute", "relative"} {
		for _, directories := range []string{"omitted", "relative", "absolute"} {
			t.Run(configLocation+"/"+directories, func(t *testing.T) {
				path, source := configFixture(t)
				baseDir := t.TempDir()
				cwd := t.TempDir()
				t.Chdir(cwd)
				t.Setenv("OMP_TELEGRAM_WORKSPACE_ROOT", "")
				dataValue, workspaceValue := "", ""
				wantData, wantWorkspace := baseDir, filepath.Join(baseDir, "workspace")
				switch directories {
				case "relative":
					dataValue = `"state/nested"`
					workspaceValue = `"jobs/nested"`
					wantData = filepath.Join(baseDir, "state", "nested")
					wantWorkspace = filepath.Join(baseDir, "jobs", "nested")
				case "absolute":
					dataValue = `"$BRIDGE_TEST_ROOT/data"`
					workspaceValue = `"$BRIDGE_TEST_ROOT/jobs"`
					wantData = filepath.Join(filepath.Dir(path), "data")
					wantWorkspace = filepath.Join(filepath.Dir(path), "jobs")
				}
				if dataValue != "" {
					source = setTOMLField(source, "storage", "data_dir", dataValue)
				} else {
					source = strings.Replace(source, "data_dir = \"${BRIDGE_TEST_ROOT}/data\"\n", "", 1)
				}
				if workspaceValue != "" {
					source = setTOMLField(source, "storage", "workspace_root", workspaceValue)
				} else {
					source = strings.Replace(source, "workspace_root = \"$BRIDGE_TEST_ROOT\"\n", "", 1)
				}
				loadPath := path
				switch configLocation {
				case "default":
					path = filepath.Join(baseDir, "config.toml")
					loadPath = ""
				case "relative":
					var err error
					loadPath, err = filepath.Rel(cwd, path)
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(path, []byte(source), 0600); err != nil {
					t.Fatal(err)
				}
				c, err := load(loadPath, baseDir)
				if err != nil {
					t.Fatal(err)
				}
				if c.DataDir != wantData || c.WorkspaceRoot != wantWorkspace {
					t.Fatalf("directories = (%q, %q), want (%q, %q)", c.DataDir, c.WorkspaceRoot, wantData, wantWorkspace)
				}
				for _, directory := range []string{wantData, wantWorkspace} {
					info, err := os.Stat(directory)
					if err != nil {
						t.Fatal(err)
					}
					if !info.IsDir() {
						t.Fatalf("%q is not a directory", directory)
					}
				}
			})
		}
	}
}

func TestBundledConfigFallback(t *testing.T) {
	base := t.TempDir()
	t.Setenv("OMP_TELEGRAM_BOT_TOKEN", "test-token")
	t.Setenv("OMP_TELEGRAM_ALLOWED_USERS", "7")
	t.Setenv("OMP_TELEGRAM_ALLOWED_CHATS", "-10")
	t.Setenv("OMP_TELEGRAM_ARGS", "")
	t.Setenv("OMP_TELEGRAM_WORKSPACE_ROOT", "")
	t.Setenv("OMP_TELEGRAM_PROGRESS_MODE", "verbose")
	// Config loading only needs an executable lookup, not a running omp.
	if err := os.WriteFile(filepath.Join(base, "omp"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", base)
	c, err := load("", base)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Authorized(7, -10) || c.Authorized(8, -10) || c.DataDir != base || c.WorkspaceRoot != filepath.Join(base, "workspace") {
		t.Fatal("bundled config lost authorization or executable-relative paths")
	}
	if c.ProgressMode != "verbose" {
		t.Fatalf("bundled config ignored progress mode environment: %q", c.ProgressMode)
	}
	if !c.ShowTodo || c.TodoMaxItems != DefaultTodoMaxItems || c.ShowThinking {
		t.Fatalf("bundled config lost TODO defaults: show_todo=%t todo_max_items=%d show_thinking=%t", c.ShowTodo, c.TodoMaxItems, c.ShowThinking)
	}
	if _, ok := c.OMPEnvironment.Lookup("OMP_TELEGRAM_BOT_TOKEN"); ok {
		t.Fatal("bundled config did not apply its explicit bot token deny")
	}
	path := filepath.Join(base, "config.toml")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fallback wrote a config file: %v", err)
	}
	if _, err := load(path, base); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("explicit missing config did not fail: %v", err)
	}
	if err := os.WriteFile(path, []byte("invalid TOML"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := load("", base); err == nil {
		t.Fatal("invalid existing config fell back to defaults")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := load("", base); err == nil {
		t.Fatal("unreadable config fell back to defaults")
	}
}

func TestWorkspaceRootRejectsFile(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_ROOT", path)
	if _, err := loadSource(t, path, source); err == nil {
		t.Fatal("regular file accepted as workspace root")
	}
}

func TestWorkspaceRootMissingOtherEnvironmentIsStrict(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_MISSING", "")
	if err := os.Unsetenv("BRIDGE_TEST_MISSING"); err != nil {
		t.Fatal(err)
	}
	source = setTOMLField(source, "storage", "workspace_root", `"${BRIDGE_TEST_MISSING}"`)
	if _, err := loadSource(t, path, source); err == nil || !strings.Contains(err.Error(), "BRIDGE_TEST_MISSING") {
		t.Fatal("missing unrelated workspace environment variable must fail")
	}
}

func TestStructuredLoggingConfigDefaultsAndOverrides(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_LOG_LEVEL", "debug")
	t.Setenv("BRIDGE_TEST_LOG_FORMAT", "json")
	t.Setenv("BRIDGE_TEST_BRIDGE_LEVEL", "warn")
	source = setTOMLField(source, "logging", "level", `"${BRIDGE_TEST_LOG_LEVEL}"`)
	source = setTOMLField(source, "logging", "format", `"${BRIDGE_TEST_LOG_FORMAT}"`)
	source = setTOMLField(source, "logging.component_levels", "bridge", `"${BRIDGE_TEST_BRIDGE_LEVEL}"`)
	source = setTOMLField(source, "logging.component_levels", "store", `"info"`)
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if c.LogLevel != "debug" || c.LogFormat != "json" || c.LogComponentLevels["bridge"] != "warn" || c.LogComponentLevels["store"] != "info" {
		t.Fatalf("logging settings = %#v/%#v/%#v", c.LogLevel, c.LogFormat, c.LogComponentLevels)
	}

	// No logging-specific environment variable is consulted when fields are omitted.
	t.Setenv("OMP_TELEGRAM_LOG_LEVEL", "debug")
	_, defaultsSource := configFixture(t)
	c, err = loadSource(t, path, defaultsSource)
	if err != nil {
		t.Fatal(err)
	}
	if c.LogLevel != "info" || c.LogFormat != "text" || len(c.LogComponentLevels) != 0 {
		t.Fatalf("logging defaults = %#v/%#v/%#v", c.LogLevel, c.LogFormat, c.LogComponentLevels)
	}
}

func TestStructuredLoggingConfigExpansionIsSinglePass(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_LOG_LEVEL", "${BRIDGE_TEST_NESTED_LEVEL}")
	t.Setenv("BRIDGE_TEST_NESTED_LEVEL", "debug")
	source = setTOMLField(source, "logging", "level", `"${BRIDGE_TEST_LOG_LEVEL}"`)
	_, err := loadSource(t, path, source)
	if err == nil || strings.Contains(err.Error(), "BRIDGE_TEST_NESTED_LEVEL") || strings.Contains(err.Error(), "${BRIDGE_TEST_LOG_LEVEL}") {
		t.Fatalf("single-pass expansion leaked a value or was accepted: %v", err)
	}
	if expanded, err := expand("literal$$dollar"); err != nil || expanded != "literal$dollar" {
		t.Fatalf("literal dollar expansion = %q, error %v", expanded, err)
	}
}

func TestUnknownLoggingComponentsDoNotChangeKnownPolicy(t *testing.T) {
	path, source := configFixture(t)
	source = setTOMLField(source, "logging.component_levels", "bridge", `"warn"`)
	source = setTOMLField(source, "logging.component_levels", "zeta", `false`)
	source = setTOMLField(source, "logging.component_levels", "alpha", `"${UNSET_UNKNOWN_COMPONENT}"`)
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.LogComponentLevels) != 1 || c.LogComponentLevels["bridge"] != "warn" || len(c.UnknownFields) != 2 {
		t.Fatalf("unknown components changed the logging policy or lost diagnostics: %+v", c.LogComponentLevels)
	}
}

func TestUnknownConfigKeysAreIgnoredWithoutExpansion(t *testing.T) {
	path, source := configFixture(t)
	const unsafeKey = "/private/omp-telegram/config.toml https://api.telegram.org/bot123456:FAKE_TOKEN\nUNKNOWN_COMPONENT_CANARY"
	const missingEnv = "BRIDGE_TEST_MISSING_COMPONENT_LEVEL"
	t.Setenv(missingEnv, "present")
	if err := os.Unsetenv(missingEnv); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		value string
	}{
		{name: "literal level", value: `"debug"`},
		{name: "missing environment level", value: `"${BRIDGE_TEST_MISSING_COMPONENT_LEVEL}"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := setTOMLField(source, "logging.component_levels", strconv.Quote(unsafeKey), tc.value)
			c, err := loadSource(t, path, config)
			if err != nil {
				t.Fatal(err)
			}
			if len(c.LogComponentLevels) != 0 || len(c.UnknownFields) != 1 || c.UnknownFields[0].Line < 1 || c.UnknownFields[0].Column < 1 {
				t.Fatal("unknown component was applied or lost its safe source location")
			}
		})
	}
}

func TestConfigurationErrorsDoNotExposePathOrExpandedValue(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "private-config-value.toml")
	if _, err := load(missing, t.TempDir()); err == nil || strings.Contains(err.Error(), missing) {
		t.Fatalf("missing configuration error exposed path: %v", err)
	}
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_WORKERS", "private-expanded-value")
	source = setTOMLField(source, "worker", "max_workers", `"${BRIDGE_TEST_WORKERS}"`)
	_, err := loadSource(t, path, source)
	if err == nil || strings.Contains(err.Error(), "private-expanded-value") || strings.Contains(err.Error(), path) {
		t.Fatalf("invalid value error leaked sensitive data: %v", err)
	}
}

func TestOMPEnvironmentDefaultsToDenylistWithoutImplicitDeny(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_PROVIDER_API_KEY", "provider-credential")
	t.Setenv("OMP_TELEGRAM_BOT_TOKEN", "bot-credential")
	for _, tc := range []struct {
		name, input string
		blocked     bool
	}{
		{"omitted", source, false},
		{"explicit", setTOMLField(source, "omp.environment", "mode", `"denylist"`), false},
		{"empty deny", setTOMLField(source, "omp.environment", "deny", `[]`), false},
		{"other deny", setTOMLField(source, "omp.environment", "deny", `["BRIDGE_TEST_OTHER"]`), false},
		{"named deny", setTOMLField(source, "omp.environment", "deny", `["OMP_TELEGRAM_BOT_TOKEN"]`), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := loadSource(t, path, tc.input)
			if err != nil {
				t.Fatal(err)
			}
			if value, ok := c.OMPEnvironment.Lookup("BRIDGE_TEST_PROVIDER_API_KEY"); !ok || value != "provider-credential" {
				t.Fatal("denylist mode did not pass through an existing provider credential")
			}
			value, ok := c.OMPEnvironment.Lookup("OMP_TELEGRAM_BOT_TOKEN")
			if ok == tc.blocked || (ok && value != "bot-credential") {
				t.Fatalf("token lookup: %q, present %v; named deny %v", value, ok, tc.blocked)
			}
			if slices.Contains(omp.ChildEnv(c.OMPEnvironment), "OMP_TELEGRAM_BOT_TOKEN=bot-credential") == tc.blocked {
				t.Fatal("child token visibility did not follow the configured denylist")
			}
			t.Setenv("BRIDGE_TEST_FUTURE", "future-credential")
			if value, ok := c.OMPEnvironment.Lookup("BRIDGE_TEST_FUTURE"); !ok || value != "future-credential" {
				t.Fatal("denylist did not pass through a variable set after configuration loaded")
			}
		})
	}
}

func TestOMPDenylistedEnvironmentExcludesOnlyNamedChildVariables(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_PROVIDER_API_KEY", "provider-credential")
	t.Setenv("BRIDGE_TEST_EXCLUDED", "parent-only-credential")
	t.Setenv("OMP_TELEGRAM_BOT_TOKEN", "bot-credential")
	input := setTOMLField(source, "omp.environment", "mode", `"denylist"`)
	input = setTOMLField(input, "omp.environment", "deny", `["BRIDGE_TEST_EXCLUDED", "OMP_TELEGRAM_BOT_TOKEN"]`)
	c, err := loadSource(t, path, input)
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := os.LookupEnv("BRIDGE_TEST_EXCLUDED"); !ok || value != "parent-only-credential" {
		t.Fatal("deny changed the bridge parent environment")
	}
	if _, ok := c.OMPEnvironment.Lookup("BRIDGE_TEST_EXCLUDED"); ok {
		t.Fatal("denied variable was accessible to a child lookup")
	}
	if value, ok := c.OMPEnvironment.Lookup("BRIDGE_TEST_PROVIDER_API_KEY"); !ok || value != "provider-credential" {
		t.Fatal("unlisted variable was lost from denylisted child environment")
	}
	child := omp.ChildEnv(c.OMPEnvironment)
	if slices.Contains(child, "BRIDGE_TEST_EXCLUDED=parent-only-credential") || slices.Contains(child, "OMP_TELEGRAM_BOT_TOKEN=bot-credential") {
		t.Fatal("explicitly denied variable reached a child process")
	}
	if !slices.Contains(child, "BRIDGE_TEST_PROVIDER_API_KEY=provider-credential") {
		t.Fatal("unlisted variable did not reach a child process")
	}
}

func TestOMPAllowlistedEnvironmentAllowsOnlyNamedPresentVariables(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_PROVIDER_API_KEY", "provider-credential")
	t.Setenv("BRIDGE_TEST_UNLISTED", "unlisted-credential")
	t.Setenv("OMP_TELEGRAM_BOT_TOKEN", "bot-credential")
	input := setTOMLField(source, "omp.environment", "mode", `"allowlist"`)
	input = setTOMLField(input, "omp.environment", "allow", `["BRIDGE_TEST_PROVIDER_API_KEY", "BRIDGE_TEST_MISSING"]`)
	c, err := loadSource(t, path, input)
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := c.OMPEnvironment.Lookup("BRIDGE_TEST_PROVIDER_API_KEY"); !ok || value != "provider-credential" {
		t.Fatal("allowlist mode did not retain the named provider credential")
	}
	for _, name := range []string{"BRIDGE_TEST_UNLISTED", "BRIDGE_TEST_MISSING", "OMP_TELEGRAM_BOT_TOKEN"} {
		if _, ok := c.OMPEnvironment.Lookup(name); ok {
			t.Fatalf("allowlist child received unlisted or absent variable %s", name)
		}
	}
	child := omp.ChildEnv(c.OMPEnvironment)
	if !slices.Contains(child, "BRIDGE_TEST_PROVIDER_API_KEY=provider-credential") || slices.Contains(child, "BRIDGE_TEST_UNLISTED=unlisted-credential") || slices.Contains(child, "BRIDGE_TEST_MISSING=") || slices.Contains(child, "OMP_TELEGRAM_BOT_TOKEN=bot-credential") {
		t.Fatal("allowlist child environment did not match child lookups")

	}
	input = setTOMLField(input, "omp.environment", "allow", `[]`)
	c, err = loadSource(t, path, input)
	if err != nil {
		t.Fatalf("explicit empty allowlist was rejected: %v", err)
	}
	if _, ok := c.OMPEnvironment.Lookup("BRIDGE_TEST_PROVIDER_API_KEY"); ok {
		t.Fatal("empty allowlist exposed a provider credential")
	}
	if slices.Contains(omp.ChildEnv(c.OMPEnvironment), "BRIDGE_TEST_PROVIDER_API_KEY=provider-credential") {
		t.Fatal("empty allowlist exposed a provider credential to a child process")
	}
}
func TestOMPAllowlistExplicitlyPassesBotToken(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("OMP_TELEGRAM_BOT_TOKEN", "bot-credential")
	input := setTOMLField(source, "omp.environment", "mode", `"allowlist"`)
	input = setTOMLField(input, "omp.environment", "allow", `["OMP_TELEGRAM_BOT_TOKEN"]`)
	c, err := loadSource(t, path, input)
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := c.OMPEnvironment.Lookup("OMP_TELEGRAM_BOT_TOKEN"); !ok || value != "bot-credential" {
		t.Fatal("explicit token allowlist did not expose the parent token")
	}
	if !slices.Contains(omp.ChildEnv(c.OMPEnvironment), "OMP_TELEGRAM_BOT_TOKEN=bot-credential") {
		t.Fatal("explicit token allowlist did not pass the token to OMP")
	}
}

func TestOMPEnvironmentRejectsInvalidPoliciesWithoutLeakingValues(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_PROVIDER_API_KEY", "private-provider-credential")
	cases := map[string]struct {
		mode  string
		allow string
		deny  string
	}{
		"missing allowlist allow":   {mode: `"allowlist"`},
		"legacy inherit mode":       {mode: `"inherit"`},
		"legacy restricted mode":    {mode: `"restricted"`, allow: `[]`},
		"legacy blacklist mode":     {mode: `"blacklist"`},
		"legacy whitelist mode":     {mode: `"whitelist"`, allow: `[]`},
		"invalid mode":              {mode: `"unknown-mode"`},
		"empty mode":                {mode: `""`},
		"invalid variable name":     {mode: `"allowlist"`, allow: `["BAD-NAME"]`},
		"unexpanded variable name":  {mode: `"allowlist"`, allow: `["${BRIDGE_TEST_PROVIDER_API_KEY}"]`},
		"denylist with allow":       {mode: `"denylist"`, allow: `["BRIDGE_TEST_PROVIDER_API_KEY"]`},
		"allowlist with empty deny": {mode: `"allowlist"`, allow: `[]`, deny: `[]`},
		"allowlist with deny":       {mode: `"allowlist"`, allow: `[]`, deny: `["BRIDGE_TEST_PROVIDER_API_KEY"]`},
		"deny with invalid name":    {mode: `"denylist"`, deny: `["BAD-NAME"]`},
		"deny with empty name":      {mode: `"denylist"`, deny: `[""]`},
		"deny with leading digit":   {mode: `"denylist"`, deny: `["1INVALID"]`},
		"deny with non-ASCII name":  {mode: `"denylist"`, deny: `["ÜBER"]`},
		"unexpanded deny name":      {mode: `"denylist"`, deny: `["${BRIDGE_TEST_PROVIDER_API_KEY}"]`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			input := setTOMLField(source, "omp.environment", "mode", tc.mode)
			if tc.allow != "" {
				input = setTOMLField(input, "omp.environment", "allow", tc.allow)
			}
			if tc.deny != "" {
				input = setTOMLField(input, "omp.environment", "deny", tc.deny)
			}
			_, err := loadSource(t, path, input)
			if err == nil || strings.Contains(err.Error(), "private-provider-credential") {
				t.Fatalf("invalid policy accepted or leaked a credential: %v", err)
			}
		})
	}
}

func TestUnknownEnvironmentSettingsDoNotChangeChildPolicy(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_PROVIDER_API_KEY", "fixture-credential")
	for _, key := range []string{"unknown_policy_key", "inherit", "include", "exclude"} {
		for _, value := range []string{`[]`, `["BRIDGE_TEST_PROVIDER_API_KEY"]`} {
			input := setTOMLField(source, "omp.environment", key, value)
			c, err := loadSource(t, path, input)
			if err != nil {
				t.Fatal(err)
			}
			value, allowed := c.OMPEnvironment.Lookup("BRIDGE_TEST_PROVIDER_API_KEY")
			if !allowed || value != "fixture-credential" || len(c.UnknownFields) != 1 {
				t.Fatalf("unknown environment setting %s changed the child policy", key)
			}
		}
	}
}

func TestGroupedConfigLoadsAllSections(t *testing.T) {
	path, source := configFixture(t)
	t.Setenv("BRIDGE_TEST_WORKERS", "6")
	t.Setenv("BRIDGE_TEST_QUEUE", "9")
	t.Setenv("BRIDGE_TEST_RETENTION", "180")
	t.Setenv("BRIDGE_TEST_IDLE_TIMEOUT", "45s")
	t.Setenv("BRIDGE_TEST_LEVEL", "debug")
	t.Setenv("BRIDGE_TEST_FORMAT", "json")
	t.Setenv("BRIDGE_TEST_COMPONENT_LEVEL", "warn")
	source = setTOMLField(source, "telegram", "progress_mode", `"verbose"`)
	source = setTOMLField(source, "omp", "args", `''`)
	source = setTOMLField(source, "storage", "database_retention_days", `"${BRIDGE_TEST_RETENTION}"`)
	source = setTOMLField(source, "worker", "max_workers", `"${BRIDGE_TEST_WORKERS}"`)
	source = setTOMLField(source, "worker", "queue_capacity", `"${BRIDGE_TEST_QUEUE}"`)
	source = setTOMLField(source, "worker", "idle_timeout", `"${BRIDGE_TEST_IDLE_TIMEOUT}"`)
	source = setTOMLField(source, "logging", "level", `"${BRIDGE_TEST_LEVEL}"`)
	source = setTOMLField(source, "logging", "format", `"${BRIDGE_TEST_FORMAT}"`)
	source = setTOMLField(source, "logging.component_levels", "bridge", `"${BRIDGE_TEST_COMPONENT_LEVEL}"`)
	c, err := loadSource(t, path, source)
	if err != nil {
		t.Fatal(err)
	}
	if c.ProgressMode != "verbose" || len(c.OMPArgs) != 1 || len(c.OMPArgs[0]) != 0 || c.DatabaseRetentionDays != 180 || c.MaxWorkers != 6 || c.QueueCapacity != 9 || c.IdleTimeout != 45*time.Second {
		t.Fatalf("grouped sections did not populate runtime config: %#v", c)
	}
	if c.LogLevel != "debug" || c.LogFormat != "json" || c.LogComponentLevels["bridge"] != "warn" {
		t.Fatalf("grouped logging sections did not populate runtime config: %#v", c)
	}
}

func TestOmittedOptionalTablesUseDefaults(t *testing.T) {
	base := t.TempDir()
	omp := filepath.Join(base, "omp")
	if err := os.WriteFile(omp, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", base)
	t.Setenv("OMP_TELEGRAM_ARGS", "")
	t.Setenv("OMP_TELEGRAM_WORKSPACE_ROOT", "")
	source := `[telegram]
token = "literal-token"
allowed_users = [7]
allowed_chats = [-10]
`
	path := filepath.Join(base, "config.toml")
	c, err := loadSourceAt(t, path, source, base)
	if err != nil {
		t.Fatal(err)
	}
	if c.Token != "literal-token" || c.OMP != omp || len(c.OMPArgs) != 1 || len(c.OMPArgs[0]) != 0 || c.DataDir != base || c.WorkspaceRoot != filepath.Join(base, "workspace") {
		t.Fatalf("omitted optional tables did not use defaults: %#v", c)
	}
	if c.MaxWorkers != 8 || c.QueueCapacity != 16 || c.DatabaseRetentionDays != 90 || c.IdleTimeout != 30*time.Minute || c.LogLevel != "info" || c.LogFormat != "text" || len(c.LogComponentLevels) != 0 {
		t.Fatalf("omitted optional table defaults changed: %#v", c)
	}
}

func TestUnknownSettingsPreserveKnownValues(t *testing.T) {
	path, source := configFixture(t)
	cases := map[string]string{
		"mixed root field":           "max_workers = 99\n" + source,
		"mixed legacy logging field": "log_level = \"debug\"\n" + source,
		"old logging table":          source + "\n[log_component_levels]\nbridge = \"debug\"\n",
		"unknown nested worker key":  setTOMLField(source, "worker", "unexpected_worker_key", `"${UNSET_UNKNOWN_WORKER}"`),
		"unknown nested logging key": setTOMLField(source, "logging", "unexpected_logging_key", `{level = "SECRET_VALUE"}`),
		"unknown status-bar key":     setTOMLField(source, "telegram.status_bar", "future", `[false]`),
		"unknown nested table":       source + "\n[worker.future]\nmax_workers = 99\n",
		"unknown array of tables":    source + "\n[[future]]\nmax_workers = 99\n",
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			c, err := loadSource(t, path, input)
			if err != nil {
				t.Fatal(err)
			}
			if c.MaxWorkers != 4 || c.QueueCapacity != 16 || c.LogLevel != "info" || len(c.LogComponentLevels) != 0 || len(c.UnknownFields) == 0 {
				t.Fatal("unknown fields changed known settings or were silently dropped")
			}
		})
	}
}
