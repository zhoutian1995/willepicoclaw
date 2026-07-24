package p1fws

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const endpointPath = "/callback/ws/endpoint"

type EventHandler func(context.Context, []byte) error

type Client struct {
	appID     string
	appSecret string
	domain    string
	handler   EventHandler
	http      *http.Client
	dialer    *websocket.Dialer
	mu        sync.Mutex
	conn      *websocket.Conn
	chunks    map[string][][]byte
}

type endpointResponse struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data *struct {
		URL          string `json:"URL"`
		ClientConfig *struct {
			PingInterval int `json:"PingInterval"`
		} `json:"ClientConfig"`
	} `json:"data"`
}

type response struct {
	StatusCode int               `json:"code"`
	Headers    map[string]string `json:"headers"`
	Data       []byte            `json:"data"`
}

func New(appID, appSecret, domain string, tlsConfig *tls.Config, handler EventHandler) *Client {
	transport := &http.Transport{TLSClientConfig: tlsConfig.Clone()}
	dialer := *websocket.DefaultDialer
	dialer.TLSClientConfig = tlsConfig.Clone()
	return &Client{
		appID: appID, appSecret: appSecret, domain: domain, handler: handler,
		http: &http.Client{Timeout: 30 * time.Second, Transport: transport}, dialer: &dialer,
		chunks: make(map[string][][]byte),
	}
}

func (c *Client) Start(ctx context.Context) error {
	backoff := time.Second
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := c.run(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			fmt.Printf("feishu websocket reconnect: %v\n", err)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (c *Client) run(ctx context.Context) error {
	endpoint, pingInterval, err := c.bootstrap(ctx)
	if err != nil {
		return err
	}
	conn, resp, err := c.dialer.DialContext(ctx, endpoint, nil)
	if err != nil {
		if resp != nil {
			return fmt.Errorf("websocket dial HTTP %d: %w", resp.StatusCode, err)
		}
		return err
	}
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
	defer c.close()

	if pingInterval <= 0 {
		pingInterval = 120 * time.Second
	}
	pingCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go c.pingLoop(pingCtx, endpoint, pingInterval)
	go func() {
		<-ctx.Done()
		c.close()
	}()

	for {
		messageType, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		if messageType != websocket.BinaryMessage {
			continue
		}
		if err := c.handleFrame(ctx, data); err != nil {
			fmt.Printf("feishu frame error: %v\n", err)
		}
	}
}

func (c *Client) bootstrap(ctx context.Context) (string, time.Duration, error) {
	body, _ := json.Marshal(map[string]string{"AppID": c.appID, "AppSecret": c.appSecret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		stringsTrimRight(c.domain)+endpointPath, bytes.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("locale", "zh")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return "", 0, err
	}
	var decoded endpointResponse
	if err := json.Unmarshal(data, &decoded); err != nil {
		return "", 0, err
	}
	if resp.StatusCode != http.StatusOK || decoded.Code != 0 || decoded.Data == nil || decoded.Data.URL == "" {
		return "", 0, fmt.Errorf("bootstrap HTTP=%d code=%d msg=%s", resp.StatusCode, decoded.Code, decoded.Msg)
	}
	interval := time.Duration(0)
	if decoded.Data.ClientConfig != nil {
		interval = time.Duration(decoded.Data.ClientConfig.PingInterval) * time.Second
	}
	return decoded.Data.URL, interval, nil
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

func (c *Client) handleFrame(ctx context.Context, data []byte) error {
	var frame Frame
	if err := frame.Unmarshal(data); err != nil {
		return err
	}
	h := headers(frame.Headers)
	if frame.Method == 0 {
		return nil
	}
	if frame.Method != 1 || h.get("type") != "event" {
		return nil
	}
	payload := c.combine(h.get("message_id"), h.get("sum"), h.get("seq"), frame.Payload)
	if payload == nil {
		return nil
	}
	start := time.Now()
	status := http.StatusOK
	if c.handler != nil {
		if err := c.handler(ctx, payload); err != nil {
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
	return c.write(encoded)
}

func (c *Client) combine(messageID, sumText, seqText string, payload []byte) []byte {
	sum, _ := strconv.Atoi(sumText)
	seq, _ := strconv.Atoi(seqText)
	if sum <= 1 {
		return payload
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	parts := c.chunks[messageID]
	if len(parts) != sum {
		parts = make([][]byte, sum)
	}
	if seq < 0 || seq >= sum {
		return nil
	}
	parts[seq] = append([]byte(nil), payload...)
	c.chunks[messageID] = parts
	length := 0
	for _, part := range parts {
		if len(part) == 0 {
			return nil
		}
		length += len(part)
	}
	result := make([]byte, 0, length)
	for _, part := range parts {
		result = append(result, part...)
	}
	delete(c.chunks, messageID)
	return result
}

func (c *Client) pingLoop(ctx context.Context, endpoint string, interval time.Duration) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return
	}
	serviceID, _ := strconv.ParseInt(u.Query().Get("service_id"), 10, 32)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h := headers{}
			h.add("type", "ping")
			frame := Frame{Method: 0, Service: int32(serviceID), Headers: h}
			data, err := frame.Marshal()
			if err == nil {
				_ = c.write(data)
			}
		}
	}
}

func (c *Client) write(data []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return fmt.Errorf("websocket is closed")
	}
	return c.conn.WriteMessage(websocket.BinaryMessage, data)
}

func (c *Client) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}
