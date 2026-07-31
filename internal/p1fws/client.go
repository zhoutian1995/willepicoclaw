package p1fws

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	endpointPath = "/callback/ws/endpoint"

	maxBootstrapResponseBytes = 256 << 10
	maxWebSocketFrameBytes    = 512 << 10
	maxMessageBytes           = 1 << 20
	maxMessageIDBytes         = 256
	maxFragments              = 32
	maxActiveMessages         = 4
	maxRecentMessageIDs       = 64
	defaultFragmentTTL        = 15 * time.Second

	defaultPingInterval    = 120 * time.Second
	minServerPingInterval  = time.Second
	maxServerPingInterval  = 120 * time.Second
	minReconnectInterval   = time.Second
	writeTimeout           = 5 * time.Second
	initialReconnectDelay  = time.Second
	maxReconnectDelay      = 30 * time.Second
	maxReconnectAttempts   = 64
	unlimitedReconnects    = -1
	stableConnectionPeriod = time.Minute
	reconnectJitterPercent = 10

	feishuSystemBusyCode    = 1
	feishuInternalErrorCode = 1000040343
)

type EventHandler func(context.Context, []byte) error

type DeliveryHandler func(context.Context, []byte) (Delivery, error)

type Delivery struct {
	MessageID string
	ReplyUUID string
}

type ACKStatus string

const (
	ACKPending   ACKStatus = "pending"
	ACKSucceeded ACKStatus = "succeeded"
	ACKFailed    ACKStatus = "failed"
)

type ACKObserver func(Delivery, ACKStatus) error

type expiryTimer interface {
	Stop() bool
}

type partialMessage struct {
	sum       int
	parts     [][]byte
	received  []bool
	count     int
	size      int
	expiresAt time.Time
	timer     expiryTimer
}

type completedMessage struct {
	expiresAt time.Time
	timer     expiryTimer
	ack       []byte
	delivery  Delivery
}

type endpointClientConfig struct {
	ReconnectCount    *int `json:"ReconnectCount"`
	ReconnectInterval *int `json:"ReconnectInterval"`
	ReconnectNonce    *int `json:"ReconnectNonce"`
	PingInterval      *int `json:"PingInterval"`
}

type reconnectPolicy struct {
	maxAttempts int
	interval    time.Duration
	nonce       time.Duration
}

type pingSchedule struct {
	mu       sync.RWMutex
	interval time.Duration
	changed  chan struct{}
}

type Client struct {
	appID     string
	appSecret string
	domain    string
	handler   DeliveryHandler
	ack       ACKObserver
	http      *http.Client
	dialer    *websocket.Dialer

	connMu sync.Mutex
	conn   *websocket.Conn

	writeMu sync.Mutex

	configMu        sync.RWMutex
	reconnectPolicy reconnectPolicy
	pingInterval    time.Duration

	chunksMu           sync.Mutex
	chunks             map[string]*partialMessage
	completed          map[string]*completedMessage
	fragmentGeneration uint64

	now                  func() time.Time
	wait                 func(context.Context, time.Duration) error
	jitter               func(time.Duration) time.Duration
	reconnectNonce       func(time.Duration) time.Duration
	pingIntervalOverride time.Duration
	writeHook            func(*websocket.Conn, int, []byte) error
	watcherHook          func(int)
	fragmentTTL          time.Duration
	scheduleExpiry       func(time.Duration, func()) expiryTimer
}

type endpointResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data *struct {
		URL          string                `json:"URL"`
		ClientConfig *endpointClientConfig `json:"ClientConfig"`
	} `json:"data"`
}

type response struct {
	StatusCode int               `json:"code"`
	Headers    map[string]string `json:"headers"`
	Data       []byte            `json:"data"`
}

type connectionError struct {
	op  string
	err error
}

func (e *connectionError) Error() string {
	return fmt.Sprintf("%s: %v", e.op, e.err)
}

func (e *connectionError) Unwrap() error {
	return e.err
}

type retryableError struct {
	err error
}

func (e *retryableError) Error() string {
	return e.err.Error()
}

func (e *retryableError) Unwrap() error {
	return e.err
}

type reconnectBackoff struct {
	current time.Duration
}

func New(appID, appSecret, domain string, tlsConfig *tls.Config, handler EventHandler) *Client {
	var deliveryHandler DeliveryHandler
	if handler != nil {
		deliveryHandler = func(ctx context.Context, payload []byte) (Delivery, error) {
			return Delivery{}, handler(ctx, payload)
		}
	}
	return newClient(appID, appSecret, domain, tlsConfig, deliveryHandler, nil)
}

