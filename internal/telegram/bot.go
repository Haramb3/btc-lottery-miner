package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// CommandHandler processes an authorized incoming bot command and returns an HTML reply.
type CommandHandler func(cmd, args string) string

type queuedMsg struct {
	text     string
	priority bool
}

// redact strips the bot token, which net/http embeds in error URLs.
func (b *Bot) redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("telegram %s request failed: %w", ue.Op, ue.Err)
	}
	return err
}

// Bot handles rate-limited outbound Telegram messages and long-polling inbound commands.
type Bot struct {
	token   string
	chatID  int64
	baseURL string
	client  *http.Client
	handler CommandHandler

	queue     chan queuedMsg
	minGap    time.Duration
	lastSent  time.Time
	sendMu    sync.Mutex
	offset    int64
}

// NewBot constructs a Telegram Bot client.
func NewBot(token string, chatID int64, handler CommandHandler) *Bot {
	return &Bot{
		token:   token,
		chatID:  chatID,
		baseURL: "https://api.telegram.org",
		client: &http.Client{
			Timeout: 45 * time.Second,
		},
		handler: handler,
		queue:   make(chan queuedMsg, 128),
		minGap:  1200 * time.Millisecond,
	}
}

// SetBaseURL overrides the API base URL (primarily for testing).
func (b *Bot) SetBaseURL(u string) {
	b.baseURL = strings.TrimRight(u, "/")
}

// Send queues a normal HTML-formatted notification. Drops non-priority messages
// if the queue is completely full so mining never blocks on Telegram outages.
func (b *Bot) Send(htmlText string) {
	if b == nil {
		return
	}
	select {
	case b.queue <- queuedMsg{text: htmlText, priority: false}:
	default:
		log.Printf("[telegram] outbound queue full, dropping non-critical message")
	}
}

// SendPriority attempts immediate delivery (with retries) for critical alerts such as a found block.
func (b *Bot) SendPriority(ctx context.Context, htmlText string) error {
	if b == nil {
		return nil
	}
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		retryAfter, err := b.sendHTTP(ctx, htmlText)
		if err == nil {
			return nil
		}
		lastErr = err
		wait := time.Duration(attempt+1) * 2 * time.Second
		if retryAfter > 0 {
			wait = time.Duration(retryAfter+1) * time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	return lastErr
}

// Run starts the outbound sender loop and inbound getUpdates long-poller until ctx is cancelled.
func (b *Bot) Run(ctx context.Context) {
	if b == nil {
		<-ctx.Done()
		return
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		b.senderLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		b.pollLoop(ctx)
	}()
	wg.Wait()
}

// Flush sends any remaining queued messages within the given timeout (used on shutdown).
func (b *Bot) Flush(timeout time.Duration) {
	if b == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		select {
		case msg := <-b.queue:
			_, _ = b.sendHTTP(ctx, msg.text)
		default:
			return
		}
	}
}

func (b *Bot) senderLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-b.queue:
			b.waitRateLimit(ctx, msg.priority)
			if ctx.Err() != nil {
				return
			}
			retryAfter, err := b.sendHTTP(ctx, msg.text)
			if err != nil {
				log.Printf("[telegram] send failed: %v", err)
				if retryAfter > 0 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(time.Duration(retryAfter+1) * time.Second):
					}
					_, _ = b.sendHTTP(ctx, msg.text)
				}
			}
		}
	}
}

func (b *Bot) waitRateLimit(ctx context.Context, priority bool) {
	if priority {
		return
	}
	b.sendMu.Lock()
	defer b.sendMu.Unlock()
	if elapsed := time.Since(b.lastSent); elapsed < b.minGap {
		wait := b.minGap - elapsed
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
	b.lastSent = time.Now()
}

type sendMessageReq struct {
	ChatID                int64  `json:"chat_id"`
	Text                  string `json:"text"`
	ParseMode             string `json:"parse_mode"`
	DisableWebPagePreview bool   `json:"disable_web_page_preview"`
}

type apiResp struct {
	OK          bool            `json:"ok"`
	Description string          `json:"description"`
	ErrorCode   int             `json:"error_code"`
	Result      json.RawMessage `json:"result"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

func (b *Bot) sendHTTP(ctx context.Context, htmlText string) (retryAfter int, err error) {
	// Telegram hard limit is 4096 chars.
	if len(htmlText) > 4000 {
		htmlText = htmlText[:3997] + "..."
	}
	payload, err := json.Marshal(sendMessageReq{
		ChatID:                b.chatID,
		Text:                  htmlText,
		ParseMode:             "HTML",
		DisableWebPagePreview: true,
	})
	if err != nil {
		return 0, err
	}

	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", b.baseURL, b.token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := b.client.Do(req)
	if err != nil {
		return 0, b.redact(err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var parsed apiResp
	_ = json.Unmarshal(body, &parsed)
	if !parsed.OK {
		return parsed.Parameters.RetryAfter, fmt.Errorf("telegram HTTP %d: %s", resp.StatusCode, parsed.Description)
	}
	return 0, nil
}

type update struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Chat struct {
			ID int64 `json:"id"`
		} `json:"chat"`
		Text string `json:"text"`
	} `json:"message"`
}

func (b *Bot) pollLoop(ctx context.Context) {
	if b.handler == nil {
		<-ctx.Done()
		return
	}
	backoff := 2 * time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		updates, err := b.getUpdates(ctx, 25)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("[telegram] getUpdates error: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = 2 * time.Second

		for _, u := range updates {
			if u.UpdateID >= b.offset {
				b.offset = u.UpdateID + 1
			}
			if u.Message == nil {
				continue
			}
			// Strictly authorize only the configured chat ID.
			if u.Message.Chat.ID != b.chatID {
				log.Printf("[telegram] ignoring command from unauthorized chat %d", u.Message.Chat.ID)
				continue
			}
			text := strings.TrimSpace(u.Message.Text)
			if !strings.HasPrefix(text, "/") {
				continue
			}
			cmd, args, _ := strings.Cut(text, " ")
			// Strip optional @botname suffix from group commands.
			if at := strings.IndexByte(cmd, '@'); at >= 0 {
				cmd = cmd[:at]
			}
			cmd = strings.ToLower(cmd)
			args = strings.TrimSpace(args)

			reply := b.handler(cmd, args)
			if reply != "" {
				b.Send(reply)
			}
		}
	}
}

func (b *Bot) getUpdates(ctx context.Context, timeoutSec int) ([]update, error) {
	endpoint := fmt.Sprintf("%s/bot%s/getUpdates?offset=%d&timeout=%d&allowed_updates=%%5B%%22message%%22%%5D",
		b.baseURL, b.token, b.offset, timeoutSec)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, b.redact(err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var parsed apiResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode getUpdates: %w", err)
	}
	if !parsed.OK {
		return nil, fmt.Errorf("telegram getUpdates HTTP %d: %s", resp.StatusCode, parsed.Description)
	}
	var updates []update
	if err := json.Unmarshal(parsed.Result, &updates); err != nil {
		return nil, err
	}
	return updates, nil
}
