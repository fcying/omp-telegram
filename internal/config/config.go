package config

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/shlex"
	"github.com/pelletier/go-toml/v2"
	defaults "omp-telegram"
	"omp-telegram/internal/logging"
	"omp-telegram/internal/omp"
)

type Config struct {
	Token                 string
	AllowedUsers          []int64
	AllowedChats          []int64
	WorkspaceRoot         string
	OMP                   string
	OMPArgs               [][]string
	OMPArgsLabels         []string
	OMPArgsFingerprint    string
	OMPArgsPerTopic       bool
	AutoSessionName       bool
	OMPEnvironment        omp.Environment
	DataDir               string
	MaxWorkers            int
	QueueCapacity         int
	DatabaseRetentionDays int
	ProgressMode          string
	ShowTodo              bool
	TodoMaxItems          int
	ShowThinking          bool
	ThinkingMaxLength     int
	ProgressRecentTools   int
	StatusBar             StatusBar
	FinalActions          []FinalAction
	Sub2API               Sub2API
	UnknownFields         []UnknownField
	IdleTimeout           time.Duration
	LogLevel              string
	LogFormat             string
	LogComponentLevels    map[string]string
}

// UnknownField identifies ignored input without retaining keys or values.
type UnknownField struct {
	Line   int
	Column int
}

const (
	MaxWorkersLimit            = 64
	MaxQueueCapacityLimit      = 1024
	DefaultProgressRecentTools = 5
	DefaultTodoMaxItems        = 5
	DefaultThinkingMaxLength   = 1000
	ThinkingMaxLengthLimit     = 2200
)

// fileConfig accepts quoted environment references in otherwise numeric fields.
type fileConfig struct {
	Telegram telegramFileConfig `toml:"telegram"`
	OMP      ompFileConfig      `toml:"omp"`
	Sub2API  Sub2API            `toml:"sub2api"`
	Storage  storageFileConfig  `toml:"storage"`
	Worker   workerFileConfig   `toml:"worker"`
	Logging  loggingFileConfig  `toml:"logging"`
}

type telegramFileConfig struct {
	Token               string              `toml:"token"`
	AllowedUsers        []any               `toml:"allowed_users"`
	AllowedChats        []any               `toml:"allowed_chats"`
	ProgressMode        string              `toml:"progress_mode"`
	ShowTodo            bool                `toml:"show_todo"`
	TodoMaxItems        any                 `toml:"todo_max_items"`
	ShowThinking        bool                `toml:"show_thinking"`
	ThinkingMaxLength   any                 `toml:"thinking_max_length"`
	ProgressRecentTools any                 `toml:"progress_recent_tools"`
	StatusBar           statusBarFileConfig `toml:"status_bar"`
	FinalActions        []FinalAction       `toml:"final_actions"`
}

type ompFileConfig struct {
	Binary             string                   `toml:"binary"`
	Args               any                      `toml:"args"`
	ArgsLabels         []string                 `toml:"args_labels"`
	ArgsPerTopic       bool                     `toml:"args_per_topic"`
	MigrationExtension bool                     `toml:"migration_extension"`
	AutoSessionName    bool                     `toml:"auto_session_name"`
	Environment        ompEnvironmentFileConfig `toml:"environment"`
}

type ompEnvironmentFileConfig struct {
	Mode  string    `toml:"mode"`
	Allow *[]string `toml:"allow"`
	Deny  *[]string `toml:"deny"`
}

type storageFileConfig struct {
	DataDir               string `toml:"data_dir"`
	WorkspaceRoot         string `toml:"workspace_root"`
	DatabaseRetentionDays any    `toml:"database_retention_days"`
}

type workerFileConfig struct {
	MaxWorkers    any    `toml:"max_workers"`
	QueueCapacity any    `toml:"queue_capacity"`
	IdleTimeout   string `toml:"idle_timeout"`
}

type loggingFileConfig struct {
	Level           string                     `toml:"level"`
	Format          string                     `toml:"format"`
	ComponentLevels loggingComponentFileConfig `toml:"component_levels"`
}

type loggingComponentFileConfig struct {
	Daemon   *string `toml:"daemon"`
	Bridge   *string `toml:"bridge"`
	RPC      *string `toml:"rpc"`
	Telegram *string `toml:"telegram"`
	Store    *string `toml:"store"`
	Media    *string `toml:"media"`
}