func NewWithDelivery(
	appID, appSecret, domain string,
	tlsConfig *tls.Config,
	handler DeliveryHandler,
	ackObserver ACKObserver,
) *Client {
	return newClient(appID, appSecret, domain, tlsConfig, handler, ackObserver)
}

func newClient(
	appID, appSecret, domain string,
	tlsConfig *tls.Config,
	handler DeliveryHandler,
	ackObserver ACKObserver,
) *Client {
	if tlsConfig == nil {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	transport := &http.Transport{TLSClientConfig: tlsConfig.Clone()}
	dialer := *websocket.DefaultDialer
	dialer.TLSClientConfig = tlsConfig.Clone()
	return &Client{
		appID: appID, appSecret: appSecret, domain: domain, handler: handler, ack: ackObserver,
		http:           &http.Client{Timeout: 30 * time.Second, Transport: transport},
		dialer:         &dialer,
		chunks:         make(map[string]*partialMessage),
		completed:      make(map[string]*completedMessage),
		now:            time.Now,
		wait:           waitContext,
		jitter:         newReconnectJitter(),
		reconnectNonce: newReconnectNonce(),
		reconnectPolicy: reconnectPolicy{
			maxAttempts: unlimitedReconnects,
		},
		pingInterval: defaultPingInterval,
		fragmentTTL:  defaultFragmentTTL,
		scheduleExpiry: func(delay time.Duration, callback func()) expiryTimer {
			return time.AfterFunc(delay, callback)
		},
	}
}

func (c *Client) Start(ctx context.Context) error {
	backoff := reconnectBackoff{current: initialReconnectDelay}
	retries := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		connectedFor, err := c.run(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if connectedFor >= stableConnectionPeriod {
			retries = 0
		}
		if err == nil {
			return errors.New("feishu websocket stopped without an error")
		}
		if !isRetryableError(err) {
			return err
		}
		policy := c.currentReconnectPolicy()
		if policy.maxAttempts >= 0 && retries >= policy.maxAttempts {
			return fmt.Errorf("feishu websocket retry limit %d reached: %w", policy.maxAttempts, err)
		}
		delay := policy.delay(backoff.next(connectedFor, c.jitter), retries == 0, c.reconnectNonce)
		fmt.Printf("feishu websocket reconnect in %v: %v\n", delay, err)
		wait := c.wait
		if wait == nil {
			wait = waitContext
		}
		if err := wait(ctx, delay); err != nil {
			return err
		}
		retries++
	}
}

func (c *Client) run(ctx context.Context) (time.Duration, error) {
	c.resetFragments()
	endpoint, pingInterval, err := c.bootstrap(ctx)
	if err != nil {
		return 0, err
	}
	conn, resp, err := c.dialer.DialContext(ctx, endpoint, nil)
	if err != nil {
		return 0, classifyWebSocketDialError(resp, err)
	}
	connectedAt := c.nowTime()
	connectedFor := func() time.Duration {
		d := c.nowTime().Sub(connectedAt)
		if d < 0 {
			return 0
		}
		return d
	}
	c.setConn(conn)

	pingSchedule := newPingSchedule(c.effectivePingInterval(pingInterval))
	conn.SetReadLimit(maxWebSocketFrameBytes)
	if err := c.refreshReadDeadline(conn, pingSchedule.readTimeout()); err != nil {
		c.closeConn(conn)
		return connectedFor(), &connectionError{op: "set initial read deadline", err: err}
	}
	conn.SetPongHandler(func(string) error {
		return c.refreshReadDeadline(conn, pingSchedule.readTimeout())
	})

	watcherStop := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		c.notifyWatcher(1)
		defer c.notifyWatcher(-1)
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			c.closeConn(conn)
		case <-watcherStop:
		}
	}()

	pingCtx, cancelPing := context.WithCancel(ctx)
	pingErr := make(chan error, 1)
	pingDone := make(chan struct{})
	go func() {
		defer close(pingDone)
		if err := c.pingLoop(pingCtx, conn, endpoint, pingSchedule); err != nil &&
			!errors.Is(err, context.Canceled) {
			pingErr <- err
			c.closeConn(conn)
		}
	}()

	defer func() {
		cancelPing()
		c.closeConn(conn)
		<-pingDone
		close(watcherStop)
		<-watcherDone
	}()

	for {
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			select {
			case err := <-pingErr:
				return connectedFor(), err
			default:
			}
			if ctx.Err() != nil {
				return connectedFor(), ctx.Err()
			}
			return connectedFor(), &connectionError{op: "read websocket", err: err}
		}
		if messageType != websocket.BinaryMessage {
			continue
		}
		if err := c.handleFrame(ctx, conn, pingSchedule, data); err != nil {
			var connErr *connectionError
			if errors.As(err, &connErr) {
				return connectedFor(), err
			}
			fmt.Printf("feishu frame error: %v\n", err)
		}
	}
}

