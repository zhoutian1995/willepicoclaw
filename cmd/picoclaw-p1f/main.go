//go:build p1f_minimal

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sipeed/picoclaw/internal/p1fws"
)

const version = "p1f-minimal-1"

type secret string

func (s secret) load() (string, error) {
	value := strings.TrimSpace(string(s))
	if strings.HasPrefix(value, "file://") {
		data, err := os.ReadFile(strings.TrimPrefix(value, "file://"))
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(data)), nil
	}
	if strings.HasPrefix(value, "env://") {
		name := strings.TrimPrefix(value, "env://")
		if result := strings.TrimSpace(os.Getenv(name)); result != "" {
			return result, nil
		}
		return "", fmt.Errorf("environment variable %s is empty", name)
	}
	return value, nil
}

type config struct {
	Feishu struct {
		AppID             string `json:"app_id"`
		AppSecret         secret `json:"app_secret"`
		VerificationToken secret `json:"verification_token"`
		EncryptKey        secret `json:"encrypt_key"`
		IsLark            bool   `json:"is_lark"`
	} `json:"feishu"`
	Model struct {
		APIBase       string            `json:"api_base"`
		APIKey        secret            `json:"api_key"`
		Name          string            `json:"name"`
		SystemPrompt  string            `json:"system_prompt"`
		TimeoutSecs   int               `json:"timeout_secs"`
		MaxTokens     int               `json:"max_tokens"`
		Temperature   float64           `json:"temperature"`
		CustomHeaders map[string]string `json:"custom_headers"`
	} `json:"model"`
	Runtime struct {
		MaxContextRounds int      `json:"max_context_rounds"`
		StateDir         string   `json:"state_dir"`
		NTPServers       []string `json:"ntp_servers"`
		CABundle         string   `json:"ca_bundle"`
	} `json:"runtime"`
}

func loadConfig(path string) (*config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, err
	}
	if cfg.Feishu.AppID == "" || cfg.Feishu.AppSecret == "" {
		return nil, errors.New("feishu app_id and app_secret are required")
	}
	if cfg.Feishu.EncryptKey != "" {
		return nil, errors.New("feishu encrypt_key must be empty in the P1F minimal runtime")
	}
	if cfg.Model.APIBase == "" || cfg.Model.Name == "" || cfg.Model.APIKey == "" {
		return nil, errors.New("model api_base, name and api_key are required")
	}
	if cfg.Model.TimeoutSecs <= 0 {
		cfg.Model.TimeoutSecs = 60
	}
	if cfg.Model.MaxTokens <= 0 {
		cfg.Model.MaxTokens = 2048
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
	mu        sync.Mutex
	maxRounds int
	sessions  map[string][]chatMessage
}

func newSessionStore(maxRounds int) *sessionStore {
	return &sessionStore{maxRounds: maxRounds, sessions: make(map[string][]chatMessage)}
}

func (s *sessionStore) messages(key, systemPrompt, userText string) []chatMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := make([]chatMessage, 0, len(s.sessions[key])+2)
	if systemPrompt != "" {
		result = append(result, chatMessage{Role: "system", Content: systemPrompt})
	}
	result = append(result, s.sessions[key]...)
	result = append(result, chatMessage{Role: "user", Content: userText})
	return result
}

func (s *sessionStore) append(key, userText, assistantText string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	history := append(s.sessions[key],
		chatMessage{Role: "user", Content: userText},
		chatMessage{Role: "assistant", Content: assistantText})
	maxMessages := s.maxRounds * 2
	if len(history) > maxMessages {
		history = append([]chatMessage(nil), history[len(history)-maxMessages:]...)
	}
	s.sessions[key] = history
}

type openAIClient struct {
	endpoint      string
	apiKey        string
	model         string
	systemPrompt  string
	maxTokens     int
	temperature   float64
	customHeaders map[string]string
	httpClient    *http.Client
}

type completionRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	Temperature float64       `json:"temperature,omitempty"`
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
	body, err := json.Marshal(completionRequest{
		Model: c.model, Messages: messages, MaxTokens: c.maxTokens, Temperature: c.temperature,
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
		for key, value := range c.customHeaders {
			req.Header.Set(key, value)
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("model HTTP %d", resp.StatusCode)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("model HTTP %d", resp.StatusCode)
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
		return strings.TrimSpace(decoded.Choices[0].Message.Content), nil
	}
	return "", lastErr
}

type service struct {
	cfg       *config
	appSecret string
	verify    string
	encrypt   string
	model     *openAIClient
	sessions  *sessionStore
	http      *http.Client
	tokenMu   sync.Mutex
	token     string
	tokenTill time.Time
	tlsConfig *tls.Config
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
}

func stripMentions(text string, mentions []mentionEvent) string {
	for _, mention := range mentions {
		if mention.Key != "" {
			text = strings.ReplaceAll(text, mention.Key, "")
		}
	}
	return strings.TrimSpace(text)
}

func (s *service) sendText(ctx context.Context, chatID, text string) error {
	token, err := s.tenantToken(ctx)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{
		"receive_id": chatID,
		"msg_type":   "text",
		"content":    string(payload),
		"uuid":       fmt.Sprintf("p1f-%d", time.Now().UnixNano()),
	})
	if err != nil {
		return err
	}
	endpoint := s.apiDomain() + "/open-apis/im/v1/messages?receive_id_type=chat_id"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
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
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || result.Code != 0 {
		if result.Code == 99991663 {
			s.invalidateToken()
		}
		return fmt.Errorf("feishu HTTP=%d code=%d msg=%s", resp.StatusCode, result.Code, result.Msg)
	}
	return nil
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
			MessageType string         `json:"message_type"`
			ChatType    string         `json:"chat_type"`
			ChatID      string         `json:"chat_id"`
			Content     string         `json:"content"`
			Mentions    []mentionEvent `json:"mentions"`
		} `json:"message"`
	} `json:"event"`
}

