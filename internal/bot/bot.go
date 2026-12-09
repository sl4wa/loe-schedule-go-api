// Package bot is the Telegram side of subscriptions: it long-polls for
// messages and answers /start, /stop, /set, /unset and bare group numbers.
// The bot keeps no conversation state; everything lives in the store.
package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/store"
	"github.com/sl4wa/loe-schedule-go-api/internal/telegram"
	"github.com/sl4wa/loe-schedule-go-api/internal/text"
)

// Telegram is what the bot needs from the Bot API.
type Telegram interface {
	GetUpdates(ctx context.Context, offset int64) ([]telegram.Update, error)
	SendMessage(ctx context.Context, chatID int64, text string, html bool) error
}

// Store is what the bot needs from the subscriber storage.
type Store interface {
	Offset(ctx context.Context) (int64, bool, error)
	SaveOffset(ctx context.Context, offset int64) error
	User(ctx context.Context, id int64) (store.User, bool, error)
	// Subscribe reports false when the chat was already subscribed; group ""
	// is every group.
	Subscribe(ctx context.Context, id int64, group string) (bool, error)
	SetGroup(ctx context.Context, id int64, group string) (previous string, err error)
	Remove(ctx context.Context, id int64) (bool, error)
}

// Bot answers subscription commands.
type Bot struct {
	tg    Telegram
	store Store
	log   *slog.Logger

	// Backoff is the pause after a failed poll; Once makes Run do a single
	// poll and return its error.
	Backoff time.Duration
	Once    bool
}

// New returns a bot.
func New(tg Telegram, st Store, log *slog.Logger) *Bot {
	return &Bot{tg: tg, store: st, log: log, Backoff: 5 * time.Second}
}

// Run polls until ctx is cancelled. A cancelled run finishes the update it
// is on, saves the offset and returns nil.
func (b *Bot) Run(ctx context.Context) error {
	b.log.Info("start, polling Telegram getUpdates")
	for {
		err := b.Poll(ctx)
		if ctx.Err() != nil {
			b.log.Info("stopped")
			return nil
		}
		if err != nil {
			if b.Once {
				return err
			}
			b.log.Error("poll failed, backing off", "err", err, "backoff", b.Backoff)
			select {
			case <-ctx.Done():
				b.log.Info("stopped")
				return nil
			case <-time.After(b.Backoff):
			}
			continue
		}
		if b.Once {
			return nil
		}
	}
}

// errHandler marks an update the bot could not handle: its offset is not
// advanced, so the update comes again after the backoff.
var errHandler = errors.New("handler failed")

// updateTimeout bounds handling one update: its database work, reply and
// offset. It applies even during shutdown, when ctx no longer does.
const updateTimeout = 30 * time.Second

// Poll fetches one batch of updates and handles them in order. The offset
// moves past each update once it is handled, even when the reply could not
// be sent: the subscription has already changed, so the update must not be
// replayed. Send failures are returned together after the batch.
func (b *Bot) Poll(ctx context.Context) error {
	offset, _, err := b.store.Offset(ctx)
	if err != nil {
		return err
	}
	updates, err := b.tg.GetUpdates(ctx, offset)
	if err != nil {
		return fmt.Errorf("poll: %w", err)
	}
	if len(updates) > 0 {
		b.log.Info("received updates", "count", len(updates))
	}

	var sendErrs []error
	for _, u := range updates {
		if ctx.Err() != nil {
			return nil // shutting down between updates
		}
		if err := b.handleUpdate(ctx, u); errors.Is(err, errHandler) {
			return err
		} else if err != nil {
			sendErrs = append(sendErrs, err)
		}
	}
	return errors.Join(sendErrs...)
}

// handleUpdate handles one update and saves the offset past it. An update
// already fetched is handled to the end even if ctx is cancelled meanwhile
// (SIGTERM): its subscription change, its reply and its offset.
func (b *Bot) handleUpdate(ctx context.Context, u telegram.Update) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), updateTimeout)
	defer cancel()
	err := b.process(ctx, u)
	if errors.Is(err, errHandler) {
		return err
	}
	if serr := b.store.SaveOffset(ctx, u.ID+1); serr != nil {
		return fmt.Errorf("%w: %w", errHandler, serr)
	}
	return err
}

func (b *Bot) process(ctx context.Context, u telegram.Update) error {
	m := u.Message
	if m == nil || m.Chat == nil || m.Text == nil {
		b.log.Info("update skipped", "update", u.ID)
		return nil
	}
	chatID := m.Chat.ID
	b.log.Info("update", "update", u.ID, "chat", chatID)

	reply, err := b.Handle(ctx, chatID, *m.Text)
	if err != nil {
		return fmt.Errorf("%w: update %d: %w", errHandler, u.ID, err)
	}
	if err := b.tg.SendMessage(ctx, chatID, reply, false); err != nil {
		b.log.Error("send failed", "chat", chatID, "err", err)
		return fmt.Errorf("reply to chat %d: %w", chatID, err)
	}
	b.log.Info("reply delivered", "chat", chatID)
	return nil
}

