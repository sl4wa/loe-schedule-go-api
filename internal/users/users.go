// Package users reports the subscribers with their Telegram profiles.
package users

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/sl4wa/loe-schedule-go-api/internal/store"
	"github.com/sl4wa/loe-schedule-go-api/internal/telegram"
	"github.com/sl4wa/loe-schedule-go-api/internal/text"
)

// Telegram is what the report needs from the Bot API.
type Telegram interface {
	GetChat(ctx context.Context, chatID int64) (telegram.Chat, error)
}

// Store lists the subscribers.
type Store interface {
	Users(ctx context.Context) ([]store.User, error)
}

// Report writes every subscriber whose profile Telegram returns as a table,
// sorted by chat id; chats without a profile are logged and left out.
func Report(ctx context.Context, w io.Writer, tg Telegram, st Store, log *slog.Logger) error {
	subscribers, err := st.Users(ctx)
	if err != nil {
		return fmt.Errorf("load users: %w", err)
	}
	if len(subscribers) == 0 {
		_, err := io.WriteString(w, "No users found.\n")
		return err
	}

	var rows [][]string
	for _, u := range subscribers {
		chat, err := tg.GetChat(ctx, u.ChatID)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Warn("failed to get info for chat", "chat", u.ChatID, "err", err)
			continue
		}
		rows = append(rows, row(chat, u))
	}
	if err := text.WriteTable(w, []string{"Chat ID", "Username", "Name", "Street", "Building"}, rows); err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "\nTotal Users: %d\n", len(rows))
	return err
}

func row(chat telegram.Chat, u store.User) []string {
	return []string{
		fmt.Sprint(chat.ID),
		text.CleanCell(username(chat.Username)),
		text.CleanCell(name(chat.FirstName, chat.LastName)),
		text.CleanCell(dashIfEmpty(u.StreetName)),
		text.CleanCell(dashIfEmpty(u.Building)),
	}
}

func dashIfEmpty(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return "-"
	}
	return s
}

func username(s string) string {
	s = dashIfEmpty(s)
	if s == "-" || strings.HasPrefix(s, "@") {
		return s
	}
	return "@" + s
}

// invisible reports runes that show nothing but still make a name look
// non-empty: zero-width spaces and joiners, marks, the soft hyphen, the BOM
// and the Hangul filler.
func invisible(r rune) bool {
	switch {
	case r >= 0x200B && r <= 0x200F, r == 0x2060, r == 0x00AD, r == 0xFEFF, r == 0x3164:
		return true
	case r < 32, r == 127:
		return true
	}
	return false
}

// name joins the first and last name, each without invisible characters.
func name(first, last string) string {
	var parts []string
	for _, s := range []string{first, last} {
		if s = strings.TrimSpace(strings.Map(func(r rune) rune {
			if invisible(r) {
				return -1
			}
			return r
		}, s)); s != "" {
			parts = append(parts, s)
		}
	}
	return dashIfEmpty(strings.Join(parts, " "))
}
