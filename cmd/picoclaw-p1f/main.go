//go:build p1f_minimal

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/sipeed/picoclaw/internal/p1fws"
)

const version = "p1f-minimal-5"

const (
	modelModeOpenAICompatible = "openai_compatible"
	modelModeDisabled         = "disabled"
	disabledPingReply         = "P1F online"
	disabledModelReply        = "飞书连接正常；模型尚未配置。"
	actionDirectivePrefix     = "P1F_ACTION:"
	actionProtocolVersion     = 1
	defaultHWServiceSocket    = "/var/run/p1f-hwsvc.sock"
	defaultActionTimeoutMS    = 15000
	minActionTimeoutMS        = 1000
	maxActionTimeoutMS        = 30000
	maxHWServiceResponseBytes = 16 * 1024
)

type secret string

const (
	maxSecretFileBytes        = 64 * 1024
	maxConfigFileBytes        = 256 * 1024
	maxSystemPromptBytes      = 32 * 1024
	maxThinkingTextBytes      = 512
	maxReactionEmojiBytes     = 64
	maxCustomHeaders          = 32
	maxCustomHeaderSpecBytes  = 32 * 1024
	maxCustomHeaderValueBytes = 64 * 1024
	maxRuntimeContextBytes    = 4 * 1024
)

func (s secret) load() (string, error) {
	value := strings.TrimSpace(string(s))
	if value == "" {
		return "", nil
	}
	if strings.HasPrefix(value, "file-env://") {
		path, err := resolveFileEnvSecretPath(strings.TrimPrefix(value, "file-env://"))
		if err != nil {
			return "", err
		}
		return readFileEnvSecret(path)
	}
	if strings.HasPrefix(value, "file://") {
		path := strings.TrimPrefix(value, "file://")
		if err := validateCanonicalAbsolutePath(path); err != nil {
			return "", fmt.Errorf("invalid file secret reference: %w", err)
		}
		return readSecretFile(path)
	}
	if strings.HasPrefix(value, "env://") {
		return "", errors.New("env secret references are disabled; use file:// or file-env://")
	}
	return "", errors.New("plain-text secret values are disabled; use file:// or file-env://")
}

func validEnvironmentName(name string) bool {
	if name == "" {
		return false
	}
	for index, value := range []byte(name) {
		if (value >= 'a' && value <= 'z') || (value >= 'A' && value <= 'Z') || value == '_' {
			continue
		}
		if index > 0 && value >= '0' && value <= '9' {
			continue
		}
		return false
	}
	return true
}

func validateCanonicalAbsolutePath(path string) error {
	if path == "" {
		return errors.New("path is empty")
	}
	if !filepath.IsAbs(path) {
		return errors.New("path is not absolute")
	}
	if filepath.Clean(path) != path {
		return errors.New("path is not canonical")
	}
	return nil
}

type fileEnvSecretPath struct {
	base       string
	components []string
}

func resolveFileEnvSecretPath(spec string) (fileEnvSecretPath, error) {
	name, relative, found := strings.Cut(spec, "/")
	if !found || !validEnvironmentName(name) || relative == "" {
		return fileEnvSecretPath{}, errors.New("invalid file-env secret reference")
	}
	base, found := os.LookupEnv(name)
	if !found || base == "" {
		return fileEnvSecretPath{}, fmt.Errorf("environment variable %s is empty", name)
	}
	if err := validateCanonicalAbsolutePath(base); err != nil {
		return fileEnvSecretPath{}, fmt.Errorf("environment variable %s does not contain a canonical absolute path", name)
	}
	if filepath.IsAbs(relative) || filepath.Clean(relative) != relative {
		return fileEnvSecretPath{}, errors.New("file-env secret relative path is not canonical")
	}
	components := strings.Split(relative, string(filepath.Separator))
	for _, component := range components {
		if component == "" || component == "." || component == ".." {
			return fileEnvSecretPath{}, errors.New("file-env secret relative path is not canonical")
		}
	}
	return fileEnvSecretPath{base: base, components: components}, nil
}

func resolveRuntimePath(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if !strings.HasPrefix(value, "env://") {
		return value, nil
	}
	name := strings.TrimPrefix(value, "env://")
	if !validEnvironmentName(name) {
		return "", errors.New("invalid environment path reference")
	}
	resolved, found := os.LookupEnv(name)
	if !found || resolved == "" {
		return "", fmt.Errorf("environment variable %s is empty", name)
	}
	return resolved, nil
}

func validateSecretParentChain(path string) error {
	for directory := filepath.Dir(path); ; directory = filepath.Dir(directory) {
		info, err := os.Lstat(directory)
		if err != nil {
			return fmt.Errorf("inspect secret parent directory: %w", err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return errors.New("secret parent path is not a real directory")
		}
		if info.Mode().Perm()&0o022 != 0 {
			return errors.New("secret parent directory is group or world writable")
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return nil
		}
	}
}

func validateSecretFileInfo(info os.FileInfo) (*syscall.Stat_t, error) {
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, errors.New("secret path is not a regular file")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("secret file metadata is unavailable")
	}
	if err := validateSecretStat(stat); err != nil {
		return nil, err
	}
	return stat, nil
}

func validateSecretStat(stat *syscall.Stat_t) error {
	return validateSecretStatOwner(stat, uint32(os.Geteuid()))
}

func validateSecretStatOwner(stat *syscall.Stat_t, owner uint32) error {
	if stat.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return errors.New("secret path is not a regular file")
	}
	if stat.Nlink != 1 {
		return errors.New("secret file must have exactly one hard link")
	}
	if stat.Uid != owner {
		return errors.New("secret file owner does not match the trusted owner")
	}
	if os.FileMode(stat.Mode).Perm()&^os.FileMode(0o600) != 0 {
		return errors.New("secret file permissions are broader than 0600")
	}
	if stat.Size < 0 || stat.Size > maxSecretFileBytes {
		return errors.New("secret file exceeds the byte limit")
	}
	return nil
}

func validateTrustedSecretDirectory(stat *syscall.Stat_t, owner *uint32) error {
	if stat.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return errors.New("file-env secret path component is not a real directory")
	}
	if os.FileMode(stat.Mode).Perm()&0o022 != 0 {
		return errors.New("file-env secret directory is group or world writable")
	}
	if owner == nil {
		return nil
	}
	if stat.Uid != *owner {
		return errors.New("file-env secret directory owner mismatch")
	}
	return nil
}

func sameTrustedDirectoryMetadata(left, right *syscall.Stat_t) bool {
	return left.Dev == right.Dev && left.Ino == right.Ino && left.Mode == right.Mode &&
		left.Uid == right.Uid && left.Gid == right.Gid && left.Ctim == right.Ctim
}

func readFileEnvSecret(path fileEnvSecretPath) (string, error) {
	return readFileEnvSecretAfterBaseOpen(path, nil)
}

func readFileEnvSecretAfterBaseOpen(path fileEnvSecretPath, afterBaseOpen func()) (string, error) {
	baseFD, err := syscall.Open(path.base,
		syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("open file-env secret base securely: %w", err)
	}
	directoryFDs := []int{baseFD}
	directoryStats := make([]syscall.Stat_t, 0, len(path.components))
	defer func() {
		for index := len(directoryFDs) - 1; index >= 0; index-- {
			syscall.Close(directoryFDs[index])
		}
	}()

	var baseStat syscall.Stat_t
	if err := syscall.Fstat(baseFD, &baseStat); err != nil {
		return "", fmt.Errorf("inspect file-env secret base: %w", err)
	}
	if err := validateTrustedSecretDirectory(&baseStat, nil); err != nil {
		return "", err
	}
	owner := baseStat.Uid
	directoryStats = append(directoryStats, baseStat)
	if afterBaseOpen != nil {
		afterBaseOpen()
	}
	parentFD := baseFD
	for _, component := range path.components[:len(path.components)-1] {
		fd, err := syscall.Openat(parentFD, component,
			syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			return "", fmt.Errorf("open file-env secret directory securely: %w", err)
		}
		directoryFDs = append(directoryFDs, fd)
		var stat syscall.Stat_t
		if err := syscall.Fstat(fd, &stat); err != nil {
			return "", fmt.Errorf("inspect file-env secret directory: %w", err)
		}
		if err := validateTrustedSecretDirectory(&stat, &owner); err != nil {
			return "", err
		}
		directoryStats = append(directoryStats, stat)
		parentFD = fd
	}

	fileFD, err := syscall.Openat(parentFD, path.components[len(path.components)-1],
		syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", fmt.Errorf("open file-env secret securely: %w", err)
	}
	file := os.NewFile(uintptr(fileFD), "file-env-secret")
	if file == nil {
		syscall.Close(fileFD)
		return "", errors.New("open file-env secret securely: invalid file descriptor")
	}
	defer file.Close()

	var opened syscall.Stat_t
	if err := syscall.Fstat(fileFD, &opened); err != nil {
		return "", fmt.Errorf("inspect file-env secret: %w", err)
	}
	if err := validateSecretStatOwner(&opened, owner); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("read file-env secret: %w", err)
	}
	var after syscall.Stat_t
	if err := syscall.Fstat(fileFD, &after); err != nil {
		return "", fmt.Errorf("reinspect file-env secret: %w", err)
	}
	if err := validateSecretStatOwner(&after, owner); err != nil {
		return "", err
	}
	if !sameSecretMetadata(&opened, &after) || int64(len(data)) != after.Size {
		return "", errors.New("file-env secret changed while it was being read")
	}
	for index, fd := range directoryFDs {
		var afterDirectory syscall.Stat_t
		if err := syscall.Fstat(fd, &afterDirectory); err != nil {
			return "", fmt.Errorf("reinspect file-env secret directory: %w", err)
		}
		if !sameTrustedDirectoryMetadata(&directoryStats[index], &afterDirectory) {
			return "", errors.New("file-env secret directory changed while it was being read")
		}
	}
	return parseSecretFile(data)
}

func sameSecretIdentity(left, right *syscall.Stat_t) bool {
	return left.Dev == right.Dev && left.Ino == right.Ino
}

func sameSecretMetadata(left, right *syscall.Stat_t) bool {
	return sameSecretIdentity(left, right) &&
		left.Mode == right.Mode && left.Nlink == right.Nlink &&
		left.Uid == right.Uid && left.Gid == right.Gid && left.Size == right.Size &&
		left.Mtim == right.Mtim && left.Ctim == right.Ctim
}

func parseSecretFile(data []byte) (string, error) {
	if len(data) > maxSecretFileBytes {
		return "", errors.New("secret file exceeds the byte limit")
	}
	if !utf8.Valid(data) {
		return "", errors.New("secret file is not valid UTF-8")
	}
	if bytes.HasSuffix(data, []byte("\r\n")) {
		data = data[:len(data)-2]
	} else if bytes.HasSuffix(data, []byte("\n")) {
		data = data[:len(data)-1]
	}
	for _, value := range string(data) {
		if unicode.IsControl(value) {
			return "", errors.New("secret file contains a disallowed control character")
		}
	}
	return string(data), nil
}

func readSecretFile(path string) (string, error) {
	if err := validateSecretParentChain(path); err != nil {
		return "", err
	}
	before, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("inspect secret file: %w", err)
	}
	return readSecretFileAfterLstat(path, before)
}

func readSecretFileAfterLstat(path string, before os.FileInfo) (string, error) {
	beforeStat, err := validateSecretFileInfo(before)
	if err != nil {
		return "", err
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", fmt.Errorf("open secret file securely: %w", err)
	}
	file := os.NewFile(uintptr(fd), "secret-file")
	if file == nil {
		syscall.Close(fd)
		return "", errors.New("open secret file securely: invalid file descriptor")
	}
	defer file.Close()

	var opened syscall.Stat_t
	if err := syscall.Fstat(fd, &opened); err != nil {
		return "", fmt.Errorf("inspect opened secret file: %w", err)
	}
	if err := validateSecretStat(&opened); err != nil {
		return "", err
	}
	if !sameSecretMetadata(beforeStat, &opened) {
		return "", errors.New("secret file changed while it was being opened")
	}

	data, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("read secret file: %w", err)
	}
	var after syscall.Stat_t
	if err := syscall.Fstat(fd, &after); err != nil {
		return "", fmt.Errorf("reinspect opened secret file: %w", err)
	}
	if err := validateSecretStat(&after); err != nil {
		return "", err
	}
	if !sameSecretMetadata(&opened, &after) || int64(len(data)) != after.Size {
		return "", errors.New("secret file changed while it was being read")
	}
	finalInfo, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("reinspect secret file: %w", err)
	}
	finalStat, err := validateSecretFileInfo(finalInfo)
	if err != nil {
		return "", err
	}
	if !sameSecretMetadata(&after, finalStat) {
		return "", errors.New("secret file path changed while it was being read")
	}
	if err := validateSecretParentChain(path); err != nil {
		return "", err
	}
	return parseSecretFile(data)
}

type config struct {
	Feishu struct {
		AppID             string `json:"app_id"`
		AppSecret         secret `json:"app_secret"`
		VerificationToken secret `json:"verification_token"`
		EncryptKey        secret `json:"encrypt_key"`
		ThinkingText      string `json:"thinking_text"`
		ReactionEmoji     string `json:"reaction_emoji"`
		IsLark            bool   `json:"is_lark"`
	} `json:"feishu"`
	Model struct {
		Mode               string            `json:"mode"`
		APIBase            string            `json:"api_base"`
		APIKey             secret            `json:"api_key"`
		Name               string            `json:"name"`
		SystemPrompt       string            `json:"system_prompt"`
		TimeoutSecs        int               `json:"timeout_secs"`
		MaxTokens          int               `json:"max_tokens"`
		Temperature        float64           `json:"temperature"`
		Stream             bool              `json:"stream"`
		StreamUpdateMillis int               `json:"stream_update_millis"`
		CustomHeaders      map[string]secret `json:"custom_headers"`
	} `json:"model"`
	Runtime struct {
		MaxContextRounds int      `json:"max_context_rounds"`
		StateDir         string   `json:"state_dir"`
		NTPServers       []string `json:"ntp_servers"`
		CABundle         string   `json:"ca_bundle"`
	} `json:"runtime"`
	Hardware struct {
		SocketPath          string `json:"socket_path"`
		ActionTimeoutMillis int    `json:"action_timeout_millis"`
	} `json:"hardware"`
	Companion struct {
		Enabled                 bool   `json:"enabled"`
		PollIntervalMillis      int    `json:"poll_interval_millis"`
		GreetingCooldownSeconds int    `json:"greeting_cooldown_seconds"`
		GreetingText            string `json:"greeting_text"`
		ControlSocketPath       string `json:"control_socket_path"`
		Voice                   struct {
			Enabled                  bool   `json:"enabled"`
			CueBinary                string `json:"cue_binary"`
			CaptureBinary            string `json:"capture_binary"`
			KWSBinary                string `json:"kws_binary"`
			CapturePath              string `json:"capture_path"`
			KWSModelPath             string `json:"kws_model_path"`
			KWSUnitsPath             string `json:"kws_units_path"`
			KWSKeywordsPath          string `json:"kws_keywords_path"`
			WakePhrase               string `json:"wake_phrase"`
			TranscriptionModel       string `json:"transcription_model"`
			CueTimeoutSeconds        int    `json:"cue_timeout_seconds"`
			TTSModel                 string `json:"tts_model"`
			TTSVoice                 string `json:"tts_voice"`
			TTSTimeoutSeconds        int    `json:"tts_timeout_seconds"`
			CaptureTimeoutSecs       int    `json:"capture_timeout_seconds"`
			KWSTimeoutSeconds        int    `json:"kws_timeout_seconds"`
			IdlePollMillis           int    `json:"idle_poll_millis"`
			ListenIntervalSeconds    int    `json:"listen_interval_seconds"`
			FailureBackoffSeconds    int    `json:"failure_backoff_seconds"`
			MaxFailureBackoffSeconds int    `json:"max_failure_backoff_seconds"`
		} `json:"voice"`
	} `json:"companion"`
}

func normalizeHardwareConfig(cfg *config) error {
	if cfg.Hardware.SocketPath == "" {
		cfg.Hardware.SocketPath = defaultHWServiceSocket
	}
	if err := validateCanonicalAbsolutePath(cfg.Hardware.SocketPath); err != nil {
		return fmt.Errorf("invalid hardware socket_path: %w", err)
	}
	if len(cfg.Hardware.SocketPath) >= 104 {
		return errors.New("hardware socket_path is too long")
	}
	if cfg.Hardware.ActionTimeoutMillis <= 0 {
		cfg.Hardware.ActionTimeoutMillis = defaultActionTimeoutMS
	}
	if cfg.Hardware.ActionTimeoutMillis < minActionTimeoutMS ||
		cfg.Hardware.ActionTimeoutMillis > maxActionTimeoutMS {
		return fmt.Errorf("hardware action_timeout_millis must be between %d and %d",
			minActionTimeoutMS, maxActionTimeoutMS)
	}
	return nil
}

func normalizeCompanionConfig(cfg *config) error {
	if !cfg.Companion.Enabled {
		return normalizeCompanionVoiceConfig(cfg)
	}
	if cfg.Runtime.StateDir == "" {
		return errors.New("companion mode requires runtime state_dir")
	}
	if cfg.Companion.PollIntervalMillis == 0 {
		cfg.Companion.PollIntervalMillis = 1000
	}
	if cfg.Companion.PollIntervalMillis < 250 ||
		cfg.Companion.PollIntervalMillis > 60000 {
		return errors.New("companion poll_interval_millis must be between 250 and 60000")
	}
	if cfg.Companion.GreetingCooldownSeconds == 0 {
		cfg.Companion.GreetingCooldownSeconds = 300
	}
	if cfg.Companion.GreetingCooldownSeconds < 1 ||
		cfg.Companion.GreetingCooldownSeconds > 86400 {
		return errors.New("companion greeting_cooldown_seconds must be between 1 and 86400")
	}
	cfg.Companion.GreetingText = strings.TrimSpace(cfg.Companion.GreetingText)
	if cfg.Companion.GreetingText == "" {
		cfg.Companion.GreetingText = defaultCompanionGreetingText
	}
	if !utf8.ValidString(cfg.Companion.GreetingText) ||
		len(cfg.Companion.GreetingText) > maxSpeechTextBytes ||
		utf8.RuneCountInString(cfg.Companion.GreetingText) > maxSpeechTextRunes {
		return errors.New("companion greeting_text is invalid or too long")
	}
	if cfg.Companion.ControlSocketPath == "" {
		cfg.Companion.ControlSocketPath = defaultCompanionControlSocket
	}
	if err := validateCanonicalAbsolutePath(cfg.Companion.ControlSocketPath); err != nil {
		return fmt.Errorf("invalid companion control_socket_path: %w", err)
	}
	if len(cfg.Companion.ControlSocketPath) >= 104 {
		return errors.New("companion control_socket_path is too long")
	}
	if err := normalizeCompanionVoiceConfig(cfg); err != nil {
		return err
	}
	return nil
}