func (c *Client) bootstrap(ctx context.Context) (string, time.Duration, error) {
	body, _ := json.Marshal(map[string]string{"AppID": c.appID, "AppSecret": c.appSecret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		stringsTrimRight(c.domain)+endpointPath, bytes.NewReader(body))
	if err != nil {
		return "", 0, fmt.Errorf("create bootstrap request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("locale", "zh")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0, classifyNetworkError("bootstrap request", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBootstrapResponseBytes+1))
	if err != nil {
		return "", 0, classifyNetworkError("read bootstrap response", err)
	}
	if len(data) > maxBootstrapResponseBytes {
		return "", 0, fmt.Errorf("bootstrap response exceeds %d bytes", maxBootstrapResponseBytes)
	}
	var decoded endpointResponse
	if resp.StatusCode != http.StatusOK {
		_ = json.Unmarshal(data, &decoded)
		err := fmt.Errorf("bootstrap HTTP=%d code=%d msg=%s", resp.StatusCode, decoded.Code, decoded.Msg)
		if isRetryableHTTPStatus(resp.StatusCode) {
			return "", 0, markRetryable(err)
		}
		return "", 0, err
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return "", 0, fmt.Errorf("decode bootstrap response: %w", err)
	}
	if decoded.Code != 0 {
		err := fmt.Errorf("bootstrap HTTP=%d code=%d msg=%s", resp.StatusCode, decoded.Code, decoded.Msg)
		if isRetryableBootstrapCode(decoded.Code) {
			return "", 0, markRetryable(err)
		}
		return "", 0, err
	}
	if decoded.Data == nil || decoded.Data.URL == "" {
		return "", 0, errors.New("bootstrap response is missing websocket endpoint")
	}
	if decoded.Data.ClientConfig != nil {
		c.applyServerConfig(decoded.Data.ClientConfig)
	}
	return decoded.Data.URL, c.currentPingInterval(), nil
}

func pingIntervalFromSeconds(seconds int) time.Duration {
	if seconds <= 0 {
		return defaultPingInterval
	}
	maxSeconds := int(maxServerPingInterval / time.Second)
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	return normalizeServerPingInterval(time.Duration(seconds) * time.Second)
}

func normalizeServerPingInterval(interval time.Duration) time.Duration {
	if interval <= 0 {
		return defaultPingInterval
	}
	if interval < minServerPingInterval {
		return minServerPingInterval
	}
	if interval > maxServerPingInterval {
		return maxServerPingInterval
	}
	return interval
}

func stringsTrimRight(value string) string {
	for len(value) > 0 && value[len(value)-1] == '/' {
		value = value[:len(value)-1]
	}
	return value
}

type headers []Header

func (h headers) get(key string) string {
	for _, item := range h {
		if item.Key == key {
			return item.Value
		}
	}
	return ""
}

func (h *headers) add(key, value string) {
	*h = append(*h, Header{Key: key, Value: value})
}

func (c *Client) handleFrame(ctx context.Context, conn *websocket.Conn, pingSchedule *pingSchedule, data []byte) error {
	var frame Frame
	if err := frame.Unmarshal(data); err != nil {
		return err
	}
	h := headers(frame.Headers)
	if frame.Method == 0 {
		if h.get("type") == "pong" {
			return c.handlePong(conn, pingSchedule, frame.Payload)
		}
		return nil
	}
	if frame.Method != 1 || h.get("type") != "event" {
		return nil
	}
	messageID := h.get("message_id")
	payload, err := c.combine(messageID, h.get("sum"), h.get("seq"), frame.Payload)
	if err != nil {
		return err
	}
	if payload == nil {
		ack, delivery := c.completedACK(messageID)
		if len(ack) == 0 {
			return nil
		}
		if err := c.write(conn, websocket.BinaryMessage, ack); err != nil {
			if observerErr := c.observeACK(delivery, ACKFailed); observerErr != nil {
				err = errors.Join(err, observerErr)
			}
			return &connectionError{op: "write replayed ACK", err: err}
		}
		if err := c.observeACK(delivery, ACKSucceeded); err != nil {
			return &connectionError{op: "record replayed ACK success", err: err}
		}
		return nil
	}
	start := time.Now()
	status := http.StatusOK
	delivery := Delivery{}
	if c.handler != nil {
		var handlerErr error
		delivery, handlerErr = c.handler(ctx, payload)
		if handlerErr != nil {
			status = http.StatusInternalServerError
		}
	}
	h.add("biz_rt", strconv.FormatInt(time.Since(start).Milliseconds(), 10))
	ack, _ := json.Marshal(response{StatusCode: status, Headers: map[string]string{}})
	frame.Payload = ack
	frame.Headers = h
	encoded, err := frame.Marshal()
	if err != nil {
		return err
	}
	c.storeCompletedACK(messageID, encoded, delivery)
	if err := c.observeACK(delivery, ACKPending); err != nil {
		return &connectionError{op: "record pending ACK", err: err}
	}
	if err := c.write(conn, websocket.BinaryMessage, encoded); err != nil {
		if observerErr := c.observeACK(delivery, ACKFailed); observerErr != nil {
			err = errors.Join(err, observerErr)
		}
		return &connectionError{op: "write ACK", err: err}
	}
	if err := c.observeACK(delivery, ACKSucceeded); err != nil {
		return &connectionError{op: "record ACK success", err: err}
	}
	return nil
}

func (c *Client) observeACK(delivery Delivery, status ACKStatus) error {
	if delivery.MessageID == "" && delivery.ReplyUUID == "" {
		return nil
	}
	if delivery.MessageID == "" || delivery.ReplyUUID == "" {
		return errors.New("delivery ACK binding is incomplete")
	}
	if c.ack == nil {
		return nil
	}
	return c.ack(delivery, status)
}

func (c *Client) handlePong(conn *websocket.Conn, pingSchedule *pingSchedule, payload []byte) error {
	if pingSchedule == nil {
		return errors.New("pong received without a ping schedule")
	}
	if len(payload) > 0 {
		config, err := decodeEndpointClientConfig(payload)
		if err != nil {
			if deadlineErr := c.refreshReadDeadline(conn, pingSchedule.readTimeout()); deadlineErr != nil {
				return &connectionError{op: "renew read deadline after invalid pong", err: deadlineErr}
			}
			return fmt.Errorf("decode pong client config: %w", err)
		}
		pingSchedule.update(c.effectivePingInterval(c.applyServerConfig(config)))
	}
	if err := c.refreshReadDeadline(conn, pingSchedule.readTimeout()); err != nil {
		return &connectionError{op: "renew read deadline after pong", err: err}
	}
	return nil
}

func decodeEndpointClientConfig(payload []byte) (*endpointClientConfig, error) {
	decoder := json.NewDecoder(bytes.NewReader(payload))
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	opening, ok := token.(json.Delim)
	if !ok || opening != '{' {
		return nil, errors.New("client config must be a JSON object")
	}
	config := &endpointClientConfig{}
	seen := make(map[string]struct{}, 4)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok {
			return nil, errors.New("client config field name must be a string")
		}
		if _, ok := seen[key]; ok {
			return nil, fmt.Errorf("client config contains duplicate field %q", key)
		}
		seen[key] = struct{}{}
		var value int
		switch key {
		case "ReconnectCount":
		case "ReconnectInterval":
		case "ReconnectNonce":
		case "PingInterval":
		default:
			return nil, fmt.Errorf("client config contains unknown field %q", key)
		}
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("decode client config field %q: %w", key, err)
		}
		switch key {
		case "ReconnectCount":
			config.ReconnectCount = intPointer(value)
		case "ReconnectInterval":
			config.ReconnectInterval = intPointer(value)
		case "ReconnectNonce":
			config.ReconnectNonce = intPointer(value)
		case "PingInterval":
			config.PingInterval = intPointer(value)
		}
	}
	closing, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if delimiter, ok := closing.(json.Delim); !ok || delimiter != '}' {
		return nil, errors.New("client config object is not closed")
	}
	if token, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, fmt.Errorf("client config contains trailing JSON token %v", token)
		}
		return nil, fmt.Errorf("client config trailing data: %w", err)
	}
	return config, nil
}