func Load(path string) (Config, error) {
	executable, err := os.Executable()
	if err != nil {
		return Config{}, errors.New("cannot locate bridge executable")
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return Config{}, errors.New("cannot resolve bridge executable")
	}
	return load(path, filepath.Dir(executable))
}

func load(path, baseDir string) (Config, error) {
	implicit := path == ""
	if path == "" {
		path = filepath.Join(baseDir, "config.toml")
	}
	var c Config
	raw := fileConfig{
		Telegram: telegramFileConfig{
			Token:               "${OMP_TELEGRAM_BOT_TOKEN}",
			ShowTodo:            true,
			TodoMaxItems:        int64(DefaultTodoMaxItems),
			ProgressRecentTools: int64(DefaultProgressRecentTools),
			ThinkingMaxLength:   int64(DefaultThinkingMaxLength),
		},
		OMP: ompFileConfig{
			Binary:      "omp",
			Args:        "${OMP_TELEGRAM_ARGS}",
			Environment: ompEnvironmentFileConfig{Mode: "denylist"},
		},
		Storage: storageFileConfig{
			WorkspaceRoot:         "${OMP_TELEGRAM_WORKSPACE_ROOT}",
			DataDir:               ".",
			DatabaseRetentionDays: int64(90),
		},
		Worker: workerFileConfig{
			MaxWorkers:    int64(8),
			QueueCapacity: int64(16),
			IdleTimeout:   "30m",
		},
		Logging: loggingFileConfig{
			Level:  "info",
			Format: "text",
		},
	}

	f, err := os.Open(path)
	var reader io.Reader
	if err == nil {
		defer f.Close()
		reader = f
	} else if implicit && errors.Is(err, os.ErrNotExist) {
		reader = strings.NewReader(defaults.DefaultConfig)
	} else {
		if errors.Is(err, os.ErrNotExist) {
			return c, fmt.Errorf("cannot read configuration: %w", os.ErrNotExist)
		}
		return c, errors.New("cannot read configuration")
	}
	d := toml.NewDecoder(reader).DisallowUnknownFields()
	if err = d.Decode(&raw); err != nil {
		var unknown *toml.StrictMissingError
		if !errors.As(err, &unknown) {
			// Decoder errors can include source lines containing credentials.
			return c, errors.New("invalid TOML configuration: check syntax and value types")
		}
		c.UnknownFields = make([]UnknownField, 0, len(unknown.Errors))
		for _, field := range unknown.Errors {
			line, column := field.Position()
			c.UnknownFields = append(c.UnknownFields, UnknownField{Line: line, Column: column})
		}
	}
	c.StatusBar, err = raw.Telegram.StatusBar.statusBar()
	if err != nil {
		return c, err
	}
	if err = c.StatusBar.validate(); err != nil {
		return c, err
	}
	if err = validateFinalActions(raw.Telegram.FinalActions); err != nil {
		return c, err
	}
	c.FinalActions = raw.Telegram.FinalActions
	c.Sub2API, err = prepareSub2API(raw.Sub2API)
	if err != nil {
		return c, err
	}
	if c.Sub2API.Enabled() && !c.Sub2API.Extension {
		return c, errors.New("sub2api requires explicit sub2api.extension = true")
	}
	for _, field := range []struct {
		name  string
		value *string
	}{
		{"telegram.token", &raw.Telegram.Token},
		{"omp.binary", &raw.OMP.Binary},
		{"storage.data_dir", &raw.Storage.DataDir},
		{"logging.level", &raw.Logging.Level},
		{"logging.format", &raw.Logging.Format},
	} {
		value, e := expand(*field.value)
		if e != nil {
			return c, fmt.Errorf("%s: %w", field.name, e)
		}
		*field.value = value
	}

	progressMode, err := expand(raw.Telegram.ProgressMode)
	if err != nil {
		progressMode = ""
	}

	for _, field := range []struct {
		component string
		level     *string
	}{
		{"bridge", raw.Logging.ComponentLevels.Bridge},
		{"daemon", raw.Logging.ComponentLevels.Daemon},
		{"media", raw.Logging.ComponentLevels.Media},
		{"rpc", raw.Logging.ComponentLevels.RPC},
		{"store", raw.Logging.ComponentLevels.Store},
		{"telegram", raw.Logging.ComponentLevels.Telegram},
	} {
		if field.level == nil {
			continue
		}
		expanded, e := expand(*field.level)
		if e != nil {
			return c, fmt.Errorf("logging.component_levels.%s: %w", field.component, e)
		}
		if c.LogComponentLevels == nil {
			c.LogComponentLevels = make(map[string]string)
		}
		c.LogComponentLevels[field.component] = expanded
	}
	if err = logging.Validate(logging.Options{Level: raw.Logging.Level, Format: raw.Logging.Format, ComponentLevels: c.LogComponentLevels}); err != nil {
		return c, err
	}

	argSources, err := ompArgSources(raw.OMP.Args)
	if err != nil {
		return c, err
	}
	c.OMPArgs = make([][]string, len(argSources))
	for i, source := range argSources {
		argText := source
		if argText == "${OMP_TELEGRAM_ARGS}" || argText == "$OMP_TELEGRAM_ARGS" {
			// This optional default resolves once; environment contents remain literal.
			argText = os.Getenv("OMP_TELEGRAM_ARGS")
		} else {
			argText, err = expand(argText)
			if err != nil {
				return c, errors.New("omp.args contains an invalid environment reference or unset variable")
			}
		}
		args, splitErr := shlex.Split(argText)
		if splitErr != nil {
			return c, errors.New("omp.args contains invalid quoting or escaping")
		}
		if err = omp.ValidateArgs(args); err != nil {
			return c, err
		}
		if c.Sub2API.Enabled() {
			for _, arg := range args {
				if arg == "--no-ui" {
					return c, errors.New("sub2api observer requires RPC notifications; remove --no-ui from omp.args")
				}
			}
		}
		c.OMPArgs[i] = args
	}
	c.OMPArgsLabels = append([]string(nil), raw.OMP.ArgsLabels...)
	c.OMPArgsPerTopic = raw.OMP.ArgsPerTopic
	c.AutoSessionName = raw.OMP.AutoSessionName
	mode := raw.OMP.Environment.Mode
	var allow []string
	if raw.OMP.Environment.Allow != nil {
		allow = *raw.OMP.Environment.Allow
		if allow == nil {
			allow = []string{}
		}
	}
	var deny []string
	if raw.OMP.Environment.Deny != nil {
		deny = *raw.OMP.Environment.Deny
		if deny == nil {
			deny = []string{}
		}
	}
	if mode == "allowlist" && allow == nil {
		return c, errors.New("omp.environment.allow is required in allowlist mode")
	}
	c.OMPEnvironment, err = omp.NewEnvironment(mode, allow, deny)
	if err != nil {
		return c, errors.New("omp.environment has an invalid mode, variable name, or policy combination")
	}
	c.Token, c.OMP, c.DataDir = raw.Telegram.Token, raw.OMP.Binary, raw.Storage.DataDir
	c.LogLevel, c.LogFormat = raw.Logging.Level, raw.Logging.Format
	if c.Token == "" || c.OMP == "" || c.DataDir == "" {
		return c, errors.New("telegram.token, omp.binary and storage.data_dir must be nonempty")
	}
	opmPath, err := exec.LookPath(c.OMP)
	if err != nil {
		return c, errors.New("omp.binary executable not found")
	}
	c.OMP, err = filepath.Abs(opmPath)
	if err != nil {
		return c, errors.New("cannot resolve omp.binary executable path")
	}
	if c.AllowedUsers, err = integers(raw.Telegram.AllowedUsers, "telegram.allowed_users"); err != nil {
		return c, err
	}
	if c.AllowedChats, err = integers(raw.Telegram.AllowedChats, "telegram.allowed_chats"); err != nil {
		return c, err
	}
	workers, err := integer(raw.Worker.MaxWorkers, "worker.max_workers")
	if err != nil {
		return c, err
	}
	capacity, err := integer(raw.Worker.QueueCapacity, "worker.queue_capacity")
	if err != nil {
		return c, err
	}
	retentionDays, err := integer(raw.Storage.DatabaseRetentionDays, "storage.database_retention_days")
	if err != nil {
		return c, err
	}
	if int64(int(workers)) != workers || int64(int(capacity)) != capacity || int64(int(retentionDays)) != retentionDays {
		return c, errors.New("worker.max_workers, worker.queue_capacity, or storage.database_retention_days exceeds platform integer range")
	}
	if workers > MaxWorkersLimit || capacity > MaxQueueCapacityLimit {
		return c, errors.New("worker.max_workers or worker.queue_capacity exceeds the configured safety limit")
	}
	c.MaxWorkers, c.QueueCapacity, c.DatabaseRetentionDays = int(workers), int(capacity), int(retentionDays)
	recentTools, err := integer(raw.Telegram.ProgressRecentTools, "telegram.progress_recent_tools")
	if err != nil {
		return c, err
	}
	if recentTools < 1 || recentTools > 100 {
		return c, errors.New("telegram.progress_recent_tools must be between 1 and 100")
	}
	c.ProgressRecentTools = int(recentTools)
	c.ShowTodo = raw.Telegram.ShowTodo
	todoItems, err := integer(raw.Telegram.TodoMaxItems, "telegram.todo_max_items")
	if err != nil {
		return c, err
	}
	if todoItems < 1 || todoItems > 100 {
		return c, errors.New("telegram.todo_max_items must be between 1 and 100")
	}
	c.TodoMaxItems = int(todoItems)
	c.ShowThinking = raw.Telegram.ShowThinking
	thinkingLength, err := integer(raw.Telegram.ThinkingMaxLength, "telegram.thinking_max_length")
	if err != nil {
		return c, err
	}
	if thinkingLength < 1 {
		return c, errors.New("telegram.thinking_max_length must be positive")
	}
	c.ThinkingMaxLength = int(min(thinkingLength, ThinkingMaxLengthLimit))
	switch progressMode {
	case "off", "typing-only", "summary", "verbose":
		c.ProgressMode = progressMode
	default:
		c.ProgressMode = "summary"
	}
	idleTimeout, err := parseIdleTimeout(raw.Worker.IdleTimeout, "worker.idle_timeout")
	if err != nil {
		return c, err
	}
	c.IdleTimeout = idleTimeout
	if len(c.AllowedUsers) == 0 || len(c.AllowedChats) == 0 {
		return c, errors.New("telegram.allowed_users and telegram.allowed_chats must be nonempty")
	}
	for _, id := range c.AllowedUsers {
		if id <= 0 {
			return c, errors.New("telegram.allowed_users must contain positive user IDs")
		}
	}
	for _, id := range c.AllowedChats {
		if id == 0 {
			return c, errors.New("telegram.allowed_chats cannot contain zero")
		}
	}
	if c.MaxWorkers < 1 || c.QueueCapacity < 1 {
		return c, errors.New("worker.max_workers and worker.queue_capacity must be positive")
	}
	if c.DatabaseRetentionDays < 0 {
		return c, errors.New("storage.database_retention_days must be zero or positive")
	}
	workspace := raw.Storage.WorkspaceRoot
	if workspace == "${OMP_TELEGRAM_WORKSPACE_ROOT}" || workspace == "$OMP_TELEGRAM_WORKSPACE_ROOT" {
		// This optional default is resolved once; environment contents remain literal.
		workspace = os.Getenv("OMP_TELEGRAM_WORKSPACE_ROOT")
	} else {
		workspace, err = expand(workspace)
		if err != nil {
			return c, fmt.Errorf("storage.workspace_root: %w", err)
		}
	}
	if workspace == "" {
		workspace = "workspace"
	}
	if !filepath.IsAbs(workspace) {
		workspace = filepath.Join(baseDir, workspace)
	}
	c.WorkspaceRoot = workspace
	if err = os.MkdirAll(c.WorkspaceRoot, 0700); err != nil {
		return c, errors.New("storage.workspace_root must be a writable directory")
	}
	if !filepath.IsAbs(c.DataDir) {
		c.DataDir = filepath.Join(baseDir, c.DataDir)
	}
	if err = os.MkdirAll(c.DataDir, 0700); err != nil {
		return c, errors.New("storage.data_dir must be a writable directory")
	}
	if raw.OMP.MigrationExtension {
		path, err := prepareMigrationExtension(c.DataDir)
		if err != nil {
			return c, errors.New("omp.migration_extension: cannot prepare bundled Extension in storage.data_dir")
		}
		for i := range c.OMPArgs {
			c.OMPArgs[i] = append(c.OMPArgs[i], "-e", path)
		}
	}
	if c.Sub2API.Extension {
		path, err := prepareSub2apiExtension(c.DataDir)
		if err != nil {
			return c, errors.New("sub2api.extension: cannot prepare bundled Extension in storage.data_dir")
		}
		for i := range c.OMPArgs {
			c.OMPArgs[i] = append(c.OMPArgs[i], "-e", path)
		}
	}
	c.OMPArgsFingerprint = fingerprintOMPArgs(argSources, c.OMPArgs)
	return c, nil
}