func normalizeModelMode(value string) (string, error) {
	switch strings.TrimSpace(value) {
	case "", modelModeOpenAICompatible:
		return modelModeOpenAICompatible, nil
	case modelModeDisabled:
		return modelModeDisabled, nil
	default:
		return "", fmt.Errorf("unsupported model mode %q", value)
	}
}

func loadConfig(path string) (*config, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, maxConfigFileBytes+1))
	closeErr := file.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if len(data) > maxConfigFileBytes {
		return nil, fmt.Errorf("configuration file exceeds %d bytes", maxConfigFileBytes)
	}
	var cfg config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	modelMode, err := normalizeModelMode(cfg.Model.Mode)
	if err != nil {
		return nil, err
	}
	cfg.Model.Mode = modelMode
	if len(cfg.Model.SystemPrompt) > maxSystemPromptBytes {
		return nil, fmt.Errorf("model system_prompt exceeds %d bytes", maxSystemPromptBytes)
	}
	if len(cfg.Model.CustomHeaders) > maxCustomHeaders {
		return nil, fmt.Errorf("model custom_headers exceeds %d entries", maxCustomHeaders)
	}
	headerSpecBytes := 0
	for key, value := range cfg.Model.CustomHeaders {
		headerSpecBytes += len(key) + len(value)
		if headerSpecBytes > maxCustomHeaderSpecBytes {
			return nil, fmt.Errorf("model custom_headers exceeds %d total bytes", maxCustomHeaderSpecBytes)
		}
	}
	if cfg.Runtime.StateDir != "" {
		resolved, err := resolveRuntimePath(cfg.Runtime.StateDir)
		if err != nil {
			return nil, fmt.Errorf("resolve runtime state_dir: %w", err)
		}
		cfg.Runtime.StateDir = resolved
	}
	if cfg.Runtime.CABundle != "" {
		resolved, err := resolveRuntimePath(cfg.Runtime.CABundle)
		if err != nil {
			return nil, fmt.Errorf("resolve runtime ca_bundle: %w", err)
		}
		cfg.Runtime.CABundle = resolved
	}
	if cfg.Feishu.AppID == "" || cfg.Feishu.AppSecret == "" {
		return nil, errors.New("feishu app_id and app_secret are required")
	}
	if cfg.Feishu.EncryptKey != "" {
		return nil, errors.New("feishu encrypt_key must be empty in the P1F minimal runtime")
	}
	if len(cfg.Feishu.ThinkingText) > maxThinkingTextBytes {
		return nil, fmt.Errorf("feishu thinking_text exceeds %d bytes", maxThinkingTextBytes)
	}
	if len(cfg.Feishu.ReactionEmoji) > maxReactionEmojiBytes {
		return nil, fmt.Errorf("feishu reaction_emoji exceeds %d bytes", maxReactionEmojiBytes)
	}
	if cfg.Feishu.ThinkingText == "" {
		cfg.Feishu.ThinkingText = "👀 已读，正在思考…"
	}
	if cfg.Feishu.ReactionEmoji == "" {
		cfg.Feishu.ReactionEmoji = "THUMBSUP"
	}
	if cfg.Model.Mode == modelModeOpenAICompatible &&
		(cfg.Model.APIBase == "" || cfg.Model.Name == "" || cfg.Model.APIKey == "") {
		return nil, errors.New("model api_base, name and api_key are required")
	}
	if cfg.Model.TimeoutSecs <= 0 {
		cfg.Model.TimeoutSecs = 60
	}
	if cfg.Model.TimeoutSecs > 300 {
		cfg.Model.TimeoutSecs = 300
	}
	if cfg.Model.MaxTokens <= 0 {
		cfg.Model.MaxTokens = 2048
	}
	if cfg.Model.MaxTokens > 4096 {
		cfg.Model.MaxTokens = 4096
	}
	if cfg.Model.StreamUpdateMillis <= 0 {
		cfg.Model.StreamUpdateMillis = 1000
	}
	if cfg.Model.StreamUpdateMillis < 500 {
		cfg.Model.StreamUpdateMillis = 500
	}
	if cfg.Model.StreamUpdateMillis > 5000 {
		cfg.Model.StreamUpdateMillis = 5000
	}
	if cfg.Runtime.MaxContextRounds <= 0 {
		cfg.Runtime.MaxContextRounds = 8
	}
	if cfg.Runtime.MaxContextRounds > 8 {
		cfg.Runtime.MaxContextRounds = 8
	}
	if len(cfg.Runtime.NTPServers) == 0 {
		cfg.Runtime.NTPServers = []string{"ntp.aliyun.com", "time.cloudflare.com", "pool.ntp.org"}
	}
	if err := normalizeHardwareConfig(&cfg); err != nil {
		return nil, err
	}
	if err := normalizeCompanionConfig(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

const ntpEpochOffset = 2208988800

func ntpUnixTime(packet []byte) (time.Time, error) {
	if len(packet) < 48 {
		return time.Time{}, errors.New("short NTP response")
	}
	seconds := binary.BigEndian.Uint32(packet[40:44])
	fraction := binary.BigEndian.Uint32(packet[44:48])
	if seconds < ntpEpochOffset {
		return time.Time{}, errors.New("invalid NTP timestamp")
	}
	nanoseconds := (uint64(fraction) * 1000000000) >> 32
	return time.Unix(int64(seconds-ntpEpochOffset), int64(nanoseconds)), nil
}

func syncClock(servers []string) error {
	if time.Now().Year() >= 2025 {
		return nil
	}
	var lastErr error
	for _, server := range servers {
		conn, err := net.DialTimeout("udp", net.JoinHostPort(server, "123"), 3*time.Second)
		if err != nil {
			lastErr = err
			continue
		}
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		packet := make([]byte, 48)
		packet[0] = 0x23
		if _, err = conn.Write(packet); err == nil {
			_, err = io.ReadFull(conn, packet)
		}
		conn.Close()
		if err != nil {
			lastErr = err
			continue
		}
		current, err := ntpUnixTime(packet)
		if err != nil {
			lastErr = err
			continue
		}
		tv := syscall.NsecToTimeval(current.UnixNano())
		if err := syscall.Settimeofday(&tv); err != nil {
			return fmt.Errorf("set system clock: %w", err)
		}
		log.Printf("system clock synchronized from %s", server)
		return nil
	}
	return fmt.Errorf("NTP synchronization failed: %w", lastErr)
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type sessionStore struct {
	mu               sync.Mutex
	maxRounds        int
	maxSessions      int
	maxHistoryBytes  int
	usedHistoryBytes int
	sequence         uint64
	sessions         map[string]*sessionHistory
}

type sessionHistory struct {
	messages  []chatMessage
	textBytes int
	lastUsed  uint64
	inUse     int
}

func newSessionStore(maxRounds int) *sessionStore {
	return newSessionStoreWithLimit(maxRounds, maxSessionHistories)
}

func newSessionStoreWithLimit(maxRounds, maxSessions int) *sessionStore {
	return newSessionStoreWithLimits(maxRounds, maxSessions, maxHistoryTextBytes)
}

func newSessionStoreWithLimits(maxRounds, maxSessions, maxHistoryBytes int) *sessionStore {
	return &sessionStore{
		maxRounds: maxRounds, maxSessions: maxSessions, maxHistoryBytes: maxHistoryBytes,
		sessions: make(map[string]*sessionHistory),
	}
}

func (s *sessionStore) touchLocked(history *sessionHistory) {
	s.sequence++
	history.lastUsed = s.sequence
}

func (s *sessionStore) evictLRUIdleLocked(excludeKey string) bool {
	victimKey := ""
	var victimSequence uint64
	for key, history := range s.sessions {
		if key == excludeKey || history.inUse != 0 ||
			(victimKey != "" && history.lastUsed >= victimSequence) {
			continue
		}
		victimKey = key
		victimSequence = history.lastUsed
	}
	if victimKey == "" {
		return false
	}
	s.usedHistoryBytes -= s.sessions[victimKey].textBytes
	delete(s.sessions, victimKey)
	return true
}

func (s *sessionStore) makeRoomLocked() bool {
	for len(s.sessions) >= s.maxSessions {
		if !s.evictLRUIdleLocked("") {
			return false
		}
	}
	return true
}

func (s *sessionStore) begin(key, systemPrompt, userText string) ([]chatMessage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	history := s.sessions[key]
	if history == nil {
		if !s.makeRoomLocked() {
			return nil, false
		}
		history = &sessionHistory{}
		s.sessions[key] = history
	}
	history.inUse++
	s.touchLocked(history)
	result := make([]chatMessage, 0, len(history.messages)+2)
	if systemPrompt != "" {
		result = append(result, chatMessage{Role: "system", Content: systemPrompt})
	}
	result = append(result, history.messages...)
	result = append(result, chatMessage{Role: "user", Content: userText})
	return result, true
}

func boundedHistoryText(value string) string {
	if len(value) <= maxStoredTextBytes {
		return value
	}
	end := maxStoredTextBytes
	for end > 0 && !utf8.ValidString(value[:end]) {
		end--
	}
	return value[:end]
}

func chatMessagesTextBytes(messages []chatMessage) int {
	total := 0
	for _, message := range messages {
		total += len(message.Content)
	}
	return total
}

func (s *sessionStore) commitLocked(key string, history *sessionHistory, userText, assistantText string) bool {
	userText = boundedHistoryText(userText)
	assistantText = boundedHistoryText(assistantText)
	retained := history.messages
	retainedBytes := history.textBytes
	maxMessages := s.maxRounds * 2
	if remove := len(retained) + 2 - maxMessages; remove > 0 {
		retainedBytes -= chatMessagesTextBytes(retained[:remove])
		retained = retained[remove:]
	}
	newBytes := retainedBytes + len(userText) + len(assistantText)
	projectedBytes := s.usedHistoryBytes - history.textBytes + newBytes
	neededBytes := projectedBytes - s.maxHistoryBytes
	if neededBytes > 0 {
		evictableBytes := 0
		for candidateKey, candidate := range s.sessions {
			if candidateKey != key && candidate.inUse == 0 {
				evictableBytes += candidate.textBytes
			}
		}
		if evictableBytes < neededBytes {
			return false
		}
	}
	for projectedBytes > s.maxHistoryBytes {
		if !s.evictLRUIdleLocked(key) {
			return false
		}
		projectedBytes = s.usedHistoryBytes - history.textBytes + newBytes
	}

	messages := make([]chatMessage, 0, len(retained)+2)
	messages = append(messages, retained...)
	messages = append(messages,
		chatMessage{Role: "user", Content: userText},
		chatMessage{Role: "assistant", Content: assistantText})
	s.usedHistoryBytes = projectedBytes
	history.messages = messages
	history.textBytes = newBytes
	return true
}

func (s *sessionStore) finish(key, userText, assistantText string, persist bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	history := s.sessions[key]
	if history == nil || history.inUse == 0 {
		return
	}
	if persist {
		s.commitLocked(key, history, userText, assistantText)
	}
	history.inUse--
	s.touchLocked(history)
	if history.inUse == 0 && len(history.messages) == 0 {
		delete(s.sessions, key)
	}
}

type sessionExecutor struct {
	mu               sync.Mutex
	queues           map[string][]sessionTask
	running          map[string]bool
	tokens           chan struct{}
	maxTaskTextBytes int
	taskTextBytes    int
	stopped          bool
	wg               sync.WaitGroup
}

type sessionTask struct {
	text    string
	prepare func(string)
	run     func(string)
}

const (
	maxPendingTasksPerSession  = 8
	maxActiveSessions          = 16
	maxSessionHistories        = 16
	maxConcurrentAnswers       = 4
	messageDedupeMaxEntries    = 256
	messageDedupeTTL           = 30 * time.Minute
	maxIncomingTextBytes       = 16 * 1024
	maxStoredTextBytes         = 16 * 1024
	maxHistoryTextBytes        = 512 * 1024
	maxPendingTaskTextBytes    = 256 * 1024
	maxModelResponseBytes      = 256 * 1024
	maxFinalTextBytes          = 16 * 1024
	outboxVersion              = 1
	outboxDirectoryName        = "picoclaw-p1f-outbox"
	maxOutboxEntries           = 16
	maxOutboxBytes             = 192 * 1024
	maxOutboxEntryBytes        = 64 * 1024
	maxPersistentOutboxBytes   = 128 * 1024 // stable state; peak reserves one atomic replacement
	maxPeakOutboxBytes         = maxPersistentOutboxBytes + maxOutboxEntryBytes
	maxOutboxIDBytes           = 512
	activeRequestTTL           = 2 * time.Minute
	deliveredTombstoneTTL      = 24 * time.Hour
	maxDeliveredEntries        = 64
	maxDeliveredBytes          = 32 * 1024
	maxDeliveredTombstoneBytes = 2 * 1024
)

var (
	errModelResponseTooLarge = errors.New("model response exceeds byte limit")
	errModelReplyTooLarge    = errors.New("model reply exceeds byte limit")
	errFinalTextTooLarge     = errors.New("final text exceeds byte limit")
	errOutboxFull            = errors.New("outbox capacity reached")
	errDeliveredFull         = errors.New("delivered tombstone capacity reached")
	errOutboxStorageFull     = errors.New("outbox persistent storage capacity reached")
)

func newSessionExecutor() *sessionExecutor {
	return newSessionExecutorWithBudget(maxPendingTaskTextBytes)
}

func newSessionExecutorWithBudget(maxTaskTextBytes int) *sessionExecutor {
	return &sessionExecutor{
		queues: make(map[string][]sessionTask), running: make(map[string]bool),
		tokens: make(chan struct{}, maxConcurrentAnswers), maxTaskTextBytes: maxTaskTextBytes,
	}
}

func (e *sessionExecutor) submit(key string, task func()) bool {
	return e.submitPrepared(key, nil, task)
}

func (e *sessionExecutor) submitPrepared(key string, prepare, task func()) bool {
	var prepared func(string)
	if prepare != nil {
		prepared = func(string) { prepare() }
	}
	return e.submitPreparedText(key, "", prepared, func(string) { task() })
}

func (e *sessionExecutor) submitPreparedText(
	key, taskText string,
	prepare func(string),
	task func(string),
) bool {
	e.mu.Lock()
	if e.stopped {
		e.mu.Unlock()
		return false
	}
	if len(e.queues[key]) >= maxPendingTasksPerSession {
		e.mu.Unlock()
		return false
	}
	if !e.running[key] && len(e.running) >= maxActiveSessions {
		e.mu.Unlock()
		return false
	}
	textBytes := len(taskText)
	if textBytes > e.maxTaskTextBytes-e.taskTextBytes {
		e.mu.Unlock()
		return false
	}
	e.taskTextBytes += textBytes
	e.queues[key] = append(e.queues[key], sessionTask{text: taskText, prepare: prepare, run: task})
	if e.running[key] {
		e.mu.Unlock()
		return true
	}
	e.running[key] = true
	e.wg.Add(1)
	e.mu.Unlock()
	go e.run(key)
	return true
}

func (e *sessionExecutor) releaseTaskText(textBytes int) {
	e.mu.Lock()
	e.taskTextBytes -= textBytes
	e.mu.Unlock()
}

func (e *sessionExecutor) pendingTaskTextBytes() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.taskTextBytes
}

func (e *sessionExecutor) run(key string) {
	defer e.wg.Done()
	for {
		e.mu.Lock()
		queue := e.queues[key]
		if len(queue) == 0 {
			delete(e.queues, key)
			delete(e.running, key)
			e.mu.Unlock()
			return
		}
		task := queue[0]
		queue[0] = sessionTask{}
		e.queues[key] = queue[1:]
		e.mu.Unlock()
		func() {
			defer e.releaseTaskText(len(task.text))
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Printf("session %q task panic: %v", key, recovered)
				}
			}()
			if task.prepare != nil {
				task.prepare(task.text)
			}
			e.tokens <- struct{}{}
			defer func() { <-e.tokens }()
			task.run(task.text)
		}()
	}
}