func intPointer(value int) *int {
	return &value
}

func (c *Client) combine(messageID, sumText, seqText string, payload []byte) ([]byte, error) {
	if messageID == "" {
		return nil, errors.New("event frame is missing message_id")
	}
	if len(messageID) > maxMessageIDBytes {
		return nil, fmt.Errorf("message_id exceeds %d bytes", maxMessageIDBytes)
	}
	sum, err := parseFragmentNumber("sum", sumText, 1, maxFragments)
	if err != nil {
		return nil, err
	}
	seq, err := parseFragmentNumber("seq", seqText, 0, sum-1)
	if err != nil {
		return nil, err
	}
	if len(payload) > maxWebSocketFrameBytes {
		return nil, fmt.Errorf("frame payload exceeds %d bytes", maxWebSocketFrameBytes)
	}
	if sum == 1 && len(payload) > maxMessageBytes {
		return nil, fmt.Errorf("message exceeds %d bytes", maxMessageBytes)
	}

	now := c.nowTime()
	c.chunksMu.Lock()
	defer c.chunksMu.Unlock()
	c.ensureFragmentMapsLocked()
	c.expireFragmentsLocked(now)
	if completed, ok := c.completed[messageID]; ok && now.Before(completed.expiresAt) {
		return nil, nil
	}
	if sum == 1 {
		completed := &completedMessage{expiresAt: now.Add(c.fragmentTTLValue())}
		c.rememberCompletedLocked(messageID, completed)
		c.scheduleCompletedExpiryLocked(messageID, completed)
		return payload, nil
	}

	partial := c.chunks[messageID]
	if partial == nil {
		if len(c.chunks) >= maxActiveMessages {
			return nil, fmt.Errorf("active fragmented messages exceed %d", maxActiveMessages)
		}
		partial = &partialMessage{
			sum:       sum,
			parts:     make([][]byte, sum),
			received:  make([]bool, sum),
			expiresAt: now.Add(c.fragmentTTLValue()),
		}
		c.chunks[messageID] = partial
		c.schedulePartialExpiryLocked(messageID, partial)
	} else if partial.sum != sum {
		c.deletePartialLocked(messageID)
		return nil, fmt.Errorf("message %q changed sum from %d to %d", messageID, partial.sum, sum)
	}

	if partial.received[seq] {
		if bytes.Equal(partial.parts[seq], payload) {
			return nil, nil
		}
		c.deletePartialLocked(messageID)
		return nil, fmt.Errorf("message %q has conflicting duplicate seq %d", messageID, seq)
	}
	if partial.size+len(payload) > maxMessageBytes {
		c.deletePartialLocked(messageID)
		return nil, fmt.Errorf("message %q exceeds %d bytes", messageID, maxMessageBytes)
	}
	partial.parts[seq] = append([]byte(nil), payload...)
	partial.received[seq] = true
	partial.count++
	partial.size += len(payload)
	if partial.count != partial.sum {
		return nil, nil
	}

	result := make([]byte, 0, partial.size)
	for _, part := range partial.parts {
		result = append(result, part...)
	}
	c.deletePartialLocked(messageID)
	completed := &completedMessage{expiresAt: now.Add(c.fragmentTTLValue())}
	c.rememberCompletedLocked(messageID, completed)
	c.scheduleCompletedExpiryLocked(messageID, completed)
	return result, nil
}

