package telegram

import (
	"context"
	"strings"
	"testing"
)

func TestErrorsDoNotLeakToken(t *testing.T) {
	b := NewBot("123:SECRET", 1, nil)
	b.SetBaseURL("http://127.0.0.1:1")
	_, errGet := b.getUpdates(context.Background(), 1)
	_, errSend := b.sendHTTP(context.Background(), "x")
	for _, err := range []error{errGet, errSend} {
		if err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Fatalf("missing error or token leaked: %v", err)
		}
	}
}