func ompArgSources(value any) ([]string, error) {
	switch value := value.(type) {
	case string:
		return []string{value}, nil
	case []string:
		if len(value) == 0 {
			return []string{""}, nil
		}
		return value, nil
	case []any:
		if len(value) == 0 {
			return []string{""}, nil
		}
		sources := make([]string, len(value))
		for i, entry := range value {
			source, ok := entry.(string)
			if !ok {
				return nil, errors.New("omp.args must be a string or an array of strings")
			}
			sources[i] = source
		}
		return sources, nil
	default:
		return nil, errors.New("omp.args must be a string or an array of strings")
	}
}

func fingerprintOMPArgs(sources []string, presets [][]string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("omp-args-fingerprint\x00v1"))
	writeCount := func(count int) {
		var encoded [8]byte
		binary.BigEndian.PutUint64(encoded[:], uint64(count))
		_, _ = h.Write(encoded[:])
	}
	writeString := func(value string) {
		writeCount(len(value))
		_, _ = h.Write([]byte(value))
	}
	writeCount(len(sources))
	for i, source := range sources {
		writeString(source)
		writeCount(len(presets[i]))
		for _, arg := range presets[i] {
			writeString(arg)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ProgressMessagesDisabled reports whether progress Send/Edit messages are
// suppressed: "off" hides typing too, "typing-only" keeps only typing.
func (c Config) ProgressMessagesDisabled() bool {
	return c.ProgressMode == "off" || c.ProgressMode == "typing-only"
}

func (c Config) Authorized(user, chat int64) bool {
	return contains(c.AllowedUsers, user) && contains(c.AllowedChats, chat)
}

func contains(xs []int64, x int64) bool {
	for _, v := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func integers(values []any, field string) ([]int64, error) {
	result := make([]int64, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok {
			expanded, err := expand(text)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", field, err)
			}
			for item := range strings.SplitSeq(expanded, ",") {
				n, err := strconv.ParseInt(strings.TrimSpace(item), 10, 64)
				if err != nil {
					return nil, fmt.Errorf("%s must contain decimal IDs separated by commas, without empty entries", field)
				}
				result = append(result, n)
			}
			continue
		}
		n, err := integer(value, field)
		if err != nil {
			return nil, err
		}
		result = append(result, n)
	}
	return result, nil
}

func integer(value any, field string) (int64, error) {
	switch value := value.(type) {
	case int64:
		return value, nil
	case string:
		expanded, err := expand(value)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", field, err)
		}
		n, err := strconv.ParseInt(expanded, 10, 64)
		if err == nil {
			return n, nil
		}
	}
	return 0, fmt.Errorf("%s must contain an integer or a decimal integer string", field)
}

func parseIdleTimeout(value, field string) (time.Duration, error) {
	value, err := expand(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", field, err)
	}
	value = strings.TrimSpace(value)
	if value == "" || value == "0" || strings.EqualFold(value, "disabled") {
		return 0, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("%s must be 0, disabled, or a positive Go duration", field)
	}
	return duration, nil
}

// Expand only parsed values, once, so environment contents cannot inject TOML.
func expand(value string) (string, error) {
	if !strings.Contains(value, "$") {
		return value, nil
	}
	var result strings.Builder
	for i := 0; i < len(value); {
		if value[i] != '$' {
			result.WriteByte(value[i])
			i++
			continue
		}
		i++
		if i < len(value) && value[i] == '$' {
			result.WriteByte('$')
			i++
			continue
		}
		braced := i < len(value) && value[i] == '{'
		if braced {
			i++
		}
		start := i
		if i >= len(value) || !envNameStart(value[i]) {
			return "", errors.New("invalid environment reference; use $VAR, ${VAR} or $$")
		}
		for i < len(value) && (envNameStart(value[i]) || value[i] >= '0' && value[i] <= '9') {
			i++
		}
		name := value[start:i]
		if braced {
			if i >= len(value) || value[i] != '}' {
				return "", errors.New("invalid environment reference; expected closing brace")
			}
			i++
		}
		replacement, ok := os.LookupEnv(name)
		if !ok {
			return "", fmt.Errorf("environment variable %s is not set", name)
		}
		result.WriteString(replacement)
	}
	return result.String(), nil
}

func envNameStart(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