func parseFragmentNumber(name, text string, minValue, maxValue int) (int, error) {
	if text == "" {
		return 0, fmt.Errorf("event frame is missing %s", name)
	}
	value, err := strconv.Atoi(text)
	if err != nil || value < minValue || value > maxValue {
		return 0, fmt.Errorf("invalid %s %q: expected %d..%d", name, text, minValue, maxValue)
	}
	return value, nil
}

func (c *Client) expireFragmentsLocked(now time.Time) {
	for messageID, partial := range c.chunks {
		if !now.Before(partial.expiresAt) {
			c.deletePartialLocked(messageID)
		}
	}
	for messageID, completed := range c.completed {
		if !now.Before(completed.expiresAt) {
			c.deleteCompletedLocked(messageID)
		}
	}
}

func (c *Client) fragmentTTLValue() time.Duration {
	if c.fragmentTTL <= 0 {
		return defaultFragmentTTL
	}
	return c.fragmentTTL
}

func (c *Client) schedulePartialExpiryLocked(messageID string, partial *partialMessage) {
	schedule := c.scheduleExpiry
	if schedule == nil {
		return
	}
	generation := c.fragmentGeneration
	delay := partial.expiresAt.Sub(c.nowTime())
	if delay < 0 {
		delay = 0
	}
	partial.timer = schedule(delay, func() {
		now := c.nowTime()
		c.chunksMu.Lock()
		defer c.chunksMu.Unlock()
		if c.fragmentGeneration != generation || c.chunks[messageID] != partial {
			return
		}
		if !now.Before(partial.expiresAt) {
			c.deletePartialLocked(messageID)
		}
	})
}

func (c *Client) scheduleCompletedExpiryLocked(messageID string, completed *completedMessage) {
	schedule := c.scheduleExpiry
	if schedule == nil {
		return
	}
	generation := c.fragmentGeneration
	delay := completed.expiresAt.Sub(c.nowTime())
	if delay < 0 {
		delay = 0
	}
	completed.timer = schedule(delay, func() {
		now := c.nowTime()
		c.chunksMu.Lock()
		defer c.chunksMu.Unlock()
		if c.fragmentGeneration != generation || c.completed[messageID] != completed {
			return
		}
		if !now.Before(completed.expiresAt) {
			c.deleteCompletedLocked(messageID)
		}
	})
}