func (s *service) handlePayload(_ context.Context, payload []byte) error {
	if s.encrypt != "" {
		return errors.New("encrypt_key is not supported by the P1F minimal runtime")
	}
	var event feishuEvent
	if err := json.Unmarshal(payload, &event); err != nil {
		return err
	}
	if event.Header.EventType != "im.message.receive_v1" {
		return nil
	}
	if s.verify != "" && event.Header.Token != s.verify {
		return errors.New("feishu verification token mismatch")
	}
	message := event.Event.Message
	if message.MessageType != "text" {
		return nil
	}
	chatType := message.ChatType
	if chatType != "p2p" && len(message.Mentions) == 0 {
		return nil
	}
	chatID := message.ChatID
	if chatID == "" {
		return nil
	}
	text := stripMentions(messageText(message.Content), message.Mentions)
	if text == "" {
		return nil
	}
	sessionKey := chatID
	if chatType == "p2p" {
		senderID := event.Event.Sender.SenderID.OpenID
		if senderID != "" {
			sessionKey = "p2p:" + senderID
		}
	} else {
		sessionKey = "group:" + chatID
	}
	go s.answer(chatID, sessionKey, text)
	return nil
}

func (s *service) answer(chatID, sessionKey, userText string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(s.cfg.Model.TimeoutSecs)*time.Second)
	defer cancel()
	messages := s.sessions.messages(sessionKey, s.model.systemPrompt, userText)
	reply, err := s.model.complete(ctx, messages)
	if err != nil {
		log.Printf("model request failed: %v", err)
		reply = "模型暂时不可用，请稍后再试。"
	} else {
		s.sessions.append(sessionKey, userText, reply)
	}
	if err := s.sendText(ctx, chatID, reply); err != nil {
		log.Printf("feishu send failed: %v", err)
	}
}

func newService(cfg *config) (*service, error) {
	appSecret, err := cfg.Feishu.AppSecret.load()
	if err != nil {
		return nil, fmt.Errorf("load feishu app secret: %w", err)
	}
	apiKey, err := cfg.Model.APIKey.load()
	if err != nil {
		return nil, fmt.Errorf("load model api key: %w", err)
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
	transport := &http.Transport{TLSClientConfig: tlsConfig.Clone()}
	return &service{
		cfg: cfg, appSecret: appSecret, verify: verify, encrypt: encrypt,
		model: &openAIClient{
			endpoint: completionEndpoint(cfg.Model.APIBase), apiKey: apiKey, model: cfg.Model.Name,
			systemPrompt: cfg.Model.SystemPrompt, maxTokens: cfg.Model.MaxTokens,
			temperature: cfg.Model.Temperature, customHeaders: cfg.Model.CustomHeaders,
			httpClient: &http.Client{Timeout: time.Duration(cfg.Model.TimeoutSecs) * time.Second, Transport: transport.Clone()},
		},
		sessions:  newSessionStore(cfg.Runtime.MaxContextRounds),
		http:      &http.Client{Timeout: time.Duration(cfg.Model.TimeoutSecs) * time.Second, Transport: transport},
		tlsConfig: tlsConfig,
	}, nil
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

func setupLogging(stateDir string) (func(), error) {
	if stateDir == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(stateDir, "picoclaw-p1f.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	log.SetOutput(io.MultiWriter(os.Stderr, file))
	return func() { file.Close() }, nil
}

func main() {
	configPath := flag.String("config", "/run/robot/state/config.json", "configuration file")
	showVersion := flag.Bool("version", false, "print version")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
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
	domain := "https://open.feishu.cn"
	if cfg.Feishu.IsLark {
		domain = "https://open.larksuite.com"
	}
	client := p1fws.New(cfg.Feishu.AppID, svc.appSecret, domain, svc.tlsConfig, svc.handlePayload)
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	log.Printf("picoclaw-p1f %s starting", version)
	if err := client.Start(ctx); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatalf("feishu websocket stopped: %v", err)
	}
}
