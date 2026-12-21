// Package notify fans a message out to every enabled app and builds the
// bot's own messages (alerts, startup, daily summary). An app (app/slack, later
// app/discord, app/telegram) only renders and delivers a Message.
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Message is app-neutral: plain text, one item per line. Each app renders it
// in its own markup.
type Message struct {
	Title   string   // first line, shown bold where the app can
	Lines   []string // plain text
	Mention bool     // ask for attention (Slack: @here)
}

// Text is the message as plain text, for logs and for length limits.
func (m Message) Text() string {
	var b strings.Builder
	if m.Mention {
		b.WriteString("@here ")
	}
	b.WriteString(m.Title)
	for _, l := range m.Lines {
		b.WriteByte('\n')
		b.WriteString(l)
	}
	return b.String()
}

// App delivers messages to one chat service.
type App interface {
	Name() string // "slack"; same as its key in notify
	Send(ctx context.Context, msg Message) error
}

// sendTimeout bounds one message to one app, retries included.
const sendTimeout = 2 * time.Minute

// Notifier sends to every enabled app. With no app it only logs.
type Notifier struct {
	apps []App
	log  *slog.Logger
}

// New builds a notifier over apps.
func New(log *slog.Logger, apps ...App) *Notifier {
	return &Notifier{apps: apps, log: log}
}

// Apps names the enabled apps.
func (n *Notifier) Apps() []string {
	names := make([]string, len(n.apps))
	for i, a := range n.apps {
		names[i] = a.Name()
	}
	return names
}

// Send logs msg and delivers it to every app. It fails when any app fails;
// the caller then retries the whole message, so an app that already got it may
// get it twice (at least once, never zero).
func (n *Notifier) Send(ctx context.Context, msg Message) error {
	n.log.Info("message", "text", msg.Text())
	var errs []error
	for _, a := range n.apps {
		sctx, cancel := context.WithTimeout(ctx, sendTimeout)
		err := a.Send(sctx, msg)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.Name(), err))
		}
	}
	return errors.Join(errs...)
}