func (c *Client) rememberCompletedLocked(messageID string, completed *completedMessage) {
	if _, ok := c.completed[messageID]; ok {
		c.deleteCompletedLocked(messageID)
		c.completed[messageID] = completed
		return
	}
	if len(c.completed) >= maxRecentMessageIDs {
		var oldestID string
		var oldestExpiry time.Time
		for candidate, entry := range c.completed {
			if oldestID == "" || entry.expiresAt.Before(oldestExpiry) {
				oldestID = candidate
				oldestExpiry = entry.expiresAt
			}
		}
		c.deleteCompletedLocked(oldestID)
	}
	c.completed[messageID] = completed
}

func newReconnectNonce() func(time.Duration) time.Duration {
	random := rand.New(rand.NewSource(time.Now().UnixNano()))
	var mu sync.Mutex
	return func(max time.Duration) time.Duration {
		if max <= 0 {
			return 0
		}
		mu.Lock()
		delay := time.Duration(random.Int63n(int64(max) + 1))
		mu.Unlock()
		return delay
	}
}

func classifyWebSocketDialError(resp *http.Response, err error) error {
	if resp != nil {
		_ = resp.Body.Close()
		dialErr := fmt.Errorf("websocket dial HTTP %d: %w", resp.StatusCode, err)
		if isPermanentHandshakeAuth(resp) {
			return dialErr
		}
		if isRetryableHTTPStatus(resp.StatusCode) || errors.Is(err, websocket.ErrBadHandshake) {
			return markRetryable(dialErr)
		}
		return dialErr
	}
	if errors.Is(err, websocket.ErrBadHandshake) {
		return markRetryable(fmt.Errorf("websocket dial: %w", err))
	}
	return classifyNetworkError("websocket dial", err)
}

func isPermanentHandshakeAuth(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return true
	}
	code, err := strconv.Atoi(resp.Header.Get("Handshake-Status"))
	return err == nil && (code == http.StatusForbidden || code == 514)
}

func classifyNetworkError(op string, err error) error {
	wrapped := fmt.Errorf("%s: %w", op, err)
	if isTransientNetworkError(err) {
		return markRetryable(wrapped)
	}
	return wrapped
}

func markRetryable(err error) error {
	if err == nil || isRetryableError(err) {
		return err
	}
	return &retryableError{err: err}
}

func isRetryableError(err error) bool {
	var retryable *retryableError
	if errors.As(err, &retryable) {
		return true
	}
	var connection *connectionError
	return errors.As(err, &connection)
}

func isRetryableHTTPStatus(status int) bool {
	return status == http.StatusRequestTimeout ||
		status == http.StatusTooManyRequests ||
		status >= http.StatusInternalServerError && status <= 599
}

func isRetryableBootstrapCode(code int) bool {
	return code == feishuSystemBusyCode ||
		code == feishuInternalErrorCode ||
		isRetryableHTTPStatus(code)
}

func isTransientNetworkError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return dnsErr.IsTimeout || dnsErr.IsTemporary || dnsErr.IsNotFound
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary())
}

func (c *Client) storeCompletedACK(messageID string, ack []byte, delivery Delivery) {
	now := c.nowTime()
	c.chunksMu.Lock()
	defer c.chunksMu.Unlock()
	c.ensureFragmentMapsLocked()
	c.expireFragmentsLocked(now)
	completed := c.completed[messageID]
	if completed == nil {
		completed = &completedMessage{}
		c.rememberCompletedLocked(messageID, completed)
	} else if completed.timer != nil {
		completed.timer.Stop()
		completed.timer = nil
	}
	completed.expiresAt = now.Add(c.fragmentTTLValue())
	completed.ack = append(completed.ack[:0], ack...)
	completed.delivery = delivery
	c.scheduleCompletedExpiryLocked(messageID, completed)
}

func (c *Client) completedACK(messageID string) ([]byte, Delivery) {
	now := c.nowTime()
	c.chunksMu.Lock()
	defer c.chunksMu.Unlock()
	c.ensureFragmentMapsLocked()
	c.expireFragmentsLocked(now)
	completed := c.completed[messageID]
	if completed == nil || len(completed.ack) == 0 {
		return nil, Delivery{}
	}
	return append([]byte(nil), completed.ack...), completed.delivery
}

