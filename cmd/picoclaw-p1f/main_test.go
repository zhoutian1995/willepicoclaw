//go:build p1f_minimal

package main

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestCompletionEndpoint(t *testing.T) {
	tests := map[string]string{
		"https://api.example/v1":                  "https://api.example/v1/chat/completions",
		"https://api.example/v1/":                 "https://api.example/v1/chat/completions",
		"https://api.example/v1/chat/completions": "https://api.example/v1/chat/completions",
	}
	for input, expected := range tests {
		if actual := completionEndpoint(input); actual != expected {
			t.Fatalf("completionEndpoint(%q)=%q, want %q", input, actual, expected)
		}
	}
}

func TestSessionStoreKeepsEightRounds(t *testing.T) {
	store := newSessionStore(8)
	for i := 0; i < 10; i++ {
		store.append("chat", "user", "assistant")
	}
	messages := store.messages("chat", "system", "latest")
	if len(messages) != 18 {
		t.Fatalf("got %d messages, want 18", len(messages))
	}
	if messages[0].Role != "system" || messages[len(messages)-1].Content != "latest" {
		t.Fatalf("unexpected context ordering: %#v", messages)
	}
}

func TestOpenAIClientRetries429(t *testing.T) {
	attempts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts++
		if attempts < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer server.Close()
	client := &openAIClient{
		endpoint: server.URL, apiKey: "test", model: "test", maxTokens: 32,
		httpClient: &http.Client{Timeout: 5 * time.Second},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := client.complete(ctx, []chatMessage{{Role: "user", Content: "hello"}})
	if err != nil {
		t.Fatal(err)
	}
	if result != "ok" || attempts != 3 {
		t.Fatalf("result=%q attempts=%d", result, attempts)
	}
}

func TestStripMentions(t *testing.T) {
	result := stripMentions("@_user_1 你好", []mentionEvent{{Key: "@_user_1"}})
	if result != "你好" {
		t.Fatalf("got %q", result)
	}
}

func TestNTPUnixTime(t *testing.T) {
	packet := make([]byte, 48)
	binary.BigEndian.PutUint32(packet[40:44], ntpEpochOffset+1767225600)
	got, err := ntpUnixTime(packet)
	if err != nil {
		t.Fatal(err)
	}
	if got.Unix() != 1767225600 {
		t.Fatalf("got %d", got.Unix())
	}
}