func (e *sessionExecutor) shutdown(ctx context.Context) error {
	e.stopAccepting()
	done := make(chan struct{})
	go func() {
		e.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *sessionExecutor) stopAccepting() {
	e.mu.Lock()
	e.stopped = true
	e.mu.Unlock()
}

type dedupeDecision int

const (
	dedupeAccepted dedupeDecision = iota
	dedupeDuplicate
	dedupeFull
)

type dedupeEntry struct {
	expires   time.Time
	completed bool
}

type messageDeduper struct {
	mu      sync.Mutex
	entries map[string]dedupeEntry
	now     func() time.Time
}

func newMessageDeduper() *messageDeduper {
	return &messageDeduper{entries: make(map[string]dedupeEntry), now: time.Now}
}

func (d *messageDeduper) begin(messageID string) dedupeDecision {
	if messageID == "" {
		return dedupeAccepted
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	for key, entry := range d.entries {
		if !entry.expires.After(now) {
			delete(d.entries, key)
		}
	}
	if _, exists := d.entries[messageID]; exists {
		return dedupeDuplicate
	}
	if len(d.entries) >= messageDedupeMaxEntries {
		oldestKey := ""
		var oldest time.Time
		for key, entry := range d.entries {
			if entry.completed && (oldestKey == "" || entry.expires.Before(oldest)) {
				oldestKey = key
				oldest = entry.expires
			}
		}
		if oldestKey == "" {
			return dedupeFull
		}
		delete(d.entries, oldestKey)
	}
	d.entries[messageID] = dedupeEntry{expires: now.Add(messageDedupeTTL)}
	return dedupeAccepted
}

func (d *messageDeduper) complete(messageID string) {
	if messageID == "" {
		return
	}
	d.mu.Lock()
	if _, exists := d.entries[messageID]; exists {
		d.entries[messageID] = dedupeEntry{expires: d.now().Add(messageDedupeTTL), completed: true}
	}
	d.mu.Unlock()
}

func (d *messageDeduper) abort(messageID string) {
	if messageID == "" {
		return
	}
	d.mu.Lock()
	delete(d.entries, messageID)
	d.mu.Unlock()
}

type openAIClient struct {
	endpoint      string
	apiKey        string
	model         string
	systemPrompt  string
	maxTokens     int
	temperature   float64
	stream        bool
	customHeaders map[string]string
	httpClient    *http.Client
}

type completionRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Temperature float64       `json:"temperature"`
	Stream      bool          `json:"stream,omitempty"`
}

type completionResponse struct {
	Choices []struct {
		Message chatMessage `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func completionEndpoint(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	return base + "/chat/completions"
}

func (c *openAIClient) complete(ctx context.Context, messages []chatMessage) (string, error) {
	return c.completeWithProgress(ctx, messages, nil)
}

func decodeCompletionResponse(data []byte) (string, error) {
	if len(data) > maxModelResponseBytes {
		return "", fmt.Errorf("%w: limit=%d", errModelResponseTooLarge, maxModelResponseBytes)
	}
	var decoded completionResponse
	if err := json.Unmarshal(data, &decoded); err != nil {
		return "", err
	}
	if decoded.Error != nil {
		return "", errors.New(decoded.Error.Message)
	}
	if len(decoded.Choices) == 0 || strings.TrimSpace(decoded.Choices[0].Message.Content) == "" {
		return "", errors.New("model returned an empty response")
	}
	reply := strings.TrimSpace(decoded.Choices[0].Message.Content)
	if len(reply) > maxFinalTextBytes {
		return "", fmt.Errorf("%w: got=%d limit=%d", errModelReplyTooLarge, len(reply), maxFinalTextBytes)
	}
	return reply, nil
}

func parseCompletionStream(
	ctx context.Context,
	reader io.Reader,
	onProgress func(string),
) (string, bool, error) {
	var reply strings.Builder
	var eventData strings.Builder
	totalBytes := 0
	emitted := false
	done := false

	processEvent := func(data string) error {
		data = strings.TrimSpace(data)
		if data == "" {
			return nil
		}
		if data == "[DONE]" {
			done = true
			return nil
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error,omitempty"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return fmt.Errorf("decode model stream event: %w", err)
		}
		if chunk.Error != nil {
			return errors.New(chunk.Error.Message)
		}
		if len(chunk.Choices) == 0 || chunk.Choices[0].Delta.Content == "" {
			return nil
		}
		reply.WriteString(chunk.Choices[0].Delta.Content)
		if reply.Len() > maxFinalTextBytes {
			return fmt.Errorf("%w: got>%d limit=%d", errModelReplyTooLarge,
				maxFinalTextBytes, maxFinalTextBytes)
		}
		emitted = true
		if onProgress != nil {
			onProgress(reply.String())
		}
		return nil
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), maxModelResponseBytes)
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return "", emitted, err
		}
		line := scanner.Text()
		totalBytes += len(line) + 1
		if totalBytes > maxModelResponseBytes {
			return "", emitted, fmt.Errorf("%w: limit=%d", errModelResponseTooLarge,
				maxModelResponseBytes)
		}
		if line == "" {
			if err := processEvent(eventData.String()); err != nil {
				return "", emitted, err
			}
			eventData.Reset()
			if done {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimPrefix(line, "data:")
		data = strings.TrimPrefix(data, " ")
		if eventData.Len() > 0 {
			eventData.WriteByte('\n')
		}
		eventData.WriteString(data)
	}
	if err := scanner.Err(); err != nil {
		return "", emitted, fmt.Errorf("read model stream: %w", err)
	}
	if eventData.Len() > 0 && !done {
		if err := processEvent(eventData.String()); err != nil {
			return "", emitted, err
		}
	}
	final := strings.TrimSpace(reply.String())
	if final == "" {
		return "", emitted, errors.New("model returned an empty stream")
	}
	return final, emitted, nil
}

func (c *openAIClient) completeWithProgress(
	ctx context.Context,
	messages []chatMessage,
	onProgress func(string),
) (string, error) {
	body, err := json.Marshal(completionRequest{
		Model: c.model, Messages: messages, MaxTokens: c.maxTokens,
		Temperature: c.temperature, Stream: c.stream,
	})
	if err != nil {
		return "", err
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return "", ctx.Err()
			case <-timer.C:
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
		req.Header.Set("Content-Type", "application/json")
		if c.stream {
			req.Header.Set("Accept", "text/event-stream")
		}
		for key, value := range c.customHeaders {
			req.Header.Set(key, value)
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			resp.Body.Close()
			lastErr = fmt.Errorf("model HTTP %d", resp.StatusCode)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return "", fmt.Errorf("model HTTP %d", resp.StatusCode)
		}
		contentType := strings.ToLower(resp.Header.Get("Content-Type"))
		if c.stream && strings.Contains(contentType, "text/event-stream") {
			reply, emitted, streamErr := parseCompletionStream(ctx, resp.Body, onProgress)
			resp.Body.Close()
			if streamErr == nil {
				return reply, nil
			}
			if emitted {
				return "", streamErr
			}
			lastErr = streamErr
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxModelResponseBytes+1))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		reply, decodeErr := decodeCompletionResponse(data)
		if decodeErr != nil {
			return "", decodeErr
		}
		if c.stream && onProgress != nil {
			onProgress(reply)
		}
		return reply, nil
	}
	return "", lastErr
}

func allowedSemanticAction(action string) bool {
	switch action {
	case "device-status", "camera-status", "camera-inspect-bounded",
		"look-left-small", "look-right-small", "look-up-small", "look-down-small",
		"center", "nod", "shake-head", "play-cue", "stop-all":
		return true
	default:
		return false
	}
}

func allowedHardwareAction(action string) bool {
	return allowedSemanticAction(action) || action == "person-follow-bounded"
}

func parseActionDirective(value string) (string, bool, error) {
	trimmed := strings.TrimSpace(value)
	if !strings.HasPrefix(trimmed, actionDirectivePrefix) {
		return "", false, nil
	}
	action := strings.TrimPrefix(trimmed, actionDirectivePrefix)
	if action == "" || strings.TrimSpace(action) != action ||
		strings.ContainsAny(action, "\r\n\t ") {
		return "", true, errors.New("model action directive is not canonical")
	}
	if !allowedSemanticAction(action) {
		return "", true, fmt.Errorf("model selected unsupported action %q", action)
	}
	return action, true, nil
}

func suppressActionDirectiveProgress(value string) bool {
	trimmed := strings.TrimLeftFunc(value, unicode.IsSpace)
	return strings.HasPrefix(actionDirectivePrefix, trimmed) ||
		strings.HasPrefix(trimmed, actionDirectivePrefix)
}

type hardwareActionResult struct {
	OK                    bool                 `json:"ok"`
	Service               string               `json:"service"`
	ActionProtocolVersion int                  `json:"action_protocol_version"`
	RequestID             string               `json:"request_id"`
	Action                string               `json:"action"`
	Status                string               `json:"status"`
	Reason                string               `json:"reason"`
	Generation            uint                 `json:"generation"`
	CameraState           string               `json:"camera_state"`
	CameraReady           bool                 `json:"camera_ready"`
	CameraConfigured      bool                 `json:"camera_configured"`
	Frames                uint                 `json:"frames"`
	Width                 uint                 `json:"width"`
	Height                uint                 `json:"height"`
	AverageIntervalUS     uint64               `json:"average_interval_us"`
	LumaMean              uint64               `json:"luma_mean"`
	LumaDeltaMeanX1000    uint64               `json:"luma_delta_mean_x1000"`
	DeviceStatus          *deviceStatusSummary `json:"device_status,omitempty"`
}

type durableActionState string

const (
	durableActionIntent     durableActionState = "intent"
	durableActionResult     durableActionState = "result"
	durableActionUncertain  durableActionState = "uncertain"
	durableActionSuppressed durableActionState = "suppressed"
)

type durableAction struct {
	State     durableActionState    `json:"state"`
	RequestID string                `json:"request_id"`
	Action    string                `json:"action"`
	Result    *hardwareActionResult `json:"result,omitempty"`
}

type hardwareActionClient interface {
	DoAction(context.Context, string, string) (hardwareActionResult, error)
}

type unixHardwareActionClient struct {
	path         string
	timeout      time.Duration
	generationMu sync.Mutex
	generation   uint
	now          func() time.Time
}

func newUnixHardwareActionClient(path string, timeout time.Duration) *unixHardwareActionClient {
	return &unixHardwareActionClient{path: path, timeout: timeout, now: time.Now}
}

func hardwareActionRequestID(messageID string) string {
	digest := sha256.Sum256([]byte("P1F_ACTION_V1\x00" + messageID))
	return fmt.Sprintf("p1f-action-%x", digest[:16])
}

func validHardwareActionResult(result hardwareActionResult, requestID, action string) error {
	if result.Service != "p1f-hwsvc" || result.ActionProtocolVersion != actionProtocolVersion {
		return errors.New("hardware service response identity mismatch")
	}
	if result.RequestID != requestID || result.Action != action {
		return errors.New("hardware service response binding mismatch")
	}
	if result.Reason == "" || len(result.Reason) > 64 {
		return errors.New("hardware service response reason is invalid")
	}
	switch result.Status {
	case "completed":
		if !result.OK || result.Reason != "ok" {
			return errors.New("hardware service completed result is inconsistent")
		}
		if action == "device-status" {
			if result.DeviceStatus == nil {
				return errors.New("device status result is missing")
			}
			if deviceStatusResultHasLegacyPayload(result) {
				return errors.New("device status result contains unrelated action payload")
			}
			if err := validateDeviceStatusSummary(*result.DeviceStatus); err != nil {
				return fmt.Errorf("device status result is invalid: %w", err)
			}
		} else if result.DeviceStatus != nil {
			return errors.New("non-status hardware result contains device status")
		}
	case "accepted":
		if !result.OK || result.Action != "stop-all" || result.Reason != "cancellation-requested" ||
			result.DeviceStatus != nil {
			return errors.New("hardware service accepted result is inconsistent")
		}
	case "rejected", "failed":
		if result.OK || result.DeviceStatus != nil {
			return errors.New("hardware service failure result is inconsistent")
		}
	default:
		return errors.New("hardware service response status is invalid")
	}
	return nil
}

func (c *unixHardwareActionClient) exchange(
	ctx context.Context, requestID, action string, generation uint,
) (hardwareActionResult, error) {
	now := c.now()
	deadline := now.Add(c.timeout)
	if contextDeadline, ok := ctx.Deadline(); ok && contextDeadline.Before(deadline) {
		deadline = contextDeadline
	}
	if !deadline.After(now) {
		return hardwareActionResult{}, context.DeadlineExceeded
	}
	wire := fmt.Sprintf("action.v1|%s|%d|%d|%s\n",
		requestID, deadline.UnixMilli(), generation, action)
	if len(wire) >= 256 {
		return hardwareActionResult{}, errors.New("hardware action request exceeds protocol limit")
	}
	dialer := net.Dialer{Timeout: c.timeout}
	connection, err := dialer.DialContext(ctx, "unix", c.path)
	if err != nil {
		return hardwareActionResult{}, fmt.Errorf("connect hardware service: %w", err)
	}
	defer connection.Close()
	cancelWatchDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = connection.Close()
		case <-cancelWatchDone:
		}
	}()
	defer close(cancelWatchDone)
	if err := connection.SetDeadline(deadline); err != nil {
		return hardwareActionResult{}, fmt.Errorf("set hardware service deadline: %w", err)
	}
	if _, err := io.WriteString(connection, wire); err != nil {
		return hardwareActionResult{}, fmt.Errorf("write hardware action: %w", err)
	}
	closeWriter, ok := connection.(interface{ CloseWrite() error })
	if !ok {
		return hardwareActionResult{}, errors.New("hardware service connection cannot half-close")
	}
	if err := closeWriter.CloseWrite(); err != nil {
		return hardwareActionResult{}, fmt.Errorf("finish hardware action request: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(connection, maxHWServiceResponseBytes+1))
	if err != nil {
		return hardwareActionResult{}, fmt.Errorf("read hardware action result: %w", err)
	}
	if len(data) == 0 || len(data) > maxHWServiceResponseBytes {
		return hardwareActionResult{}, errors.New("hardware service response size is invalid")
	}
	var result hardwareActionResult
	if err := json.Unmarshal(data, &result); err != nil {
		return hardwareActionResult{}, fmt.Errorf("decode hardware action result: %w", err)
	}
	if err := validHardwareActionResult(result, requestID, action); err != nil {
		return hardwareActionResult{}, err
	}
	return result, nil
}

func (c *unixHardwareActionClient) DoAction(
	ctx context.Context, messageID, action string,
) (hardwareActionResult, error) {
	if messageID == "" {
		return hardwareActionResult{}, errors.New("hardware action requires a message ID")
	}
	if !allowedHardwareAction(action) {
		return hardwareActionResult{}, errors.New("hardware action is not allowlisted")
	}
	requestID := hardwareActionRequestID(messageID)
	if action == "device-status" {
		summary, err := c.DeviceStatus(ctx)
		if err != nil {
			return hardwareActionResult{}, err
		}
		c.generationMu.Lock()
		generation := c.generation
		c.generationMu.Unlock()
		result := hardwareActionResult{
			OK: true, Service: "p1f-hwsvc", ActionProtocolVersion: actionProtocolVersion,
			RequestID: requestID, Action: action, Status: "completed", Reason: "ok",
			Generation: generation, DeviceStatus: &summary,
		}
		if err := validHardwareActionResult(result, requestID, action); err != nil {
			return hardwareActionResult{}, err
		}
		return result, nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		c.generationMu.Lock()
		generation := c.generation
		c.generationMu.Unlock()
		result, err := c.exchange(ctx, requestID, action, generation)
		if err != nil {
			return hardwareActionResult{}, err
		}
		c.generationMu.Lock()
		c.generation = result.Generation
		c.generationMu.Unlock()
		if result.Status == "rejected" && result.Reason == "stale-generation" {
			if attempt == 0 {
				continue
			}
			return hardwareActionResult{}, errors.New("hardware generation did not converge")
		}
		return result, nil
	}
	return hardwareActionResult{}, errors.New("hardware generation did not converge")
}

func (c *unixHardwareActionClient) StopAll(ctx context.Context) error {
	messageID := fmt.Sprintf("runtime-stop-%d-%d", os.Getpid(), c.now().UnixNano())
	result, err := c.DoAction(ctx, messageID, "stop-all")
	if err != nil {
		return err
	}
	if result.Status != "completed" && result.Status != "accepted" {
		return fmt.Errorf("stop-all was not accepted: %s", result.Reason)
	}
	return nil
}

type service struct {
	cfg          *config
	ctx          context.Context
	admissionMu  sync.Mutex
	appSecret    string
	verify       string
	encrypt      string
	botOpenID    string
	model        *openAIClient
	hwsvc        hardwareActionClient
	sessions     *sessionStore
	executor     *sessionExecutor
	deduper      *messageDeduper
	outbox       *diskOutbox
	http         *http.Client
	deliveryMu   sync.Mutex
	tokenMu      sync.Mutex
	token        string
	tokenTill    time.Time
	tlsConfig    *tls.Config
	companion    *companionRuntime
	voice        *companionVoicePipeline
	voiceRuntime *companionVoiceRuntime
	control      *companionControlServer
}

func disabledReplyFor(userText string) string {
	if strings.TrimSpace(userText) == "/ping" {
		return disabledPingReply
	}
	return disabledModelReply
}

func renderHardwareActionResult(result hardwareActionResult) string {
	if result.Status == "accepted" && result.Action == "stop-all" {
		return "停止请求已发送，设备正在释放可控硬件。"
	}
	if result.Status == "completed" {
		switch result.Action {
		case "device-status":
			if result.DeviceStatus == nil {
				return "整机状态结果缺失，设备没有把未知状态解释为正常。"
			}
			return renderDeviceStatusSummary(*result.DeviceStatus)
		case "camera-status":
			if !result.CameraConfigured {
				return "摄像头服务尚未配置，设备其他功能仍可使用。"
			}
			if result.CameraReady {
				return fmt.Sprintf("摄像头正在运行，当前代次 %d。", result.Generation)
			}
			return fmt.Sprintf("摄像头服务正常，当前处于待机状态，代次 %d。", result.Generation)
		case "camera-inspect-bounded":
			return fmt.Sprintf("摄像头检查完成：%d×%d，共检查 %d 帧，当前已回到待机状态。",
				result.Width, result.Height, result.Frames)
		case "stop-all":
			return "已执行停止指令；当前可控硬件已回到安全状态。"
		default:
			return "动作已完成。"
		}
	}
	if result.Status == "rejected" {
		switch result.Reason {
		case "physical-gate-pending":
			return "这个动作暂未执行：电机或喇叭还没有完成安全标定。"
		case "duplicate-request":
			return "这条动作请求已经处理过，为避免重复动作，本次没有再次执行。"
		case "backend-not-configured":
			return "摄像头后端尚未启用，这次没有执行检查。"
		case "camera-not-cold", "action-busy":
			return "硬件服务当前正忙，这次动作没有执行。"
		case "expired", "deadline-too-far":
			return "动作请求已过期，这次没有执行。"
		case "service-stopping":
			return "设备服务正在停止，这次动作没有执行。"
		default:
			return "硬件服务拒绝了这次动作，设备保持安全状态。"
		}
	}
	return "硬件动作执行失败，设备已尽量回到安全状态。"
}

func (s *service) actionClient() hardwareActionClient {
	if s.companion != nil {
		return s.companion
	}
	return s.hwsvc
}

func (s *service) resolveModelReply(
	ctx context.Context, messageID, modelReply string,
) string {
	action, directive, err := parseActionDirective(modelReply)
	if err != nil {
		log.Printf("model returned an invalid semantic action directive: %v", err)
		return "模型返回了无效的硬件动作，设备没有执行。"
	}
	if !directive {
		return modelReply
	}
	client := s.actionClient()
	if client == nil {
		return "硬件服务暂时不可用，动作没有执行。"
	}
	result, err := client.DoAction(ctx, messageID, action)
	if err != nil {
		if errors.Is(err, errCompanionActionsBlocked) {
			return "桌宠当前已暂停或停止，动作没有执行；恢复后也不会补做。"
		}
		log.Printf("hardware action failed before a bound result: %v", err)
		return "硬件服务暂时不可用，动作没有执行。"
	}
	return renderHardwareActionResult(result)
}

func parseModelAction(modelReply string) (string, bool, string) {
	action, directive, err := parseActionDirective(modelReply)
	if err != nil {
		log.Printf("model returned an invalid semantic action directive: %v", err)
		return "", false, "模型返回了无效的硬件动作，设备没有执行。"
	}
	return action, directive, ""
}

type runtimeInterfaceFact struct {
	Name      string
	State     string
	Addresses []string
}

type runtimeEnvironmentFacts struct {
	Product         string
	Board           string
	DeviceID        string
	OS              string
	Architecture    string
	KernelRelease   string
	GoVersion       string
	UptimeSeconds   int64
	MemoryTotalKiB  int64
	CurrentUTC      string
	RuntimeSource   string
	ReleaseID       string
	StateFilesystem string
	ModelMode       string
	ModelName       string
	Interfaces      []runtimeInterfaceFact
}

func readRuntimeText(path string, limit int64) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit || !utf8.Valid(data) {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func validRuntimeDeviceID(value string) bool {
	if len(value) != 12 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func runtimeDeviceID(interfaces []net.Interface) string {
	if value := strings.TrimSpace(os.Getenv("P1F_DEVICE_ID")); validRuntimeDeviceID(value) {
		return value
	}
	for _, preferred := range []string{"wlan0", "ethsta0"} {
		for _, iface := range interfaces {
			if iface.Name != preferred {
				continue
			}
			value := strings.ToLower(strings.ReplaceAll(iface.HardwareAddr.String(), ":", ""))
			if validRuntimeDeviceID(value) {
				return value
			}
		}
	}
	return "unknown"
}

func runtimeUptimeSeconds() int64 {
	fields := strings.Fields(readRuntimeText("/proc/uptime", 256))
	if len(fields) == 0 {
		return 0
	}
	value, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || value < 0 {
		return 0
	}
	return int64(value)
}

func runtimeMemoryTotalKiB() int64 {
	for _, line := range strings.Split(readRuntimeText("/proc/meminfo", 64*1024), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "MemTotal:" {
			continue
		}
		value, err := strconv.ParseInt(fields[1], 10, 64)
		if err == nil && value > 0 {
			return value
		}
	}
	return 0
}

func safeRuntimeReleaseID(value string) bool {
	if value == "" || len(value) > 128 {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || char == '.' || char == '_' || char == '-' {
			continue
		}
		return false
	}
	return true
}

func classifyRuntimeSource(executable, stateDir string) (string, string) {
	executable = filepath.Clean(executable)
	stateDir = filepath.Clean(stateDir)
	if executable != "." && stateDir != "." {
		root := filepath.Join(stateDir, "runtime", "volatile", "picoclaw")
		if relative, err := filepath.Rel(root, executable); err == nil && relative != "." &&
			!strings.HasPrefix(relative, ".."+string(filepath.Separator)) && relative != ".." {
			parts := strings.Split(relative, string(filepath.Separator))
			if len(parts) >= 2 && safeRuntimeReleaseID(parts[0]) {
				return "nfs-state-volatile", parts[0]
			}
		}
	}
	appfsRoot := filepath.Clean("/mnt/mtd/p1f") + string(filepath.Separator)
	if strings.HasPrefix(executable, appfsRoot) {
		return "appfs-local", ""
	}
	return "other", ""
}

func runtimeStateFilesystem(stateDir string) string {
	stateDir = filepath.Clean(stateDir)
	if stateDir == "." {
		return "unknown"
	}
	for _, line := range strings.Split(readRuntimeText("/proc/mounts", 64*1024), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && filepath.Clean(fields[1]) == stateDir {
			return fields[2]
		}
	}
	return "local-or-unidentified"
}

func runtimeNetworkFacts(interfaces []net.Interface) []runtimeInterfaceFact {
	byName := make(map[string]net.Interface, len(interfaces))
	for _, iface := range interfaces {
		byName[iface.Name] = iface
	}
	facts := make([]runtimeInterfaceFact, 0, 2)
	for _, name := range []string{"ethsta0", "wlan0"} {
		iface, found := byName[name]
		if !found {
			facts = append(facts, runtimeInterfaceFact{Name: name, State: "absent"})
			continue
		}
		fact := runtimeInterfaceFact{Name: name, State: "down"}
		if iface.Flags&net.FlagUp != 0 {
			fact.State = "up"
		}
		addresses, err := iface.Addrs()
		if err == nil {
			for _, address := range addresses {
				value := address.String()
				if host, _, splitErr := net.ParseCIDR(value); splitErr == nil {
					value = host.String()
				}
				ip := net.ParseIP(value)
				if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
					continue
				}
				fact.Addresses = append(fact.Addresses, ip.String())
				if len(fact.Addresses) >= 4 {
					break
				}
			}
		}
		sort.Strings(fact.Addresses)
		facts = append(facts, fact)
	}
	return facts
}

func collectRuntimeEnvironment(cfg *config) runtimeEnvironmentFacts {
	interfaces, _ := net.Interfaces()
	executable, _ := os.Executable()
	stateDir := os.Getenv("P1F_DEVICE_STATE_DIR")
	source, releaseID := classifyRuntimeSource(executable, stateDir)
	architecture := runtime.GOARCH
	if architecture == "arm" {
		architecture = "armv7"
	}
	facts := runtimeEnvironmentFacts{
		Product: "P1F", Board: "SigmaStar SSC306 camera development board",
		DeviceID: runtimeDeviceID(interfaces), OS: runtime.GOOS, Architecture: architecture,
		KernelRelease: readRuntimeText("/proc/sys/kernel/osrelease", 256),
		GoVersion:     runtime.Version(), UptimeSeconds: runtimeUptimeSeconds(),
		MemoryTotalKiB: runtimeMemoryTotalKiB(), CurrentUTC: time.Now().UTC().Format(time.RFC3339),
		RuntimeSource: source, ReleaseID: releaseID,
		StateFilesystem: runtimeStateFilesystem(stateDir), Interfaces: runtimeNetworkFacts(interfaces),
	}
	if cfg != nil {
		facts.ModelMode = cfg.Model.Mode
		facts.ModelName = cfg.Model.Name
	}
	return facts
}

func truncateRuntimeContext(value string) string {
	if len(value) <= maxRuntimeContextBytes {
		return value
	}
	end := maxRuntimeContextBytes
	for end > 0 && !utf8.ValidString(value[:end]) {
		end--
	}
	return strings.TrimSpace(value[:end])
}

func renderRuntimeEnvironment(facts runtimeEnvironmentFacts) string {
	var builder strings.Builder
	builder.WriteString("板端实时运行环境（由 PicoClaw 本地采集，回答自身环境问题时以此为准）：\n")
	fmt.Fprintf(&builder, "- 产品与板卡：%s，%s；设备 ID：%s。\n",
		facts.Product, facts.Board, facts.DeviceID)
	fmt.Fprintf(&builder, "- PicoClaw 进程位置：P1F 开发板本机；系统：%s/%s；内核：%s；Go：%s。\n",
		facts.OS, facts.Architecture, facts.KernelRelease, facts.GoVersion)
	fmt.Fprintf(&builder, "- 运行来源：%s", facts.RuntimeSource)
	if facts.ReleaseID != "" {
		fmt.Fprintf(&builder, "；版本：%s", facts.ReleaseID)
	}
	fmt.Fprintf(&builder, "；设备 state 文件系统：%s。\n", facts.StateFilesystem)
	if facts.MemoryTotalKiB > 0 {
		fmt.Fprintf(&builder, "- 物理内存：%d KiB；本次开机运行：%d 秒；当前 UTC：%s。\n",
			facts.MemoryTotalKiB, facts.UptimeSeconds, facts.CurrentUTC)
	}
	for _, iface := range facts.Interfaces {
		addresses := "no-ip"
		if len(iface.Addresses) > 0 {
			addresses = strings.Join(iface.Addresses, ",")
		}
		fmt.Fprintf(&builder, "- 网络接口：%s=%s，地址=%s。\n", iface.Name, iface.State, addresses)
	}
	fmt.Fprintf(&builder, "- AI 推理：通过网络调用远程 OpenAI-compatible 模型 %s（mode=%s）；模型不在板端本地运行。\n",
		facts.ModelName, facts.ModelMode)
	builder.WriteString("- 当前聊天运行时已启用：飞书长连接、消息去重、持久 outbox、SSE 流式更新同一张卡片。\n")
	builder.WriteString("- 硬件边界：模型只能选择固定语义动作；不能访问 MI、I2C、GPIO、电机寄存器、音频设备或文件路径。\n")
	builder.WriteString("这不是外部知识库内容，而是当前设备进程的实时运行事实。")
	return truncateRuntimeContext(builder.String())
}

func semanticActionSystemPrompt() string {
	return `你运行在 P1F 桌宠的板端 PicoClaw 进程中。普通对话直接正常回答。
当且仅当用户明确希望设备执行硬件相关动作时，只能输出一条严格指令，不能附加解释、Markdown 或其他文字：
P1F_ACTION:<action>
允许的 action 只有：device-status、camera-status、camera-inspect-bounded、look-left-small、look-right-small、look-up-small、look-down-small、center、nod、shake-head、play-cue、stop-all。
当用户询问设备整体、网络、摄像头、电机和音频是否正常时，选择 device-status；该动作只读取四项固定状态，不执行运动、采集、播放或文件操作。
你只能选择语义动作，不能生成或猜测 MI 参数、I2C 地址、GPIO、电机步数、速度寄存器、音频设备号或文件路径。动作是否执行以及真实结果由 p1f-hwsvc 决定；不要提前声称动作成功。`
}

func (s *service) modelSystemPrompt() string {
	if s.model == nil {
		return ""
	}
	runtimePrompt := renderRuntimeEnvironment(collectRuntimeEnvironment(s.cfg))
	base := strings.TrimSpace(s.model.systemPrompt)
	if base == "" {
		return runtimePrompt + "\n\n" + semanticActionSystemPrompt()
	}
	return base + "\n\n" + runtimePrompt + "\n\n" + semanticActionSystemPrompt()
}

func messageText(raw string) string {
	var content struct {
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(raw), &content) != nil {
		return ""
	}
	return strings.TrimSpace(content.Text)
}

type mentionEvent struct {
	Key string `json:"key"`
	ID  struct {
		OpenID string `json:"open_id"`
	} `json:"id"`
}

func stripMentions(text string, mentions []mentionEvent) string {
	for _, mention := range mentions {
		if mention.Key != "" {
			text = strings.Replace(text, mention.Key, "", 1)
		}
	}
	return strings.TrimSpace(text)
}

func mentionsOpenID(mentions []mentionEvent, openID string) bool {
	if openID == "" {
		return false
	}
	for _, mention := range mentions {
		if mention.ID.OpenID == openID {
			return true
		}
	}
	return false
}

func messageUUID(messageID string) string {
	if messageID == "" {
		return fmt.Sprintf("p1f-%d", time.Now().UnixNano())
	}
	digest := sha256.Sum256([]byte(messageID))
	return fmt.Sprintf("p1f-%x", digest[:16])
}

func deliveryBinding(messageID string) p1fws.Delivery {
	if messageID == "" {
		return p1fws.Delivery{}
	}
	return p1fws.Delivery{MessageID: messageID, ReplyUUID: messageUUID(messageID)}
}

func waitFeishuRetry(ctx context.Context, attempt int) error {
	if attempt >= 2 {
		return nil
	}
	timer := time.NewTimer(time.Duration(1<<attempt) * 200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (s *service) sendText(ctx context.Context, chatID, text, messageID string) error {
	if len(text) > maxFinalTextBytes {
		return fmt.Errorf("%w: got=%d limit=%d", errFinalTextTooLarge, len(text), maxFinalTextBytes)
	}
	payload, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{
		"receive_id": chatID,
		"msg_type":   "text",
		"content":    string(payload),
		"uuid":       messageUUID(messageID),
	})
	if err != nil {
		return err
	}
	endpoint := s.apiDomain() + "/open-apis/im/v1/messages?receive_id_type=chat_id"
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		token, err := s.tenantToken(ctx)
		if err != nil {
			lastErr = err
			if err := waitFeishuRetry(ctx, attempt); err != nil {
				return err
			}
			continue
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.http.Do(req)
		if err != nil {
			lastErr = err
			if err := waitFeishuRetry(ctx, attempt); err != nil {
				return err
			}
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			if err := waitFeishuRetry(ctx, attempt); err != nil {
				return err
			}
			continue
		}
		var result struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		decodeErr := json.Unmarshal(data, &result)
		retryableHTTP := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if decodeErr == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && result.Code == 0 {
			return nil
		}
		if retryableHTTP {
			if decodeErr == nil {
				lastErr = fmt.Errorf("feishu HTTP=%d code=%d msg=%s", resp.StatusCode, result.Code, result.Msg)
				if result.Code == 99991663 {
					s.invalidateToken()
				}
			} else {
				lastErr = fmt.Errorf("feishu HTTP=%d", resp.StatusCode)
			}
			if err := waitFeishuRetry(ctx, attempt); err != nil {
				return err
			}
			continue
		}
		if decodeErr != nil {
			return decodeErr
		}
		lastErr = fmt.Errorf("feishu HTTP=%d code=%d msg=%s", resp.StatusCode, result.Code, result.Msg)
		if result.Code == 99991663 {
			s.invalidateToken()
			if err := waitFeishuRetry(ctx, attempt); err != nil {
				return err
			}
			continue
		}
		return lastErr
	}
	if lastErr == nil {
		return errors.New("feishu send failed without an error")
	}
	return lastErr
}

type feishuAPIResult struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		MessageID  string `json:"message_id"`
		ReactionID string `json:"reaction_id"`
	} `json:"data"`
}

func (s *service) doFeishuJSON(
	ctx context.Context,
	method, endpoint string,
	body []byte,
	result *feishuAPIResult,
) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		token, err := s.tenantToken(ctx)
		if err != nil {
			lastErr = err
			if err := waitFeishuRetry(ctx, attempt); err != nil {
				return err
			}
			continue
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if len(body) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := s.http.Do(req)
		if err != nil {
			lastErr = err
			if err := waitFeishuRetry(ctx, attempt); err != nil {
				return err
			}
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			if err := waitFeishuRetry(ctx, attempt); err != nil {
				return err
			}
			continue
		}
		var decoded feishuAPIResult
		decodeErr := json.Unmarshal(data, &decoded)
		retryableHTTP := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if decodeErr == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && decoded.Code == 0 {
			if result != nil {
				*result = decoded
			}
			return nil
		}
		if decodeErr == nil && decoded.Code == 99991663 {
			s.invalidateToken()
			lastErr = fmt.Errorf("feishu HTTP=%d code=%d msg=%s",
				resp.StatusCode, decoded.Code, decoded.Msg)
			if err := waitFeishuRetry(ctx, attempt); err != nil {
				return err
			}
			continue
		}
		if retryableHTTP {
			if decodeErr == nil {
				lastErr = fmt.Errorf("feishu HTTP=%d code=%d msg=%s",
					resp.StatusCode, decoded.Code, decoded.Msg)
			} else {
				lastErr = fmt.Errorf("feishu HTTP=%d", resp.StatusCode)
			}
			if err := waitFeishuRetry(ctx, attempt); err != nil {
				return err
			}
			continue
		}
		if decodeErr != nil {
			return decodeErr
		}
		return fmt.Errorf("feishu HTTP=%d code=%d msg=%s",
			resp.StatusCode, decoded.Code, decoded.Msg)
	}
	if lastErr == nil {
		return errors.New("feishu request failed without an error")
	}
	return lastErr
}

func buildFeishuMarkdownCard(content string) (string, error) {
	card := map[string]any{
		"schema": "2.0",
		"config": map[string]any{"update_multi": true},
		"body": map[string]any{
			"elements": []map[string]any{{"tag": "markdown", "content": content}},
		},
	}
	data, err := json.Marshal(card)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (s *service) addReceivedReaction(ctx context.Context, messageID string) error {
	emoji := strings.TrimSpace(s.cfg.Feishu.ReactionEmoji)
	if emoji == "" || messageID == "" {
		return nil
	}
	body, err := json.Marshal(map[string]any{
		"reaction_type": map[string]string{"emoji_type": emoji},
	})
	if err != nil {
		return err
	}
	endpoint := s.apiDomain() + "/open-apis/im/v1/messages/" +
		url.PathEscape(messageID) + "/reactions"
	return s.doFeishuJSON(ctx, http.MethodPost, endpoint, body, nil)
}

func (s *service) sendThinkingCard(
	ctx context.Context,
	chatID, sourceMessageID string,
) (string, error) {
	card, err := buildFeishuMarkdownCard(s.cfg.Feishu.ThinkingText)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(map[string]string{
		"receive_id": chatID,
		"msg_type":   "interactive",
		"content":    card,
		"uuid":       messageUUID(sourceMessageID) + "-stream",
	})
	if err != nil {
		return "", err
	}
	endpoint := s.apiDomain() + "/open-apis/im/v1/messages?receive_id_type=chat_id"
	var result feishuAPIResult
	if err := s.doFeishuJSON(ctx, http.MethodPost, endpoint, body, &result); err != nil {
		return "", err
	}
	if result.Data.MessageID == "" {
		return "", errors.New("feishu thinking card returned an empty message_id")
	}
	return result.Data.MessageID, nil
}

func (s *service) patchThinkingCard(ctx context.Context, messageID, content string) error {
	if len(content) > maxFinalTextBytes || !utf8.ValidString(content) {
		return fmt.Errorf("%w: got=%d limit=%d", errFinalTextTooLarge,
			len(content), maxFinalTextBytes)
	}
	card, err := buildFeishuMarkdownCard(content)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{"content": card})
	if err != nil {
		return err
	}
	endpoint := s.apiDomain() + "/open-apis/im/v1/messages/" + url.PathEscape(messageID)
	return s.doFeishuJSON(ctx, http.MethodPatch, endpoint, body, nil)
}

type streamUX struct {
	service       *service
	placeholderID string
	updateEvery   time.Duration
	lastUpdate    time.Time
	loggedFailure bool
}

func (s *service) beginStreamUX(
	root context.Context,
	chatID, messageID string,
) *streamUX {
	ux := &streamUX{
		service: s, updateEvery: time.Duration(s.cfg.Model.StreamUpdateMillis) * time.Millisecond,
	}
	reactionCtx, reactionCancel := context.WithTimeout(root, 3*time.Second)
	if err := s.addReceivedReaction(reactionCtx, messageID); err != nil {
		log.Printf("feishu received reaction unavailable: %v", err)
	}
	reactionCancel()
	cardCtx, cardCancel := context.WithTimeout(root, 5*time.Second)
	placeholderID, err := s.sendThinkingCard(cardCtx, chatID, messageID)
	cardCancel()
	if err != nil {
		log.Printf("feishu thinking card unavailable: %v", err)
		return ux
	}
	ux.placeholderID = placeholderID
	return ux
}

func (u *streamUX) update(root context.Context, content string) {
	if u == nil || u.placeholderID == "" || strings.TrimSpace(content) == "" {
		return
	}
	now := time.Now()
	if !u.lastUpdate.IsZero() && now.Sub(u.lastUpdate) < u.updateEvery {
		return
	}
	u.lastUpdate = now
	preview := strings.TrimSpace(content)
	if len(preview)+len("\n\n▌") <= maxFinalTextBytes {
		preview += "\n\n▌"
	}
	ctx, cancel := context.WithTimeout(root, 5*time.Second)
	err := u.service.patchThinkingCard(ctx, u.placeholderID, preview)
	cancel()
	if err != nil && !u.loggedFailure {
		u.loggedFailure = true
		log.Printf("feishu stream card update unavailable: %v", err)
	}
}

func (u *streamUX) finish(
	root context.Context,
	chatID, messageID, content string,
) error {
	if u != nil && u.placeholderID != "" {
		ctx, cancel := context.WithTimeout(root, 8*time.Second)
		err := u.service.patchThinkingCard(ctx, u.placeholderID, content)
		cancel()
		if err == nil {
			return nil
		}
		log.Printf("feishu final card update failed; falling back to text: %v", err)
	}
	ctx, cancel := context.WithTimeout(root,
		time.Duration(u.service.cfg.Model.TimeoutSecs)*time.Second)
	defer cancel()
	return u.service.sendText(ctx, chatID, content, messageID)
}

func (s *service) apiDomain() string {
	if s.cfg.Feishu.IsLark {
		return "https://open.larksuite.com"
	}
	return "https://open.feishu.cn"
}

func (s *service) invalidateToken() {
	s.tokenMu.Lock()
	s.token = ""
	s.tokenTill = time.Time{}
	s.tokenMu.Unlock()
}

func (s *service) tenantToken(ctx context.Context) (string, error) {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.token != "" && time.Now().Before(s.tokenTill) {
		return s.token, nil
	}
	body, err := json.Marshal(map[string]string{
		"app_id": s.cfg.Feishu.AppID, "app_secret": s.appSecret,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.apiDomain()+"/open-apis/auth/v3/tenant_access_token/internal", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", err
	}
	var result struct {
		Code   int    `json:"code"`
		Msg    string `json:"msg"`
		Token  string `json:"tenant_access_token"`
		Expire int    `json:"expire"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || result.Code != 0 || result.Token == "" {
		return "", fmt.Errorf("feishu token HTTP=%d code=%d msg=%s", resp.StatusCode, result.Code, result.Msg)
	}
	ttl := time.Duration(result.Expire-300) * time.Second
	if ttl < time.Minute {
		ttl = time.Minute
	}
	s.token = result.Token
	s.tokenTill = time.Now().Add(ttl)
	return s.token, nil
}

func (s *service) fetchBotOpenID(ctx context.Context) error {
	token, err := s.tenantToken(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		s.apiDomain()+"/open-apis/bot/v3/info", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return err
	}
	var result struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Bot  struct {
			OpenID string `json:"open_id"`
		} `json:"bot"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || result.Code != 0 {
		if result.Code == 99991663 {
			s.invalidateToken()
		}
		return fmt.Errorf("feishu bot info HTTP=%d code=%d msg=%s", resp.StatusCode, result.Code, result.Msg)
	}
	if result.Bot.OpenID == "" {
		return errors.New("feishu bot info returned an empty open_id")
	}
	s.botOpenID = result.Bot.OpenID
	return nil
}

type feishuEvent struct {
	Header struct {
		EventType string `json:"event_type"`
		Token     string `json:"token"`
	} `json:"header"`
	Event struct {
		Sender struct {
			SenderID struct {
				OpenID string `json:"open_id"`
			} `json:"sender_id"`
		} `json:"sender"`
		Message struct {
			MessageID   string         `json:"message_id"`
			MessageType string         `json:"message_type"`
			ChatType    string         `json:"chat_type"`
			ChatID      string         `json:"chat_id"`
			Content     string         `json:"content"`
			Mentions    []mentionEvent `json:"mentions"`
		} `json:"message"`
	} `json:"event"`
}

type routedMessage struct {
	messageID  string
	chatID     string
	sessionKey string
	text       string
}

type outboxState string

const (
	outboxReceived  outboxState = "received"
	outboxAnswered  outboxState = "answered"
	outboxDelivered outboxState = "delivered"
)

type companionState string

const (
	companionIdle         companionState = "idle"
	companionInterpreting companionState = "interpreting"
	companionActing       companionState = "acting"
	companionResponding   companionState = "responding"
)

type outboxEntry struct {
	Version           int             `json:"version"`
	State             outboxState     `json:"state"`
	Order             uint64          `json:"order,omitempty"`
	MessageID         string          `json:"message_id"`
	ReplyUUID         string          `json:"reply_uuid"`
	ACKStatus         p1fws.ACKStatus `json:"ack_status"`
	ChatID            string          `json:"chat_id,omitempty"`
	SessionKey        string          `json:"session_key,omitempty"`
	Text              []byte          `json:"text,omitempty"`
	Answer            []byte          `json:"answer,omitempty"`
	PersistHistory    bool            `json:"persist_history,omitempty"`
	Action            *durableAction  `json:"action,omitempty"`
	RequestReceivedAt int64           `json:"request_received_at_unix_nano,omitempty"`
	RequestExpiresAt  int64           `json:"request_expires_at_unix_nano,omitempty"`
	DeliveredAt       int64           `json:"delivered_at_unix_nano,omitempty"`
	ExpiresAt         int64           `json:"expires_at_unix_nano,omitempty"`
}

func companionStateForEntry(entry outboxEntry) companionState {
	switch entry.State {
	case outboxDelivered:
		return companionIdle
	case outboxAnswered:
		return companionResponding
	case outboxReceived:
		if entry.Action == nil {
			return companionInterpreting
		}
		if entry.Action.State == durableActionIntent {
			return companionActing
		}
		return companionResponding
	default:
		return companionResponding
	}
}

type outboxRecord struct {
	fileName string
	size     int64
	charge   int64
	order    uint64
	state    outboxState
}

type diskOutbox struct {
	mu                  sync.Mutex
	dir                 string
	maxEntries          int
	maxBytes            int64
	maxEntryBytes       int64
	totalBytes          int64
	chargedBytes        int64
	deliveredBytes      int64
	activeCount         int
	deliveredCount      int
	maxDeliveredEntries int
	maxDeliveredBytes   int64
	maxPersistentBytes  int64
	deliveredTTL        time.Duration
	now                 func() time.Time
	nextOrder           uint64
	records             map[string]outboxRecord
}

func outboxFileName(messageID string) string {
	digest := sha256.Sum256([]byte(messageID))
	return fmt.Sprintf("%x.json", digest[:])
}

func validOutboxFileName(name string) bool {
	if len(name) != sha256.Size*2+len(".json") || !strings.HasSuffix(name, ".json") {
		return false
	}
	_, err := hex.DecodeString(strings.TrimSuffix(name, ".json"))
	return err == nil
}

func validOutboxTempName(name string) bool {
	const prefix = ".tmp-"
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	rest := strings.TrimPrefix(name, prefix)
	if len(rest) <= sha256.Size*2 || rest[sha256.Size*2] != '-' {
		return false
	}
	_, err := hex.DecodeString(rest[:sha256.Size*2])
	return err == nil
}

func validACKStatus(status p1fws.ACKStatus) bool {
	switch status {
	case p1fws.ACKPending, p1fws.ACKSucceeded, p1fws.ACKFailed:
		return true
	default:
		return false
	}
}

func normalizeOutboxEntry(entry *outboxEntry) {
	if entry.ReplyUUID == "" && entry.MessageID != "" {
		entry.ReplyUUID = messageUUID(entry.MessageID)
	}
	if entry.ACKStatus == "" {
		entry.ACKStatus = p1fws.ACKPending
	}
}

func validateDurableAction(messageID string, action *durableAction) error {
	if action == nil {
		return nil
	}
	if action.RequestID != hardwareActionRequestID(messageID) || !allowedSemanticAction(action.Action) {
		return errors.New("outbox action binding is invalid")
	}
	switch action.State {
	case durableActionIntent:
		if action.Result != nil {
			return errors.New("outbox action intent contains a result")
		}
	case durableActionResult:
		if action.Result == nil {
			return errors.New("outbox action result is missing")
		}
		if err := validHardwareActionResult(*action.Result, action.RequestID, action.Action); err != nil {
			return fmt.Errorf("outbox action result is invalid: %w", err)
		}
	case durableActionUncertain:
		if action.Result != nil {
			return errors.New("uncertain outbox action contains a result")
		}
	case durableActionSuppressed:
		if action.Result != nil {
			return errors.New("suppressed outbox action contains a result")
		}
	default:
		return fmt.Errorf("unknown durable action state %q", action.State)
	}
	return nil
}

func validOutboxRequestLifetime(entry outboxEntry) bool {
	if entry.RequestReceivedAt == 0 && entry.RequestExpiresAt == 0 {
		return true
	}
	return entry.RequestReceivedAt > 0 && entry.RequestExpiresAt > entry.RequestReceivedAt
}

func outboxRequestExpired(entry outboxEntry, now time.Time) bool {
	if entry.State != outboxReceived {
		return false
	}
	if entry.RequestReceivedAt <= 0 || entry.RequestExpiresAt <= entry.RequestReceivedAt {
		return true
	}
	return now.UnixNano() >= entry.RequestExpiresAt
}

func validateOutboxEntry(entry outboxEntry) error {
	if entry.Version != outboxVersion {
		return fmt.Errorf("unknown outbox version %d", entry.Version)
	}
	if entry.MessageID == "" || len(entry.MessageID) > maxOutboxIDBytes {
		return errors.New("outbox message_id is empty or oversized")
	}
	if entry.ReplyUUID != messageUUID(entry.MessageID) {
		return errors.New("outbox reply UUID does not match message_id")
	}
	if !validACKStatus(entry.ACKStatus) {
		return fmt.Errorf("invalid outbox ACK status %q", entry.ACKStatus)
	}
	if err := validateDurableAction(entry.MessageID, entry.Action); err != nil {
		return err
	}
	if !validOutboxRequestLifetime(entry) {
		return errors.New("outbox request lifetime is invalid")
	}
	switch entry.State {
	case outboxReceived:
		if entry.Order == 0 {
			return errors.New("received outbox order must be non-zero")
		}
		if entry.ChatID == "" || len(entry.ChatID) > maxOutboxIDBytes ||
			entry.SessionKey == "" || len(entry.SessionKey) > maxOutboxIDBytes ||
			len(entry.Text) == 0 || len(entry.Text) > maxIncomingTextBytes || !utf8.Valid(entry.Text) {
			return errors.New("received outbox routing or text is empty, invalid, or oversized")
		}
		if len(entry.Answer) != 0 {
			return errors.New("received outbox entry contains answered fields")
		}
		if entry.Action == nil && entry.PersistHistory {
			return errors.New("uninterpreted outbox entry persists history")
		}
		if entry.Action != nil {
			if entry.Action.State == durableActionUncertain {
				return errors.New("received outbox entry contains uncertain action")
			}
			if !entry.PersistHistory {
				return errors.New("durable action intent lost model-success binding")
			}
		}
		if entry.DeliveredAt != 0 || entry.ExpiresAt != 0 {
			return errors.New("received outbox entry contains tombstone times")
		}
	case outboxAnswered:
		if entry.Order == 0 {
			return errors.New("answered outbox order must be non-zero")
		}
		if entry.ChatID == "" || len(entry.ChatID) > maxOutboxIDBytes ||
			entry.SessionKey == "" || len(entry.SessionKey) > maxOutboxIDBytes ||
			len(entry.Text) == 0 || len(entry.Text) > maxIncomingTextBytes || !utf8.Valid(entry.Text) {
			return errors.New("answered outbox routing or text is empty, invalid, or oversized")
		}
		if len(entry.Answer) == 0 || len(entry.Answer) > maxFinalTextBytes || !utf8.Valid(entry.Answer) {
			return errors.New("answered outbox entry has an invalid answer")
		}
		if entry.Action != nil {
			switch entry.Action.State {
			case durableActionResult:
				if !entry.PersistHistory {
					return errors.New("answered action result lost model-success binding")
				}
			case durableActionUncertain, durableActionSuppressed:
				if entry.PersistHistory {
					return errors.New("unfinished action must not enter model history")
				}
			default:
				return errors.New("answered outbox entry contains unfinished action")
			}
		}
		if entry.DeliveredAt != 0 || entry.ExpiresAt != 0 {
			return errors.New("answered outbox entry contains tombstone times")
		}
	case outboxDelivered:
		if entry.Order != 0 {
			return errors.New("delivered tombstone must not retain outbox order")
		}
		if entry.ChatID != "" || entry.SessionKey != "" || len(entry.Text) != 0 ||
			len(entry.Answer) != 0 || entry.PersistHistory || entry.Action != nil {
			return errors.New("delivered tombstone contains message body or routing data")
		}
		if entry.RequestReceivedAt != 0 || entry.RequestExpiresAt != 0 {
			return errors.New("delivered tombstone contains request lifetime")
		}
		if entry.DeliveredAt <= 0 || entry.ExpiresAt <= entry.DeliveredAt {
			return errors.New("delivered tombstone has invalid lifetime")
		}
	default:
		return fmt.Errorf("unknown outbox state %q", entry.State)
	}
	return nil
}

func marshalOutboxEntry(entry outboxEntry, maxBytes int64) ([]byte, error) {
	normalizeOutboxEntry(&entry)
	if err := validateOutboxEntry(entry); err != nil {
		return nil, err
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("outbox entry exceeds %d bytes", maxBytes)
	}
	return data, nil
}

func outboxEntryCharge(entry outboxEntry, size, maxEntryBytes int64) (int64, error) {
	if entry.State == outboxAnswered || entry.State == outboxDelivered {
		return size, nil
	}
	worstAnswered := entry
	worstAnswered.State = outboxAnswered
	worstAnswered.Answer = make([]byte, maxFinalTextBytes)
	worstAnswered.PersistHistory = true
	if worstAnswered.Action != nil {
		worstResult := &hardwareActionResult{
			OK: true, Service: "p1f-hwsvc", ActionProtocolVersion: actionProtocolVersion,
			RequestID: worstAnswered.Action.RequestID, Action: worstAnswered.Action.Action,
			Status: "completed", Reason: "ok", Generation: ^uint(0),
		}
		if worstAnswered.Action.Action == "device-status" {
			worstResult.DeviceStatus = worstCaseDeviceStatusSummary()
		} else {
			worstResult.CameraState = strings.Repeat("x", 64)
			worstResult.CameraReady = true
			worstResult.CameraConfigured = true
			worstResult.Frames = ^uint(0)
			worstResult.Width = ^uint(0)
			worstResult.Height = ^uint(0)
			worstResult.AverageIntervalUS = ^uint64(0)
			worstResult.LumaMean = ^uint64(0)
			worstResult.LumaDeltaMeanX1000 = ^uint64(0)
		}
		worstAnswered.Action = &durableAction{
			State: durableActionResult, RequestID: worstAnswered.Action.RequestID,
			Action: worstAnswered.Action.Action,
			Result: worstResult,
		}
	}
	data, err := marshalOutboxEntry(worstAnswered, maxEntryBytes)
	if err != nil {
		return 0, fmt.Errorf("reserve worst-case outbox answer: %w", err)
	}
	return int64(len(data)), nil
}

func decodeOutboxEntry(data []byte) (outboxEntry, error) {
	var entry outboxEntry
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entry); err != nil {
		return outboxEntry{}, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		return outboxEntry{}, fmt.Errorf("trailing outbox JSON: %w", err)
	}
	normalizeOutboxEntry(&entry)
	if err := validateOutboxEntry(entry); err != nil {
		return outboxEntry{}, err
	}
	return entry, nil
}

func newDiskOutbox(stateDir string) (*diskOutbox, error) {
	return newDiskOutboxWithStorageLimits(
		stateDir, maxOutboxEntries, maxOutboxBytes, maxOutboxEntryBytes,
		maxDeliveredEntries, maxDeliveredBytes, maxPersistentOutboxBytes,
		deliveredTombstoneTTL, time.Now,
	)
}

func newDiskOutboxWithLimits(
	stateDir string,
	maxEntries int,
	maxBytes, maxEntryBytes int64,
) (*diskOutbox, error) {
	return newDiskOutboxWithAllLimits(
		stateDir, maxEntries, maxBytes, maxEntryBytes,
		maxDeliveredEntries, maxDeliveredBytes, deliveredTombstoneTTL, time.Now,
	)
}

func newDiskOutboxWithAllLimits(
	stateDir string,
	maxEntries int,
	maxBytes, maxEntryBytes int64,
	maxDelivered int,
	maxDeliveredBytes int64,
	deliveredTTL time.Duration,
	now func() time.Time,
) (*diskOutbox, error) {
	committedActiveBytes := maxBytes - maxEntryBytes
	return newDiskOutboxWithStorageLimits(
		stateDir, maxEntries, maxBytes, maxEntryBytes,
		maxDelivered, maxDeliveredBytes, committedActiveBytes+maxDeliveredBytes,
		deliveredTTL, now,
	)
}

func newDiskOutboxWithStorageLimits(
	stateDir string,
	maxEntries int,
	maxBytes, maxEntryBytes int64,
	maxDelivered int,
	maxDeliveredBytes, maxPersistentBytes int64,
	deliveredTTL time.Duration,
	now func() time.Time,
) (*diskOutbox, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("runtime state_dir is required for the P1F outbox")
	}
	if maxEntries <= 0 || maxBytes <= 0 || maxEntryBytes <= 0 || maxEntryBytes >= maxBytes ||
		maxDelivered <= 0 || maxDeliveredBytes <= 0 || maxPersistentBytes <= 0 ||
		deliveredTTL <= 0 || now == nil {
		return nil, errors.New("invalid outbox limits")
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, fmt.Errorf("create runtime state directory: %w", err)
	}
	directory := filepath.Join(stateDir, outboxDirectoryName)
	if err := os.Mkdir(directory, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, fmt.Errorf("create outbox directory: %w", err)
	}
	info, err := os.Lstat(directory)
	if err != nil {
		return nil, fmt.Errorf("inspect outbox directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, errors.New("outbox path must be a real directory")
	}
	if info.Mode().Perm() != 0700 {
		return nil, fmt.Errorf("outbox directory permissions are %04o, want 0700", info.Mode().Perm())
	}
	outbox := &diskOutbox{
		dir: directory, maxEntries: maxEntries, maxBytes: maxBytes,
		maxEntryBytes: maxEntryBytes, nextOrder: 1,
		maxDeliveredEntries: maxDelivered, maxDeliveredBytes: maxDeliveredBytes,
		maxPersistentBytes: maxPersistentBytes,
		deliveredTTL:       deliveredTTL, now: now, records: make(map[string]outboxRecord),
	}
	if err := outbox.scanLocked(); err != nil {
		return nil, err
	}
	return outbox, nil
}

func syncDirectory(directory string) error {
	fd, err := syscall.Open(directory,
		syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), directory)
	if file == nil {
		syscall.Close(fd)
		return errors.New("wrap outbox directory descriptor")
	}
	defer file.Close()
	return file.Sync()
}

func (o *diskOutbox) openVerifiedFileLocked(fileName string, allowEmpty bool) (*os.File, os.FileInfo, error) {
	path := filepath.Join(o.dir, fileName)
	fd, err := syscall.Open(path,
		syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open outbox file %q without following links: %w", fileName, err)
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		syscall.Close(fd)
		return nil, nil, errors.New("wrap outbox file descriptor")
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, fmt.Errorf("stat outbox file %q: %w", fileName, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok {
		file.Close()
		return nil, nil, fmt.Errorf("outbox file %q is not regular", fileName)
	}
	if info.Mode().Perm() != 0600 {
		file.Close()
		return nil, nil, fmt.Errorf("outbox file %q permissions are %04o, want 0600", fileName, info.Mode().Perm())
	}
	if stat.Nlink != 1 {
		file.Close()
		return nil, nil, fmt.Errorf("outbox file %q link count is %d, want 1", fileName, stat.Nlink)
	}
	if (!allowEmpty && info.Size() == 0) || info.Size() < 0 || info.Size() > o.maxEntryBytes {
		file.Close()
		return nil, nil, fmt.Errorf("outbox file %q size %d is invalid for limit %d", fileName, info.Size(), o.maxEntryBytes)
	}
	return file, info, nil
}

func (o *diskOutbox) loadFileLocked(fileName string) (outboxEntry, int64, error) {
	file, info, err := o.openVerifiedFileLocked(fileName, false)
	if err != nil {
		return outboxEntry{}, 0, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, o.maxEntryBytes+1))
	if err != nil {
		return outboxEntry{}, 0, fmt.Errorf("read outbox file %q: %w", fileName, err)
	}
	if int64(len(data)) > o.maxEntryBytes {
		return outboxEntry{}, 0, fmt.Errorf("outbox file %q exceeds %d bytes", fileName, o.maxEntryBytes)
	}
	entry, err := decodeOutboxEntry(data)
	if err != nil {
		return outboxEntry{}, 0, fmt.Errorf("decode outbox file %q: %w", fileName, err)
	}
	if outboxFileName(entry.MessageID) != fileName {
		return outboxEntry{}, 0, fmt.Errorf("outbox file %q does not match message_id", fileName)
	}
	return entry, info.Size(), nil
}

func (o *diskOutbox) scanLocked() error {
	directoryEntries, err := os.ReadDir(o.dir)
	if err != nil {
		return fmt.Errorf("scan outbox directory: %w", err)
	}
	orders := make(map[uint64]string)
	removedFile := false
	for _, directoryEntry := range directoryEntries {
		fileName := directoryEntry.Name()
		if validOutboxTempName(fileName) {
			file, _, err := o.openVerifiedFileLocked(fileName, true)
			if err != nil {
				return fmt.Errorf("reject unsafe outbox temp file: %w", err)
			}
			file.Close()
			if err := os.Remove(filepath.Join(o.dir, fileName)); err != nil {
				return fmt.Errorf("remove stale outbox temp file %q: %w", fileName, err)
			}
			removedFile = true
			continue
		}
		if !validOutboxFileName(fileName) {
			return fmt.Errorf("unknown outbox file %q", fileName)
		}
		entry, size, err := o.loadFileLocked(fileName)
		if err != nil {
			return err
		}
		if entry.State == outboxDelivered && o.now().UnixNano() >= entry.ExpiresAt {
			if err := os.Remove(filepath.Join(o.dir, fileName)); err != nil {
				return fmt.Errorf("remove expired delivered tombstone %q: %w", fileName, err)
			}
			removedFile = true
			continue
		}
		if outboxRequestExpired(entry, o.now()) {
			if err := o.expireReceivedEntryLocked(entry); err != nil {
				return fmt.Errorf("expire stale outbox request %q: %w", fileName, err)
			}
			continue
		}
		if _, exists := o.records[entry.MessageID]; exists {
			return fmt.Errorf("duplicate outbox message_id %q", entry.MessageID)
		}
		if entry.State != outboxDelivered {
			if previous, exists := orders[entry.Order]; exists {
				return fmt.Errorf("duplicate outbox order %d in %q and %q", entry.Order, previous, fileName)
			}
			orders[entry.Order] = fileName
		}
		charge, err := outboxEntryCharge(entry, size, o.maxEntryBytes)
		if err != nil {
			return fmt.Errorf("charge outbox file %q: %w", fileName, err)
		}
		o.records[entry.MessageID] = outboxRecord{
			fileName: fileName, size: size, charge: charge, order: entry.Order, state: entry.State,
		}
		if entry.State == outboxDelivered {
			if size > maxDeliveredTombstoneBytes {
				return fmt.Errorf("delivered tombstone %q exceeds %d bytes", fileName, maxDeliveredTombstoneBytes)
			}
			o.deliveredCount++
			o.deliveredBytes += size
			if o.deliveredCount > o.maxDeliveredEntries || o.deliveredBytes > o.maxDeliveredBytes {
				return fmt.Errorf("%w while scanning: entries=%d bytes=%d",
					errDeliveredFull, o.deliveredCount, o.deliveredBytes)
			}
		} else {
			o.activeCount++
			o.totalBytes += size
			o.chargedBytes += charge
			if o.activeCount > o.maxEntries || o.totalBytes > o.maxBytes-o.maxEntryBytes ||
				o.chargedBytes > o.maxBytes-o.maxEntryBytes {
				return fmt.Errorf("%w while scanning: entries=%d bytes=%d charged=%d",
					errOutboxFull, o.activeCount, o.totalBytes, o.chargedBytes)
			}
			if entry.Order == ^uint64(0) {
				return errors.New("outbox order exhausted")
			}
			if entry.Order >= o.nextOrder {
				o.nextOrder = entry.Order + 1
			}
		}
		if o.totalBytes+o.deliveredBytes > o.maxPersistentBytes {
			return fmt.Errorf("%w while scanning: active=%d delivered=%d limit=%d",
				errOutboxStorageFull, o.totalBytes, o.deliveredBytes, o.maxPersistentBytes)
		}
	}
	if removedFile {
		if err := syncDirectory(o.dir); err != nil {
			return fmt.Errorf("sync outbox after temp cleanup: %w", err)
		}
	}
	return nil
}

func (o *diskOutbox) writeEntryLocked(entry outboxEntry) error {
	data, err := marshalOutboxEntry(entry, o.maxEntryBytes)
	if err != nil {
		return err
	}
	oldRecord, exists := o.records[entry.MessageID]
	newCharge, err := outboxEntryCharge(entry, int64(len(data)), o.maxEntryBytes)
	if err != nil {
		return err
	}
	projectedActiveCount := o.activeCount
	projectedActiveBytes := o.totalBytes
	projectedCharge := o.chargedBytes
	projectedDeliveredCount := o.deliveredCount
	projectedDeliveredBytes := o.deliveredBytes
	if exists {
		if oldRecord.state == outboxDelivered {
			projectedDeliveredCount--
			projectedDeliveredBytes -= oldRecord.size
		} else {
			projectedActiveCount--
			projectedActiveBytes -= oldRecord.size
			projectedCharge -= oldRecord.charge
		}
	}
	if entry.State == outboxDelivered {
		if len(data) > maxDeliveredTombstoneBytes {
			return fmt.Errorf("delivered tombstone exceeds %d bytes", maxDeliveredTombstoneBytes)
		}
		if projectedDeliveredBytes+int64(len(data)) > o.maxDeliveredBytes {
			return fmt.Errorf("%w: atomic write bytes=%d limit=%d",
				errDeliveredFull, projectedDeliveredBytes+int64(len(data)), o.maxDeliveredBytes)
		}
		projectedDeliveredCount++
		projectedDeliveredBytes += int64(len(data))
	} else {
		if projectedActiveBytes+int64(len(data)) > o.maxBytes {
			return fmt.Errorf("%w: atomic write bytes=%d limit=%d",
				errOutboxFull, projectedActiveBytes+int64(len(data)), o.maxBytes)
		}
		projectedActiveCount++
		projectedActiveBytes += int64(len(data))
		projectedCharge += newCharge
	}
	committedLimit := o.maxBytes - o.maxEntryBytes
	if projectedActiveCount > o.maxEntries || projectedActiveBytes > committedLimit ||
		projectedCharge > committedLimit {
		return fmt.Errorf("%w: reserved bytes=%d limit=%d", errOutboxFull, projectedCharge, committedLimit)
	}
	if projectedDeliveredCount > o.maxDeliveredEntries || projectedDeliveredBytes > o.maxDeliveredBytes {
		return fmt.Errorf("%w: entries=%d bytes=%d", errDeliveredFull,
			projectedDeliveredCount, projectedDeliveredBytes)
	}
	if projectedActiveBytes+projectedDeliveredBytes > o.maxPersistentBytes {
		return fmt.Errorf("%w: active=%d delivered=%d limit=%d", errOutboxStorageFull,
			projectedActiveBytes, projectedDeliveredBytes, o.maxPersistentBytes)
	}

	fileName := outboxFileName(entry.MessageID)
	temp, err := os.CreateTemp(o.dir, ".tmp-"+strings.TrimSuffix(fileName, ".json")+"-")
	if err != nil {
		return fmt.Errorf("create outbox temp file: %w", err)
	}
	tempName := temp.Name()
	renamed := false
	defer func() {
		if !renamed {
			temp.Close()
			_ = os.Remove(tempName)
		}
	}()
	if err := temp.Chmod(0600); err != nil {
		return fmt.Errorf("chmod outbox temp file: %w", err)
	}
	if _, err := io.Copy(temp, bytes.NewReader(data)); err != nil {
		return fmt.Errorf("write outbox temp file: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync outbox temp file: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close outbox temp file: %w", err)
	}
	if err := os.Rename(tempName, filepath.Join(o.dir, fileName)); err != nil {
		return fmt.Errorf("replace outbox entry: %w", err)
	}
	renamed = true
	if exists {
		if oldRecord.state == outboxDelivered {
			o.deliveredCount--
			o.deliveredBytes -= oldRecord.size
		} else {
			o.activeCount--
			o.totalBytes -= oldRecord.size
			o.chargedBytes -= oldRecord.charge
		}
	}
	newRecord := outboxRecord{
		fileName: fileName, size: int64(len(data)), charge: newCharge,
		order: entry.Order, state: entry.State,
	}
	o.records[entry.MessageID] = newRecord
	if entry.State == outboxDelivered {
		o.deliveredCount++
		o.deliveredBytes += newRecord.size
	} else {
		o.activeCount++
		o.totalBytes += newRecord.size
		o.chargedBytes += newRecord.charge
	}
	if err := syncDirectory(o.dir); err != nil {
		return fmt.Errorf("sync outbox directory: %w", err)
	}
	return nil
}

func (o *diskOutbox) expireReceivedEntryLocked(entry outboxEntry) error {
	if entry.State != outboxReceived || entry.MessageID == "" {
		return errors.New("only a received outbox request can expire")
	}
	now := o.now()
	tombstone := outboxEntry{
		Version: outboxVersion, State: outboxDelivered,
		MessageID: entry.MessageID, ReplyUUID: entry.ReplyUUID, ACKStatus: entry.ACKStatus,
		DeliveredAt: now.UnixNano(), ExpiresAt: now.Add(o.deliveredTTL).UnixNano(),
	}
	return o.writeEntryLocked(tombstone)
}

func (o *diskOutbox) expireReceived(messageID string) (bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	record, exists := o.records[messageID]
	if !exists || record.state != outboxReceived {
		return false, nil
	}
	entry, _, err := o.loadFileLocked(record.fileName)
	if err != nil {
		return false, err
	}
	if !outboxRequestExpired(entry, o.now()) {
		return false, nil
	}
	if err := o.expireReceivedEntryLocked(entry); err != nil {
		return false, err
	}
	return true, nil
}

func (o *diskOutbox) persistReceived(message routedMessage) (outboxEntry, bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if record, exists := o.records[message.messageID]; exists {
		entry, _, err := o.loadFileLocked(record.fileName)
		if err != nil {
			return outboxEntry{}, false, err
		}
		if entry.ChatID != message.chatID || entry.SessionKey != message.sessionKey ||
			!bytes.Equal(entry.Text, []byte(message.text)) {
			return outboxEntry{}, false, fmt.Errorf("duplicate message_id %q has different content", message.messageID)
		}
		return entry, true, nil
	}
	if o.nextOrder == 0 || o.nextOrder == ^uint64(0) {
		return outboxEntry{}, false, errors.New("outbox order exhausted")
	}
	now := o.now()
	entry := outboxEntry{
		Version: outboxVersion, State: outboxReceived, Order: o.nextOrder,
		MessageID: message.messageID, ReplyUUID: messageUUID(message.messageID),
		ACKStatus: p1fws.ACKPending, ChatID: message.chatID,
		SessionKey: message.sessionKey, Text: []byte(message.text),
		RequestReceivedAt: now.UnixNano(),
		RequestExpiresAt:  now.Add(activeRequestTTL).UnixNano(),
	}
	err := o.writeEntryLocked(entry)
	if _, persisted := o.records[message.messageID]; persisted {
		o.nextOrder++
	}
	if err != nil {
		return outboxEntry{}, false, err
	}
	return entry, false, nil
}

func (o *diskOutbox) load(messageID string) (outboxEntry, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.pruneExpiredDeliveredLocked(o.now()); err != nil {
		return outboxEntry{}, err
	}
	record, exists := o.records[messageID]
	if !exists {
		return outboxEntry{}, fmt.Errorf("outbox message %q is missing", messageID)
	}
	entry, size, err := o.loadFileLocked(record.fileName)
	if err != nil {
		return outboxEntry{}, err
	}
	if size != record.size || entry.Order != record.order || entry.State != record.state {
		return outboxEntry{}, fmt.Errorf("outbox message %q changed outside the runtime", messageID)
	}
	return entry, nil
}

func (o *diskOutbox) markAnswered(messageID, answer string, persistHistory bool) (outboxEntry, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	record, exists := o.records[messageID]
	if !exists {
		return outboxEntry{}, fmt.Errorf("outbox message %q is missing", messageID)
	}
	entry, _, err := o.loadFileLocked(record.fileName)
	if err != nil {
		return outboxEntry{}, err
	}
	if entry.State == outboxAnswered {
		if !bytes.Equal(entry.Answer, []byte(answer)) || entry.PersistHistory != persistHistory {
			return outboxEntry{}, fmt.Errorf("answered outbox message %q changed", messageID)
		}
		return entry, nil
	}
	if entry.State != outboxReceived {
		return outboxEntry{}, fmt.Errorf("outbox message %q cannot transition from %q", messageID, entry.State)
	}
	entry.State = outboxAnswered
	entry.Answer = []byte(answer)
	entry.PersistHistory = persistHistory
	if err := o.writeEntryLocked(entry); err != nil {
		return outboxEntry{}, err
	}
	return entry, nil
}

func (o *diskOutbox) markActionIntent(messageID, action string) (outboxEntry, error) {
	if !allowedSemanticAction(action) {
		return outboxEntry{}, errors.New("cannot persist a non-allowlisted action")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	record, exists := o.records[messageID]
	if !exists {
		return outboxEntry{}, fmt.Errorf("outbox message %q is missing", messageID)
	}
	entry, _, err := o.loadFileLocked(record.fileName)
	if err != nil {
		return outboxEntry{}, err
	}
	requestID := hardwareActionRequestID(messageID)
	if entry.Action != nil {
		if entry.Action.RequestID != requestID || entry.Action.Action != action {
			return outboxEntry{}, fmt.Errorf("outbox action intent %q changed", messageID)
		}
		return entry, nil
	}
	if entry.State != outboxReceived {
		return outboxEntry{}, fmt.Errorf("outbox message %q cannot add action intent from %q", messageID, entry.State)
	}
	entry.Action = &durableAction{
		State: durableActionIntent, RequestID: requestID, Action: action,
	}
	entry.PersistHistory = true
	if err := o.writeEntryLocked(entry); err != nil {
		return outboxEntry{}, err
	}
	return entry, nil
}

func (o *diskOutbox) markActionResult(messageID string, result hardwareActionResult) (outboxEntry, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	record, exists := o.records[messageID]
	if !exists {
		return outboxEntry{}, fmt.Errorf("outbox message %q is missing", messageID)
	}
	entry, _, err := o.loadFileLocked(record.fileName)
	if err != nil {
		return outboxEntry{}, err
	}
	if entry.State != outboxReceived || entry.Action == nil {
		return outboxEntry{}, fmt.Errorf("outbox message %q has no active action intent", messageID)
	}
	if err := validHardwareActionResult(result, entry.Action.RequestID, entry.Action.Action); err != nil {
		return outboxEntry{}, err
	}
	if entry.Action.State == durableActionResult {
		if entry.Action.Result == nil || *entry.Action.Result != result {
			return outboxEntry{}, fmt.Errorf("outbox action result %q changed", messageID)
		}
		return entry, nil
	}
	if entry.Action.State != durableActionIntent {
		return outboxEntry{}, fmt.Errorf("outbox action %q cannot complete from %q", messageID, entry.Action.State)
	}
	entry.Action.State = durableActionResult
	entry.Action.Result = &result
	if err := o.writeEntryLocked(entry); err != nil {
		return outboxEntry{}, err
	}
	return entry, nil
}

func (o *diskOutbox) markActionUncertain(messageID, answer string) (outboxEntry, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	record, exists := o.records[messageID]
	if !exists {
		return outboxEntry{}, fmt.Errorf("outbox message %q is missing", messageID)
	}
	entry, _, err := o.loadFileLocked(record.fileName)
	if err != nil {
		return outboxEntry{}, err
	}
	if entry.State == outboxAnswered && entry.Action != nil &&
		entry.Action.State == durableActionUncertain {
		if !bytes.Equal(entry.Answer, []byte(answer)) || entry.PersistHistory {
			return outboxEntry{}, fmt.Errorf("uncertain outbox action %q changed", messageID)
		}
		return entry, nil
	}
	if entry.State != outboxReceived || entry.Action == nil ||
		entry.Action.State != durableActionIntent {
		return outboxEntry{}, fmt.Errorf("outbox action %q cannot become uncertain", messageID)
	}
	entry.State = outboxAnswered
	entry.Action.State = durableActionUncertain
	entry.Answer = []byte(answer)
	entry.PersistHistory = false
	if err := o.writeEntryLocked(entry); err != nil {
		return outboxEntry{}, err
	}
	return entry, nil
}

func (o *diskOutbox) markActionSuppressed(messageID, answer string) (outboxEntry, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	record, exists := o.records[messageID]
	if !exists {
		return outboxEntry{}, fmt.Errorf("outbox message %q is missing", messageID)
	}
	entry, _, err := o.loadFileLocked(record.fileName)
	if err != nil {
		return outboxEntry{}, err
	}
	if entry.State == outboxAnswered && entry.Action != nil &&
		entry.Action.State == durableActionSuppressed {
		if !bytes.Equal(entry.Answer, []byte(answer)) || entry.PersistHistory {
			return outboxEntry{}, fmt.Errorf("suppressed outbox action %q changed", messageID)
		}
		return entry, nil
	}
	if entry.State != outboxReceived || entry.Action == nil ||
		entry.Action.State != durableActionIntent {
		return outboxEntry{}, fmt.Errorf("outbox action %q cannot be suppressed", messageID)
	}
	entry.State = outboxAnswered
	entry.Action.State = durableActionSuppressed
	entry.Answer = []byte(answer)
	entry.PersistHistory = false
	if err := o.writeEntryLocked(entry); err != nil {
		return outboxEntry{}, err
	}
	return entry, nil
}

func (o *diskOutbox) markACK(messageID, replyUUID string, status p1fws.ACKStatus) (bool, error) {
	if replyUUID != messageUUID(messageID) || !validACKStatus(status) {
		return false, errors.New("invalid outbox ACK binding")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.pruneExpiredDeliveredLocked(o.now()); err != nil {
		return false, err
	}
	record, exists := o.records[messageID]
	if !exists {
		return false, nil
	}
	entry, _, err := o.loadFileLocked(record.fileName)
	if err != nil {
		return false, err
	}
	if entry.ReplyUUID != replyUUID {
		return false, fmt.Errorf("outbox message %q has a different reply UUID", messageID)
	}
	if entry.ACKStatus == status {
		return true, nil
	}
	entry.ACKStatus = status
	if err := o.writeEntryLocked(entry); err != nil {
		return false, err
	}
	return true, nil
}

func (o *diskOutbox) contains(messageID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, exists := o.records[messageID]
	return exists
}

func (o *diskOutbox) pruneExpiredDeliveredLocked(now time.Time) error {
	removed := false
	for messageID, record := range o.records {
		if record.state != outboxDelivered {
			continue
		}
		entry, size, err := o.loadFileLocked(record.fileName)
		if err != nil {
			return err
		}
		if size != record.size || entry.State != outboxDelivered {
			return fmt.Errorf("delivered tombstone %q changed outside the runtime", messageID)
		}
		if now.UnixNano() < entry.ExpiresAt {
			continue
		}
		if err := os.Remove(filepath.Join(o.dir, record.fileName)); err != nil {
			return fmt.Errorf("remove expired delivered tombstone %q: %w", messageID, err)
		}
		delete(o.records, messageID)
		o.deliveredCount--
		o.deliveredBytes -= record.size
		removed = true
	}
	if removed {
		if err := syncDirectory(o.dir); err != nil {
			return fmt.Errorf("sync expired delivered tombstone cleanup: %w", err)
		}
	}
	return nil
}

func (o *diskOutbox) delivered(messageID string) (outboxEntry, bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.pruneExpiredDeliveredLocked(o.now()); err != nil {
		return outboxEntry{}, false, err
	}
	record, exists := o.records[messageID]
	if !exists || record.state != outboxDelivered {
		return outboxEntry{}, false, nil
	}
	entry, size, err := o.loadFileLocked(record.fileName)
	if err != nil {
		return outboxEntry{}, false, err
	}
	if size != record.size || entry.State != outboxDelivered {
		return outboxEntry{}, false, fmt.Errorf("delivered tombstone %q changed outside the runtime", messageID)
	}
	return entry, true, nil
}

func (o *diskOutbox) reserveDeliveredCapacity() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.pruneExpiredDeliveredLocked(o.now()); err != nil {
		return err
	}
	reservedEntries := o.deliveredCount + o.activeCount + 1
	reservedBytes := o.deliveredBytes + int64(o.activeCount+1)*maxDeliveredTombstoneBytes
	if reservedEntries > o.maxDeliveredEntries || reservedBytes > o.maxDeliveredBytes {
		return fmt.Errorf("%w: reserved entries=%d bytes=%d", errDeliveredFull,
			reservedEntries, reservedBytes)
	}
	if reservedBytes > o.maxPersistentBytes {
		return fmt.Errorf("%w: reserved delivered bytes=%d limit=%d",
			errOutboxStorageFull, reservedBytes, o.maxPersistentBytes)
	}
	return nil
}

func (o *diskOutbox) validateDeliveredReservations() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.pruneExpiredDeliveredLocked(o.now()); err != nil {
		return err
	}
	reservedEntries := o.deliveredCount + o.activeCount
	reservedBytes := o.deliveredBytes + int64(o.activeCount)*maxDeliveredTombstoneBytes
	if reservedEntries > o.maxDeliveredEntries || reservedBytes > o.maxDeliveredBytes {
		return fmt.Errorf("%w: recovered entries=%d bytes=%d", errDeliveredFull,
			reservedEntries, reservedBytes)
	}
	if reservedBytes > o.maxPersistentBytes {
		return fmt.Errorf("%w: recovered delivered bytes=%d limit=%d",
			errOutboxStorageFull, reservedBytes, o.maxPersistentBytes)
	}
	return nil
}

func (o *diskOutbox) markDelivered(messageID, replyUUID string) (bool, error) {
	if replyUUID != messageUUID(messageID) {
		return false, errors.New("invalid delivered tombstone reply UUID")
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.pruneExpiredDeliveredLocked(o.now()); err != nil {
		return false, err
	}
	record, exists := o.records[messageID]
	if !exists {
		return false, fmt.Errorf("outbox message %q is missing", messageID)
	}
	entry, _, err := o.loadFileLocked(record.fileName)
	if err != nil {
		return false, err
	}
	if entry.ReplyUUID != replyUUID {
		return false, fmt.Errorf("outbox message %q has a different reply UUID", messageID)
	}
	if entry.State == outboxDelivered {
		return false, nil
	}
	if entry.State != outboxAnswered {
		return false, fmt.Errorf("outbox message %q cannot become delivered from %q", messageID, entry.State)
	}
	now := o.now()
	tombstone := outboxEntry{
		Version: outboxVersion, State: outboxDelivered,
		MessageID: messageID, ReplyUUID: replyUUID, ACKStatus: entry.ACKStatus,
		DeliveredAt: now.UnixNano(), ExpiresAt: now.Add(o.deliveredTTL).UnixNano(),
	}
	if err := o.writeEntryLocked(tombstone); err != nil {
		return false, err
	}
	return true, nil
}

func (o *diskOutbox) removeState(messageID string, expectedState outboxState) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	record, exists := o.records[messageID]
	if !exists {
		return nil
	}
	entry, _, err := o.loadFileLocked(record.fileName)
	if err != nil {
		return err
	}
	if entry.State != expectedState {
		return fmt.Errorf("outbox message %q is %q, want %q", messageID, entry.State, expectedState)
	}
	if err := os.Remove(filepath.Join(o.dir, record.fileName)); err != nil {
		return fmt.Errorf("remove outbox message %q: %w", messageID, err)
	}
	delete(o.records, messageID)
	if record.state == outboxDelivered {
		o.deliveredCount--
		o.deliveredBytes -= record.size
	} else {
		o.activeCount--
		o.totalBytes -= record.size
		o.chargedBytes -= record.charge
	}
	if err := syncDirectory(o.dir); err != nil {
		return fmt.Errorf("sync delivered outbox removal: %w", err)
	}
	return nil
}

func (o *diskOutbox) removeAnswered(messageID string) error {
	return o.removeState(messageID, outboxAnswered)
}

func (o *diskOutbox) pendingMessageIDs() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	result := make([]string, 0, o.activeCount)
	for messageID, record := range o.records {
		if record.state == outboxDelivered {
			continue
		}
		result = append(result, messageID)
	}
	sort.Slice(result, func(i, j int) bool {
		left := o.records[result[i]]
		right := o.records[result[j]]
		if left.order != right.order {
			return left.order < right.order
		}
		return left.fileName < right.fileName
	})
	return result
}

func (o *diskOutbox) stats() (int, int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.activeCount, o.totalBytes
}

func (o *diskOutbox) deliveredStats() (int, int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.deliveredCount, o.deliveredBytes
}

func routeFeishuMessage(event feishuEvent, botOpenID string) (routedMessage, bool) {
	message := event.Event.Message
	if message.MessageType != "text" || message.ChatID == "" || len(message.ChatID) > maxOutboxIDBytes {
		return routedMessage{}, false
	}

	sessionKey := ""
	switch message.ChatType {
	case "p2p":
		senderID := event.Event.Sender.SenderID.OpenID
		if senderID != "" {
			sessionKey = "p2p:" + senderID
		} else {
			sessionKey = message.ChatID
		}
	case "group":
		if !mentionsOpenID(message.Mentions, botOpenID) {
			return routedMessage{}, false
		}
		sessionKey = "group:" + message.ChatID
	default:
		return routedMessage{}, false
	}

	text := stripMentions(messageText(message.Content), message.Mentions)
	if text == "" || len(text) > maxIncomingTextBytes ||
		len(message.MessageID) > maxOutboxIDBytes || len(sessionKey) > maxOutboxIDBytes {
		return routedMessage{}, false
	}
	return routedMessage{
		messageID: message.MessageID, chatID: message.ChatID,
		sessionKey: sessionKey, text: text,
	}, true
}

func (s *service) handlePayload(ctx context.Context, payload []byte) error {
	_, err := s.handlePayloadDelivery(ctx, payload)
	return err
}

func (s *service) handlePayloadDelivery(ctx context.Context, payload []byte) (p1fws.Delivery, error) {
	if err := ctx.Err(); err != nil {
		return p1fws.Delivery{}, err
	}
	if s.encrypt != "" {
		return p1fws.Delivery{}, errors.New("encrypt_key is not supported by the P1F minimal runtime")
	}
	var event feishuEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return p1fws.Delivery{}, err
	}
	if event.Header.EventType != "im.message.receive_v1" {
		return p1fws.Delivery{}, nil
	}
	if s.verify != "" && event.Header.Token != s.verify {
		return p1fws.Delivery{}, errors.New("feishu verification token mismatch")
	}
	message, ok := routeFeishuMessage(event, s.botOpenID)
	if !ok {
		return p1fws.Delivery{}, nil
	}
	if message.messageID == "" {
		return p1fws.Delivery{}, errors.New("feishu text event is missing message_id")
	}
	if s.outbox == nil {
		return p1fws.Delivery{}, errors.New("P1F outbox is not initialized")
	}
	binding := deliveryBinding(message.messageID)
	s.admissionMu.Lock()
	defer s.admissionMu.Unlock()
	s.deliveryMu.Lock()
	tombstone, delivered, err := s.outbox.delivered(message.messageID)
	if err != nil {
		s.deliveryMu.Unlock()
		return p1fws.Delivery{}, fmt.Errorf("load delivered tombstone: %w", err)
	}
	if delivered {
		s.deliveryMu.Unlock()
		if tombstone.ReplyUUID != binding.ReplyUUID {
			return p1fws.Delivery{}, errors.New("delivered tombstone reply UUID mismatch")
		}
		return binding, nil
	}
	if !s.outbox.contains(message.messageID) {
		if err := s.outbox.reserveDeliveredCapacity(); err != nil {
			s.deliveryMu.Unlock()
			return p1fws.Delivery{}, err
		}
	}
	entry, alreadyPersisted, err := s.outbox.persistReceived(message)
	s.deliveryMu.Unlock()
	if err != nil {
		return p1fws.Delivery{}, fmt.Errorf("persist received message: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return p1fws.Delivery{}, err
	}
	switch s.deduper.begin(message.messageID) {
	case dedupeDuplicate:
		if !alreadyPersisted {
			if err := s.outbox.removeState(message.messageID, outboxReceived); err != nil {
				return p1fws.Delivery{}, fmt.Errorf("remove newly persisted duplicate: %w", err)
			}
		}
		return binding, nil
	case dedupeFull:
		return p1fws.Delivery{}, errors.New("message dedupe capacity reached")
	}
	if err := ctx.Err(); err != nil {
		s.deduper.abort(message.messageID)
		return p1fws.Delivery{}, err
	}
	if !s.queueOutboxEntry(entry) {
		s.deduper.abort(message.messageID)
		if err := ctx.Err(); err != nil {
			return p1fws.Delivery{}, err
		}
		return p1fws.Delivery{}, fmt.Errorf("session %q queue or text budget is full", message.sessionKey)
	}
	return binding, nil
}

func (s *service) observeACK(delivery p1fws.Delivery, status p1fws.ACKStatus) error {
	if delivery.MessageID == "" || delivery.ReplyUUID != messageUUID(delivery.MessageID) ||
		!validACKStatus(status) {
		return errors.New("invalid ACK delivery binding")
	}
	if s.outbox == nil {
		return errors.New("P1F outbox is not initialized")
	}
	s.deliveryMu.Lock()
	defer s.deliveryMu.Unlock()
	found, err := s.outbox.markACK(delivery.MessageID, delivery.ReplyUUID, status)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("ACK binding %q has no durable state", delivery.MessageID)
	}
	return nil
}

func (s *service) queueOutboxEntry(entry outboxEntry) bool {
	messageID := entry.MessageID
	chatID := entry.ChatID
	sessionKey := entry.SessionKey
	var messages []chatMessage
	var sessionReady bool
	return s.executor.submitPreparedText(sessionKey, string(entry.Text), func(userText string) {
		if s.model == nil {
			sessionReady = true
			return
		}
		messages, sessionReady = s.sessions.begin(sessionKey, s.modelSystemPrompt(), userText)
	}, func(userText string) {
		delivered := false
		defer func() {
			if delivered {
				s.deduper.complete(messageID)
			} else {
				s.deduper.abort(messageID)
			}
		}()
		delivered = s.processOutboxEntry(chatID, sessionKey, userText, messageID, messages, sessionReady)
	})
}

func (s *service) processOutboxEntry(
	chatID, sessionKey, userText, messageID string,
	messages []chatMessage,
	sessionReady bool,
) bool {
	root := s.ctx
	if root == nil {
		root = context.Background()
	}
	entry, err := s.outbox.load(messageID)
	if err != nil {
		log.Printf("load outbox message failed: %v", err)
		return false
	}
	if entry.ChatID != chatID || entry.SessionKey != sessionKey || !bytes.Equal(entry.Text, []byte(userText)) {
		log.Printf("outbox message %q changed before processing", messageID)
		return false
	}
	if entry.State == outboxReceived {
		expired, expireErr := s.outbox.expireReceived(messageID)
		if expireErr != nil {
			log.Printf("expire stale outbox request %q failed: %v", messageID, expireErr)
			return false
		}
		if expired {
			log.Printf("expired stale outbox request %q without model or hardware replay", messageID)
			return true
		}
	}
	historyReply := ""
	persistHistory := false
	if s.model != nil && sessionReady {
		defer func() { s.sessions.finish(sessionKey, userText, historyReply, persistHistory) }()
	}
	var ux *streamUX
	if s.model != nil && s.model.stream {
		ux = s.beginStreamUX(root, chatID, messageID)
	}

	if entry.State == outboxReceived && entry.Action == nil {
		reply := disabledReplyFor(userText)
		modelSucceeded := false
		if s.model != nil && !sessionReady {
			reply = "当前会话较多，请稍后再试。"
		} else if s.model != nil {
			modelCtx, modelCancel := context.WithTimeout(root, time.Duration(s.cfg.Model.TimeoutSecs)*time.Second)
			var onProgress func(string)
			if ux != nil {
				onProgress = func(content string) {
					if !suppressActionDirectiveProgress(content) {
						ux.update(modelCtx, content)
					}
				}
			}
			var modelReply string
			modelReply, err = s.model.completeWithProgress(modelCtx, messages, onProgress)
			modelCancel()
			if err != nil {
				if root.Err() != nil {
					log.Printf("model request canceled before outbox answer: %v", err)
					return false
				}
				log.Printf("model request failed: %v", err)
				reply = "模型暂时不可用，请稍后再试。"
			} else {
				modelSucceeded = true
				action, directive, invalidReply := parseModelAction(modelReply)
				if invalidReply != "" {
					reply = invalidReply
					modelSucceeded = false
				} else if directive {
					entry, err = s.outbox.markActionIntent(messageID, action)
					if err != nil {
						log.Printf("persist action intent failed: %v", err)
						return false
					}
				} else {
					reply = modelReply
				}
			}
		}
		if entry.Action == nil {
			entry, err = s.outbox.markAnswered(messageID, reply, modelSucceeded)
			if err != nil {
				log.Printf("persist outbox answer failed: %v", err)
				return false
			}
		}
	}

	if entry.State == outboxReceived && entry.Action != nil {
		if entry.Action.State == durableActionIntent {
			client := s.actionClient()
			if client == nil {
				entry, err = s.outbox.markActionUncertain(messageID,
					"硬件服务暂时不可用，动作结果未知；为避免重复动作，设备不会自动重试。")
			} else {
				actionCtx, actionCancel := context.WithTimeout(
					root, time.Duration(s.cfg.Hardware.ActionTimeoutMillis)*time.Millisecond)
				var result hardwareActionResult
				result, err = client.DoAction(actionCtx, messageID, entry.Action.Action)
				actionCancel()
				if errors.Is(err, errCompanionActionsBlocked) {
					entry, err = s.outbox.markActionSuppressed(messageID,
						"桌宠当前已暂停或停止，动作没有执行；恢复后也不会补做。")
				} else if err == nil {
					entry, err = s.outbox.markActionResult(messageID, result)
				} else if root.Err() != nil {
					log.Printf("hardware action canceled with durable intent: %v", err)
					return false
				} else {
					log.Printf("hardware action result is uncertain: %v", err)
					entry, err = s.outbox.markActionUncertain(messageID,
						"硬件动作结果未知；为避免重复动作，设备不会自动重试。")
				}
			}
			if err != nil {
				log.Printf("persist hardware action transition failed: %v", err)
				return false
			}
		}
		if entry.State == outboxReceived && entry.Action.State == durableActionResult {
			reply := renderHardwareActionResult(*entry.Action.Result)
			entry, err = s.outbox.markAnswered(messageID, reply, true)
			if err != nil {
				log.Printf("persist bound hardware result failed: %v", err)
				return false
			}
		}
	}

	reply := string(entry.Answer)
	var sendErr error
	if ux != nil {
		sendErr = ux.finish(root, chatID, messageID, reply)
	} else {
		sendCtx, sendCancel := context.WithTimeout(root, time.Duration(s.cfg.Model.TimeoutSecs)*time.Second)
		sendErr = s.sendText(sendCtx, chatID, reply, messageID)
		sendCancel()
	}
	if sendErr != nil {
		log.Printf("feishu send failed: %v", sendErr)
		return false
	}
	s.deliveryMu.Lock()
	created, deliveredErr := s.outbox.markDelivered(messageID, entry.ReplyUUID)
	s.deliveryMu.Unlock()
	if deliveredErr != nil {
		log.Printf("persist delivered tombstone failed: %v", deliveredErr)
		return false
	}
	if created && s.model != nil && sessionReady && entry.PersistHistory {
		historyReply = reply
		persistHistory = true
	}
	return true
}

func (s *service) recoverOutbox(ctx context.Context) error {
	if s.outbox == nil {
		return nil
	}
	for _, messageID := range s.outbox.pendingMessageIDs() {
		entry, err := s.outbox.load(messageID)
		if err != nil {
			return fmt.Errorf("load pending outbox message %q: %w", messageID, err)
		}
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			switch s.deduper.begin(messageID) {
			case dedupeDuplicate:
				break
			case dedupeFull:
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(10 * time.Millisecond):
				}
				continue
			case dedupeAccepted:
				if s.queueOutboxEntry(entry) {
					break
				}
				s.deduper.abort(messageID)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(10 * time.Millisecond):
				}
				continue
			}
			break
		}
	}
	return nil
}

func (s *service) answer(chatID, sessionKey, userText, messageID string) {
	if s.model == nil {
		s.answerPrepared(chatID, sessionKey, userText, messageID, nil, true)
		return
	}
	messages, sessionReady := s.sessions.begin(sessionKey, s.modelSystemPrompt(), userText)
	s.answerPrepared(chatID, sessionKey, userText, messageID, messages, sessionReady)
}

func (s *service) answerPrepared(
	chatID, sessionKey, userText, messageID string,
	messages []chatMessage,
	sessionReady bool,
) {
	root := s.ctx
	if root == nil {
		root = context.Background()
	}
	if s.model == nil {
		reply := disabledReplyFor(userText)
		sendCtx, sendCancel := context.WithTimeout(root, time.Duration(s.cfg.Model.TimeoutSecs)*time.Second)
		defer sendCancel()
		if err := s.sendText(sendCtx, chatID, reply, messageID); err != nil {
			log.Printf("feishu send failed: %v", err)
		}
		return
	}
	if !sessionReady {
		reply := "当前会话较多，请稍后再试。"
		sendCtx, sendCancel := context.WithTimeout(root, time.Duration(s.cfg.Model.TimeoutSecs)*time.Second)
		defer sendCancel()
		if err := s.sendText(sendCtx, chatID, reply, messageID); err != nil {
			log.Printf("feishu send failed: %v", err)
		}
		return
	}
	persist := false
	var reply string
	defer func() { s.sessions.finish(sessionKey, userText, reply, persist) }()
	modelCtx, modelCancel := context.WithTimeout(root, time.Duration(s.cfg.Model.TimeoutSecs)*time.Second)
	reply, modelErr := s.model.complete(modelCtx, messages)
	modelCancel()
	if modelErr != nil {
		log.Printf("model request failed: %v", modelErr)
		reply = "模型暂时不可用，请稍后再试。"
	} else {
		actionCtx, actionCancel := context.WithTimeout(
			root, time.Duration(s.cfg.Hardware.ActionTimeoutMillis)*time.Millisecond)
		reply = s.resolveModelReply(actionCtx, messageID, reply)
		actionCancel()
	}
	sendCtx, sendCancel := context.WithTimeout(root, time.Duration(s.cfg.Model.TimeoutSecs)*time.Second)
	defer sendCancel()
	sendErr := s.sendText(sendCtx, chatID, reply, messageID)
	if sendErr != nil {
		log.Printf("feishu send failed: %v", sendErr)
		return
	}
	persist = modelErr == nil
}

func newService(cfg *config) (*service, error) {
	if err := normalizeHardwareConfig(cfg); err != nil {
		return nil, err
	}
	if err := normalizeCompanionConfig(cfg); err != nil {
		return nil, err
	}
	modelMode, err := normalizeModelMode(cfg.Model.Mode)
	if err != nil {
		return nil, err
	}
	cfg.Model.Mode = modelMode
	appSecret, err := cfg.Feishu.AppSecret.load()
	if err != nil {
		return nil, fmt.Errorf("load feishu app secret: %w", err)
	}
	if appSecret == "" {
		return nil, errors.New("feishu app secret resolved to an empty value")
	}
	var apiKey string
	var customHeaders map[string]string
	if cfg.Model.Mode == modelModeOpenAICompatible {
		if cfg.Model.APIBase == "" || cfg.Model.Name == "" || cfg.Model.APIKey == "" {
			return nil, errors.New("model api_base, name and api_key are required")
		}
		apiKey, err = cfg.Model.APIKey.load()
		if err != nil {
			return nil, fmt.Errorf("load model api key: %w", err)
		}
		if apiKey == "" {
			return nil, errors.New("model api key resolved to an empty value")
		}
		customHeaders = make(map[string]string, len(cfg.Model.CustomHeaders))
		customHeaderBytes := 0
		for key, reference := range cfg.Model.CustomHeaders {
			value, err := reference.load()
			if err != nil {
				return nil, fmt.Errorf("load model custom header %q: %w", key, err)
			}
			if value == "" {
				return nil, fmt.Errorf("model custom header %q resolved to an empty value", key)
			}
			customHeaderBytes += len(key) + len(value)
			if customHeaderBytes > maxCustomHeaderValueBytes {
				return nil, fmt.Errorf("model custom headers exceed %d resolved bytes", maxCustomHeaderValueBytes)
			}
			customHeaders[key] = value
		}
		if len(customHeaders) == 0 {
			customHeaders = nil
		}
	}
	verify, err := cfg.Feishu.VerificationToken.load()
	if err != nil {
		return nil, fmt.Errorf("load verification token: %w", err)
	}
	encrypt, err := cfg.Feishu.EncryptKey.load()
	if err != nil {
		return nil, fmt.Errorf("load encrypt key: %w", err)
	}
	tlsConfig, err := loadTLSConfig(cfg.Runtime.CABundle)
	if err != nil {
		return nil, err
	}
	outbox, err := newDiskOutbox(cfg.Runtime.StateDir)
	if err != nil {
		return nil, fmt.Errorf("initialize P1F outbox: %w", err)
	}
	if err := outbox.validateDeliveredReservations(); err != nil {
		return nil, fmt.Errorf("reserve delivered tombstones: %w", err)
	}
	transport := &http.Transport{TLSClientConfig: tlsConfig.Clone()}
	var model *openAIClient
	if cfg.Model.Mode == modelModeOpenAICompatible {
		model = &openAIClient{
			endpoint: completionEndpoint(cfg.Model.APIBase), apiKey: apiKey, model: cfg.Model.Name,
			systemPrompt: cfg.Model.SystemPrompt, maxTokens: cfg.Model.MaxTokens,
			temperature: cfg.Model.Temperature, stream: cfg.Model.Stream,
			customHeaders: customHeaders,
			httpClient:    &http.Client{Timeout: time.Duration(cfg.Model.TimeoutSecs) * time.Second, Transport: transport.Clone()},
		}
	}
	svc := &service{
		cfg: cfg, appSecret: appSecret, verify: verify, encrypt: encrypt,
		model: model,
		hwsvc: newUnixHardwareActionClient(
			cfg.Hardware.SocketPath,
			time.Duration(cfg.Hardware.ActionTimeoutMillis)*time.Millisecond,
		),
		sessions:  newSessionStore(cfg.Runtime.MaxContextRounds),
		executor:  newSessionExecutor(),
		deduper:   newMessageDeduper(),
		outbox:    outbox,
		http:      &http.Client{Timeout: time.Duration(cfg.Model.TimeoutSecs) * time.Second, Transport: transport},
		tlsConfig: tlsConfig,
	}
	if cfg.Companion.Enabled {
		interfaces, interfaceErr := net.Interfaces()
		if interfaceErr != nil {
			return nil, fmt.Errorf("enumerate interfaces for companion device ID: %w", interfaceErr)
		}
		deviceID := runtimeDeviceID(interfaces)
		if !validRuntimeDeviceID(deviceID) {
			return nil, errors.New("companion mode requires P1F_DEVICE_ID or a P1F network interface MAC")
		}
		hardware, ok := svc.hwsvc.(companionHardwareClient)
		if !ok {
			return nil, errors.New("hardware client does not provide companion vision status")
		}
		svc.companion, err = newCompanionRuntime(
			cfg.Runtime.StateDir, deviceID, hardware,
			time.Duration(cfg.Companion.PollIntervalMillis)*time.Millisecond,
			time.Duration(cfg.Companion.GreetingCooldownSeconds)*time.Second,
			time.Duration(cfg.Hardware.ActionTimeoutMillis)*time.Millisecond,
		)
		if err != nil {
			return nil, fmt.Errorf("initialize companion runtime: %w", err)
		}
	}
	if cfg.Companion.Voice.Enabled {
		if model == nil {
			return nil, errors.New("companion voice requires the cloud model")
		}
		svc.voice, err = newCompanionVoicePipelineFromConfig(
			cfg, apiKey, customHeaders,
			&http.Client{
				Timeout:   time.Duration(cfg.Model.TimeoutSecs) * time.Second,
				Transport: transport.Clone(),
			},
		)
		if err != nil {
			return nil, fmt.Errorf("initialize companion voice: %w", err)
		}
		if svc.companion != nil {
			if err := svc.companion.ConfigureSpokenGreeting(
				svc.voice.speaker, cfg.Companion.GreetingText,
			); err != nil {
				return nil, fmt.Errorf(
					"initialize companion spoken greeting: %w", err)
			}
			svc.voiceRuntime, err = newCompanionVoiceRuntime(
				svc.companion.VoiceWindowOpen,
				svc.runCompanionVoiceOnce,
				time.Duration(cfg.Companion.Voice.IdlePollMillis)*time.Millisecond,
				time.Duration(cfg.Companion.Voice.ListenIntervalSeconds)*time.Second,
				time.Duration(cfg.Companion.Voice.FailureBackoffSeconds)*time.Second,
				time.Duration(cfg.Companion.Voice.MaxFailureBackoffSeconds)*time.Second,
			)
			if err != nil {
				return nil, fmt.Errorf("initialize companion voice runtime: %w", err)
			}
		}
	}
	if svc.companion != nil {
		stopper, ok := svc.hwsvc.(companionControlStopper)
		if !ok {
			return nil, errors.New("hardware client does not support companion pause")
		}
		svc.control, err = newCompanionControlServer(
			cfg.Companion.ControlSocketPath, svc.companion, stopper,
		)
		if err != nil {
			return nil, fmt.Errorf("initialize companion control: %w", err)
		}
	}
	return svc, nil
}

func loadTLSConfig(caBundle string) (*tls.Config, error) {
	if caBundle == "" {
		return &tls.Config{MinVersion: tls.VersionTLS12}, nil
	}
	pemData, err := os.ReadFile(caBundle)
	if err != nil {
		return nil, fmt.Errorf("read CA bundle: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pemData) {
		return nil, errors.New("CA bundle contains no certificates")
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}, nil
}

func setupLogging(_ string) (func(), error) {
	previous := log.Writer()
	log.SetOutput(os.Stderr)
	return func() { log.SetOutput(previous) }, nil
}

type hardwareShutdownStopper interface {
	StopAll(context.Context) error
}

func stopHardwareForShutdown(svc *service, timeout time.Duration) error {
	stopper, ok := svc.hwsvc.(hardwareShutdownStopper)
	if !ok {
		return nil
	}
	if timeout <= 0 || timeout > 3*time.Second {
		timeout = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := stopper.StopAll(ctx); err != nil {
		return fmt.Errorf("issue stop-all before hardware-service shutdown: %w", err)
	}
	return nil
}

var companionCloudRetryDelay = 2 * time.Second

func waitForCompanionCloud(
	ctx context.Context, fetchBot func(context.Context) error,
) error {
	for {
		attemptCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := fetchBot(attemptCtx)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("companion cloud unavailable; local behavior remains active: %v", err)
		timer := time.NewTimer(companionCloudRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func runService(
	parent context.Context,
	svc *service,
	fetchBot func(context.Context) error,
	receive func(context.Context) error,
	shutdownTimeout time.Duration,
) error {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	svc.ctx = ctx
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	monitorStop := make(chan struct{})
	monitorDone := make(chan struct{})
	externalStop := make(chan struct{})
	go func() {
		defer close(monitorDone)
		select {
		case <-parent.Done():
		case <-signals:
		case <-monitorStop:
			return
		}
		svc.executor.stopAccepting()
		close(externalStop)
		cancel()
	}()
	defer func() {
		signal.Stop(signals)
		close(monitorStop)
		cancel()
		<-monitorDone
	}()
	companionDone := make(chan struct{})
	if svc.companion != nil {
		if err := svc.companion.SetNetworkOnline(false); err != nil {
			log.Printf("persist companion offline state: %v", err)
		}
		go func() {
			defer close(companionDone)
			svc.companion.Run(ctx)
		}()
	} else {
		close(companionDone)
	}
	controlDone := make(chan struct{})
	if svc.control != nil {
		go func() {
			defer close(controlDone)
			if err := svc.control.Run(ctx); err != nil && ctx.Err() == nil {
				log.Printf("companion control stopped: %v", err)
				cancel()
			}
		}()
	} else {
		close(controlDone)
	}
	voiceDone := make(chan struct{})
	if svc.voiceRuntime != nil {
		go func() {
			defer close(voiceDone)
			svc.voiceRuntime.Run(ctx)
		}()
	} else {
		close(voiceDone)
	}
	defer func() {
		cancel()
		<-voiceDone
		<-controlDone
		<-companionDone
	}()

	botInfoCtx, botInfoCancel := context.WithTimeout(ctx, 30*time.Second)
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		err = fetchBot(botInfoCtx)
		if err == nil || botInfoCtx.Err() != nil {
			break
		}
		if attempt < 2 {
			timer := time.NewTimer(time.Duration(1<<attempt) * time.Second)
			select {
			case <-botInfoCtx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
	}
	botInfoCancel()
	if err != nil && svc.companion != nil {
		log.Printf("initial companion cloud connection failed; retrying in background: %v", err)
		err = waitForCompanionCloud(ctx, fetchBot)
	}
	if err != nil {
		select {
		case <-externalStop:
			return nil
		default:
		}
		return fmt.Errorf("fetch Feishu bot open_id: %w", err)
	}
	if svc.companion != nil {
		if err := svc.companion.SetNetworkOnline(true); err != nil {
			log.Printf("persist companion online state: %v", err)
		}
	}
	if err := svc.recoverOutbox(ctx); err != nil {
		svc.executor.stopAccepting()
		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
		shutdownErr := svc.executor.shutdown(shutdownCtx)
		shutdownCancel()
		stopErr := stopHardwareForShutdown(svc, shutdownTimeout)
		select {
		case <-externalStop:
			if errors.Is(err, context.Canceled) && shutdownErr == nil && stopErr == nil {
				return nil
			}
		default:
		}
		resultErr := fmt.Errorf("recover P1F outbox: %w", err)
		if shutdownErr != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("session executor shutdown: %w", shutdownErr))
		}
		if stopErr != nil {
			resultErr = errors.Join(resultErr, stopErr)
		}
		return resultErr
	}

	var runErr error
	if svc.companion == nil {
		runErr = receive(ctx)
	} else {
		for {
			runErr = receive(ctx)
			if ctx.Err() != nil {
				break
			}
			if err := svc.companion.SetNetworkOnline(false); err != nil {
				log.Printf("persist companion offline state: %v", err)
			}
			if runErr == nil {
				log.Printf("companion cloud connection stopped; local behavior remains active")
			} else {
				log.Printf("companion cloud connection stopped; local behavior remains active: %v", runErr)
			}
			if err := waitForCompanionCloud(ctx, fetchBot); err != nil {
				runErr = err
				break
			}
			if err := svc.companion.SetNetworkOnline(true); err != nil {
				log.Printf("persist companion online state: %v", err)
			}
		}
	}
	if svc.companion != nil {
		if err := svc.companion.SetNetworkOnline(false); err != nil {
			log.Printf("persist companion offline state: %v", err)
		}
	}
	externallyStopped := false
	select {
	case <-externalStop:
		externallyStopped = true
	default:
		svc.executor.stopAccepting()
		cancel()
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	shutdownErr := svc.executor.shutdown(shutdownCtx)
	shutdownCancel()
	stopErr := stopHardwareForShutdown(svc, shutdownTimeout)
	var resultErr error
	if externallyStopped {
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			resultErr = fmt.Errorf("feishu websocket stopped during shutdown: %w", runErr)
		}
	} else if runErr == nil {
		resultErr = errors.New("feishu websocket stopped unexpectedly without an error")
	} else {
		resultErr = fmt.Errorf("feishu websocket stopped unexpectedly: %w", runErr)
	}
	if shutdownErr != nil {
		resultErr = errors.Join(resultErr, fmt.Errorf("session executor shutdown: %w", shutdownErr))
	}
	if stopErr != nil {
		resultErr = errors.Join(resultErr, stopErr)
	}
	return resultErr
}

func main() {
	registerHardwareProbeFlags()
	configPath := flag.String("config", "/run/robot/state/config.json", "configuration file")
	showVersion := flag.Bool("version", false, "print version")
	voiceOnce := flag.Bool("companion-voice-once", false,
		"run one local wake, transcription, and cloud reply turn")
	controlCommand := flag.String("companion-control", "",
		"run status, mute, unmute, pause, or resume against the local companion")
	controlSocket := flag.String("companion-control-socket",
		defaultCompanionControlSocket, "local companion control socket")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	if *controlCommand != "" {
		response, err := sendCompanionControlCommand(
			*controlSocket, strings.TrimSpace(*controlCommand),
		)
		if err != nil {
			log.Fatalf("companion control: %v", err)
		}
		encoded, err := json.Marshal(response)
		if err != nil {
			log.Fatalf("encode companion control response: %v", err)
		}
		fmt.Println(string(encoded))
		if !response.OK {
			os.Exit(1)
		}
		return
	}
	probeHandled, err := runHardwareProbeIfRequested(os.Stdout)
	if probeHandled {
		if err != nil {
			log.Fatalf("hardware probe: %v", err)
		}
		return
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	closeLog, err := setupLogging(cfg.Runtime.StateDir)
	if err != nil {
		log.Fatalf("setup logging: %v", err)
	}
	defer closeLog()
	if err := syncClock(cfg.Runtime.NTPServers); err != nil {
		log.Fatalf("synchronize clock: %v", err)
	}
	svc, err := newService(cfg)
	if err != nil {
		log.Fatalf("initialize service: %v", err)
	}
	if *voiceOnce {
		voiceCtx, voiceCancel := context.WithTimeout(context.Background(), 3*time.Minute)
		turn, voiceErr := svc.runCompanionVoiceOnce(voiceCtx)
		voiceCancel()
		if voiceErr != nil {
			log.Fatalf("companion voice turn: %v", voiceErr)
		}
		if err := json.NewEncoder(os.Stdout).Encode(turn); err != nil {
			log.Fatalf("write companion voice result: %v", err)
		}
		return
	}
	domain := "https://open.feishu.cn"
	if cfg.Feishu.IsLark {
		domain = "https://open.larksuite.com"
	}
	client := p1fws.NewWithDelivery(
		cfg.Feishu.AppID, svc.appSecret, domain, svc.tlsConfig,
		svc.handlePayloadDelivery, svc.observeACK,
	)
	err = runService(context.Background(), svc, svc.fetchBotOpenID, func(ctx context.Context) error {
		log.Printf("picoclaw-p1f %s starting", version)
		return client.Start(ctx)
	}, 5*time.Second)
	if err != nil {
		log.Fatal(err)
	}
}