func (c *Client) deletePartialLocked(messageID string) {
	partial := c.chunks[messageID]
	delete(c.chunks, messageID)
	if partial != nil && partial.timer != nil {
		partial.timer.Stop()
		partial.timer = nil
	}
}

func (c *Client) deleteCompletedLocked(messageID string) {
	completed := c.completed[messageID]
	delete(c.completed, messageID)
	if completed != nil && completed.timer != nil {
		completed.timer.Stop()
		completed.timer = nil
	}
}

func (c *Client) ensureFragmentMapsLocked() {
	if c.chunks == nil {
		c.chunks = make(map[string]*partialMessage)
	}
	if c.completed == nil {
		c.completed = make(map[string]*completedMessage)
	}
}

func (c *Client) resetFragments() {
	c.chunksMu.Lock()
	for messageID := range c.chunks {
		c.deletePartialLocked(messageID)
	}
	for messageID := range c.completed {
		c.deleteCompletedLocked(messageID)
	}
	c.fragmentGeneration++
	c.chunks = make(map[string]*partialMessage)
	c.completed = make(map[string]*completedMessage)
	c.chunksMu.Unlock()
}

func (c *Client) pingLoop(ctx context.Context, conn *websocket.Conn, endpoint string, pingSchedule *pingSchedule) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("parse websocket endpoint: %w", err)
	}
	serviceID, err := strconv.ParseInt(u.Query().Get("service_id"), 10, 32)
	if err != nil {
		return fmt.Errorf("parse websocket service_id: %w", err)
	}
	if pingSchedule == nil {
		return errors.New("ping loop started without a schedule")
	}
	timer := time.NewTimer(pingSchedule.current())
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-pingSchedule.changed:
			resetTimer(timer, pingSchedule.current())
		case <-timer.C:
			h := headers{}
			h.add("type", "ping")
			frame := Frame{Method: 0, Service: int32(serviceID), Headers: h}
			data, err := frame.Marshal()
			if err != nil {
				return fmt.Errorf("marshal ping: %w", err)
			}
			if err := c.write(conn, websocket.BinaryMessage, data); err != nil {
				return &connectionError{op: "write ping", err: err}
			}
			timer.Reset(pingSchedule.current())
		}
	}
}

func newPingSchedule(interval time.Duration) *pingSchedule {
	return &pingSchedule{
		interval: usablePingInterval(interval),
		changed:  make(chan struct{}, 1),
	}
}

func (s *pingSchedule) current() time.Duration {
	s.mu.RLock()
	interval := s.interval
	s.mu.RUnlock()
	return interval
}

func (s *pingSchedule) readTimeout() time.Duration {
	interval := s.current()
	const maxDuration = time.Duration(1<<63 - 1)
	if interval > maxDuration/2 {
		return maxDuration
	}
	return 2 * interval
}

func (s *pingSchedule) update(interval time.Duration) {
	interval = usablePingInterval(interval)
	s.mu.Lock()
	changed := s.interval != interval
	s.interval = interval
	s.mu.Unlock()
	if changed {
		select {
		case s.changed <- struct{}{}:
		default:
		}
	}
}

func usablePingInterval(interval time.Duration) time.Duration {
	if interval <= 0 {
		return defaultPingInterval
	}
	return interval
}

func resetTimer(timer *time.Timer, delay time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(delay)
}

func (c *Client) write(conn *websocket.Conn, messageType int, data []byte) error {
	if conn == nil {
		return errors.New("websocket is closed")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := conn.SetWriteDeadline(c.nowTime().Add(writeTimeout)); err != nil {
		return err
	}
	if c.writeHook != nil {
		return c.writeHook(conn, messageType, data)
	}
	return conn.WriteMessage(messageType, data)
}

func (c *Client) setConn(conn *websocket.Conn) {
	c.connMu.Lock()
	c.conn = conn
	c.connMu.Unlock()
}

func (c *Client) closeConn(conn *websocket.Conn) {
	if conn == nil {
		return
	}
	c.connMu.Lock()
	if c.conn == conn {
		c.conn = nil
	}
	c.connMu.Unlock()
	_ = conn.Close()
}

func (c *Client) refreshReadDeadline(conn *websocket.Conn, timeout time.Duration) error {
	return conn.SetReadDeadline(c.nowTime().Add(timeout))
}

func (c *Client) nowTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) notifyWatcher(delta int) {
	if c.watcherHook != nil {
		c.watcherHook(delta)
	}
}

