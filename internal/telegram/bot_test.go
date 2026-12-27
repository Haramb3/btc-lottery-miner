package telegram

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTelegramBotAuthAndMessaging(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	sentCh := make(chan string, 10)
	servedUpdates := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			var body struct {
				ChatID int64  `json:"chat_id"`
				Text   string `json:"text"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			sent = append(sent, body.Text)
			mu.Unlock()
			sentCh <- body.Text
			_, _ = w.Write([]byte(`{"ok":true,"result":{}}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			mu.Lock()
			first := !servedUpdates
			servedUpdates = true
			mu.Unlock()
			if first {
				// Update 1 is from an unauthorized stranger (must be ignored).
				// Update 2 is from the authorized owner chat ID 42.
				_, _ = w.Write([]byte(`{"ok":true,"result":[
					{"update_id":1,"message":{"chat":{"id":999},"text":"/status"}},
					{"update_id":2,"message":{"chat":{"id":42},"text":"/status@myminerbot"}}
				]}`))
				return
			}
			time.Sleep(50 * time.Millisecond)
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var cmdCalls int
	bot := NewBot("FAKE_TOKEN", 42, func(cmd, args string) string {
		cmdCalls++
		return "REPLY:" + cmd
	})
	bot.minGap = 10 * time.Millisecond
	bot.SetBaseURL(srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go bot.Run(ctx)

	if err := bot.SendPriority(ctx, "BLOCK_ALERT"); err != nil {
		t.Fatalf("SendPriority failed: %v", err)
	}

	gotAlert := false
	gotReply := false
	for !(gotAlert && gotReply) {
		select {
		case msg := <-sentCh:
			if msg == "BLOCK_ALERT" {
				gotAlert = true
			}
			if msg == "REPLY:/status" {
				gotReply = true
			}
		case <-ctx.Done():
			t.Fatalf("timed out (gotAlert=%v gotReply=%v sent=%v)", gotAlert, gotReply, sent)
		}
	}

	if cmdCalls != 1 {
		t.Fatalf("expected exactly 1 authorized command call, got %d", cmdCalls)
	}
}