// Handle answers one message and returns the reply. An error means the
// subscription could not be read or changed.
func (b *Bot) Handle(ctx context.Context, chatID int64, msg string) (string, error) {
	name, rest, isCommand := parseCommand(msg)
	switch {
	case isCommand && name == "start":
		return b.start(ctx, chatID)
	case isCommand && name == "stop":
		return b.stop(ctx, chatID)
	case isCommand && name == "unset":
		return b.unset(ctx, chatID)
	case isCommand && name == "set":
		return b.set(ctx, chatID, "/set", groupArg(rest))
	}
	if group := groupArg(msg); schedule.ValidGroupName(group) {
		return b.set(ctx, chatID, "message", group)
	}
	b.logAction(chatID, "message", "not understood, shown help")
	return text.Message("bot.help"), nil
}

// logAction logs what a message did. Only commands and valid group names
// are logged, never other text a user sends.
func (b *Bot) logAction(chatID int64, command, outcome string, attrs ...any) {
	b.log.Info("bot action", append([]any{"chat", chatID, "command", command, "outcome", outcome}, attrs...)...)
}

// start subscribes the chat; an existing subscription is left as it is.
// One INSERT … ON CONFLICT DO NOTHING decides which, so two /start at once
// cannot both subscribe.
func (b *Bot) start(ctx context.Context, chatID int64) (string, error) {
	created, err := b.store.Subscribe(ctx, chatID, "") // every group
	if err != nil {
		return "", err
	}
	if !created {
		b.logAction(chatID, "/start", "already subscribed")
		return text.Message("bot.already_subscribed"), nil
	}
	b.logAction(chatID, "/start", "subscribed")
	return text.Message("bot.subscribed"), nil
}

func (b *Bot) stop(ctx context.Context, chatID int64) (string, error) {
	removed, err := b.store.Remove(ctx, chatID)
	if err != nil {
		b.logAction(chatID, "/stop", "failed", "err", err)
		return text.Message("bot.generic_error"), nil
	}
	if !removed {
		b.logAction(chatID, "/stop", "not subscribed")
		return text.Message("bot.no_subscription"), nil
	}
	b.logAction(chatID, "/stop", "unsubscribed")
	return text.Message("bot.unsubscribed"), nil
}

// followedGroup returns the chat's valid group, "" when it follows every
// group or is not subscribed.
func (b *Bot) followedGroup(ctx context.Context, chatID int64) (group string, subscribed bool, err error) {
	u, ok, err := b.store.User(ctx, chatID)
	if err != nil || !ok {
		return "", false, err
	}
	if !schedule.ValidGroupName(u.Group) {
		return "", true, nil
	}
	return u.Group, true, nil
}

// set shows the followed group when group is "", or follows group,
// subscribing the chat if needed. label names the command in the log.
func (b *Bot) set(ctx context.Context, chatID int64, label, group string) (string, error) {
	if group == "" {
		current, _, err := b.followedGroup(ctx, chatID)
		switch {
		case err != nil:
			b.logAction(chatID, label, "failed", "err", err)
			return text.Message("bot.generic_error"), nil
		case current != "":
			b.logAction(chatID, label, "shown group", "group", current)
			return text.Message("bot.group_current", current), nil
		default:
			b.logAction(chatID, label, "no group, shown usage")
			return text.Message("bot.group_usage"), nil
		}
	}
	if !schedule.ValidGroupName(group) {
		b.logAction(chatID, label, "invalid group, ignored")
		return text.Message("bot.group_invalid"), nil
	}
	old, subscribed, err := b.followedGroup(ctx, chatID)
	if err != nil {
		return "", err
	}
	if _, err := b.store.SetGroup(ctx, chatID, group); err != nil {
		return "", err
	}
	switch {
	case !subscribed:
		b.logAction(chatID, label, "subscribed with group", "group", group)
	case old == "":
		b.logAction(chatID, label, "group changed", "from", "all", "to", group)
	default:
		b.logAction(chatID, label, "group changed", "from", old, "to", group)
	}
	return text.Message("bot.group_set", group), nil
}

func (b *Bot) unset(ctx context.Context, chatID int64) (string, error) {
	if _, ok, err := b.store.User(ctx, chatID); err != nil {
		return "", err
	} else if !ok {
		b.logAction(chatID, "/unset", "not subscribed")
		return text.Message("bot.no_subscription"), nil
	}
	previous, err := b.store.SetGroup(ctx, chatID, "")
	if err != nil {
		return "", err
	}
	if previous == "" {
		b.logAction(chatID, "/unset", "no group set")
		return text.Message("bot.group_none"), nil
	}
	b.logAction(chatID, "/unset", "group removed", "group", previous)
	return text.Message("bot.group_unset"), nil
}

// parseCommand splits "/name rest" or "/name@bot rest". The name ends at
// whitespace or the end of the text, so "/started" is the command "started".
func parseCommand(msg string) (name, rest string, ok bool) {
	s, ok := strings.CutPrefix(msg, "/")
	if !ok {
		return "", "", false
	}
	n := wordLen(s)
	name, s = s[:n], s[n:]
	if after, found := strings.CutPrefix(s, "@"); found {
		m := wordLen(after)
		if m == 0 {
			return "", "", false
		}
		s = after[m:]
	}
	if name == "" || (s != "" && !strings.ContainsAny(s[:1], " \t\n\r\v\f")) {
		return "", "", false
	}
	return name, s, true
}

// wordLen is the length of the [A-Za-z0-9_] prefix of s.
func wordLen(s string) int {
	for i, c := range []byte(s) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return i
		}
	}
	return len(s)
}

// groupArg trims s and reads a comma as the dot of a group name, so "2,1"
// means 2.1.
func groupArg(s string) string {
	return strings.ReplaceAll(strings.TrimSpace(s), ",", ".")
}