func (b *reconnectBackoff) next(connectedFor time.Duration, jitter func(time.Duration) time.Duration) time.Duration {
	if b.current <= 0 || connectedFor >= stableConnectionPeriod {
		b.current = initialReconnectDelay
	}
	base := b.current
	if b.current < maxReconnectDelay {
		b.current *= 2
		if b.current > maxReconnectDelay {
			b.current = maxReconnectDelay
		}
	}
	delay := base
	if jitter != nil {
		delay = jitter(base)
	}
	if delay < 0 {
		return 0
	}
	if delay > maxReconnectDelay {
		return maxReconnectDelay
	}
	return delay
}

func newReconnectJitter() func(time.Duration) time.Duration {
	random := rand.New(rand.NewSource(time.Now().UnixNano()))
	var mu sync.Mutex
	return func(base time.Duration) time.Duration {
		span := base * reconnectJitterPercent / 100
		if span <= 0 {
			return base
		}
		mu.Lock()
		delta := time.Duration(random.Int63n(int64(2*span) + 1))
		mu.Unlock()
		return base - span + delta
	}
}

func waitContext(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func normalizeServerReconnectPolicy(config *endpointClientConfig) reconnectPolicy {
	policy := reconnectPolicy{maxAttempts: unlimitedReconnects}
	return mergeServerReconnectPolicy(policy, config)
}

func mergeServerReconnectPolicy(policy reconnectPolicy, config *endpointClientConfig) reconnectPolicy {
	if config == nil {
		return policy
	}
	if config.ReconnectCount != nil {
		policy.maxAttempts = boundedServerReconnectCount(*config.ReconnectCount)
	}
	if config.ReconnectInterval != nil {
		policy.interval = boundedServerReconnectIntervalSeconds(*config.ReconnectInterval)
	}
	if config.ReconnectNonce != nil {
		policy.nonce = boundedServerReconnectNonceSeconds(*config.ReconnectNonce)
	}
	return policy
}

func boundedServerReconnectCount(count int) int {
	if count < unlimitedReconnects {
		return unlimitedReconnects
	}
	if count > maxReconnectAttempts {
		return maxReconnectAttempts
	}
	return count
}

func boundedServerReconnectIntervalSeconds(seconds int) time.Duration {
	if seconds <= 0 {
		return minReconnectInterval
	}
	maxSeconds := int(maxReconnectDelay / time.Second)
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	return time.Duration(seconds) * time.Second
}

func boundedServerReconnectNonceSeconds(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	maxSeconds := int(maxReconnectDelay / time.Second)
	if seconds > maxSeconds {
		seconds = maxSeconds
	}
	return time.Duration(seconds) * time.Second
}

func (c *Client) applyServerConfig(config *endpointClientConfig) time.Duration {
	c.configMu.Lock()
	c.reconnectPolicy = mergeServerReconnectPolicy(c.reconnectPolicy, config)
	if config != nil && config.PingInterval != nil {
		c.pingInterval = pingIntervalFromSeconds(*config.PingInterval)
	}
	pingInterval := normalizeServerPingInterval(c.pingInterval)
	c.configMu.Unlock()
	return pingInterval
}

func (c *Client) currentPingInterval() time.Duration {
	c.configMu.RLock()
	interval := c.pingInterval
	c.configMu.RUnlock()
	return normalizeServerPingInterval(interval)
}

func (c *Client) effectivePingInterval(interval time.Duration) time.Duration {
	if c.pingIntervalOverride > 0 {
		return c.pingIntervalOverride
	}
	return normalizeServerPingInterval(interval)
}

func (c *Client) currentReconnectPolicy() reconnectPolicy {
	c.configMu.RLock()
	policy := c.reconnectPolicy
	c.configMu.RUnlock()
	policy.maxAttempts = boundedServerReconnectCount(policy.maxAttempts)
	policy.interval = clampReconnectDelay(policy.interval)
	policy.nonce = clampReconnectDelay(policy.nonce)
	return policy
}

func (p reconnectPolicy) delay(local time.Duration, first bool, nonce func(time.Duration) time.Duration) time.Duration {
	delay := clampReconnectDelay(local)
	if p.interval > delay {
		delay = p.interval
	}
	if first && p.nonce > 0 {
		extra := p.nonce
		if nonce != nil {
			extra = nonce(p.nonce)
		}
		if extra < 0 {
			extra = 0
		}
		if extra > p.nonce {
			extra = p.nonce
		}
		if delay >= maxReconnectDelay-extra {
			return maxReconnectDelay
		}
		delay += extra
	}
	return clampReconnectDelay(delay)
}

func clampReconnectDelay(delay time.Duration) time.Duration {
	if delay < 0 {
		return 0
	}
	if delay > maxReconnectDelay {
		return maxReconnectDelay
	}
	return delay
}
