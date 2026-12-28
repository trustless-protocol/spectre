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
	Lines   []string // text with light markup: *bold*, _italic_, `code`, • and ◦ bullets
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
	// Send delivers msg to each of the app's destinations (Slack: channels).
	// When some got it and others did not, it returns a *PartialError.
	Send(ctx context.Context, msg Message) error
}

// PartialError: the message reached some destinations but not all. It counts
// as delivered. Sending it again would repeat it, every round, to the
// destinations that already have it, for as long as a broken one keeps
// refusing (a channel the app was never invited to).
type PartialError struct{ Err error }

func (e *PartialError) Error() string { return "delivered in part: " + e.Err.Error() }
func (e *PartialError) Unwrap() error { return e.Err }

// Delivered reports whether a Send that returned err reached at least one
// destination: no error, or a *PartialError.
func Delivered(err error) bool {
	var partial *PartialError
	return err == nil || errors.As(err, &partial)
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

// Send logs msg and delivers it to every app. The error names each app that
// failed. When at least one destination got the message, the error is a
// *PartialError: the caller counts the message as sent and does not retry it,
// so a destination that failed misses this one message. When none got it, the
// caller retries the whole message next round.
func (n *Notifier) Send(ctx context.Context, msg Message) error {
	n.log.Info("message", "text", msg.Text())
	var errs []error
	delivered := false
	for _, a := range n.apps {
		sctx, cancel := context.WithTimeout(ctx, sendTimeout)
		err := a.Send(sctx, msg)
		cancel()
		if Delivered(err) {
			delivered = true
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.Name(), err))
		}
	}
	err := errors.Join(errs...)
	if err != nil && delivered {
		return &PartialError{Err: err}
	}
	return err
}
