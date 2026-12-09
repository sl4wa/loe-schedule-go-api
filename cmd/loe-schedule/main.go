// Command loe-schedule runs the outage bot, notifier and HTTP API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sl4wa/loe-schedule-go-api/internal/bot"
	"github.com/sl4wa/loe-schedule-go-api/internal/notify"
	"github.com/sl4wa/loe-schedule-go-api/internal/outages"
	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/store"
	"github.com/sl4wa/loe-schedule-go-api/internal/telegram"
	"github.com/sl4wa/loe-schedule-go-api/internal/users"
)

const usage = `usage: loe-schedule <command>

commands:
  bot       long-poll Telegram and answer subscription commands
  notify    fetch the schedule and send changes to subscribers
  outages   print the provider's current outages
  users     print the subscribers with their Telegram profiles
  api       serve the REST API (API_ADDR, API_TOKEN)
  migrate   create or update the database tables; run after each update
`

var commands = map[string]func(ctx context.Context, log *slog.Logger) error{
	"bot":     runBot,
	"notify":  runNotify,
	"outages": runOutages,
	"users":   runUsers,
	"api":     runAPI,
	"migrate": runMigrate,
}

func main() {
	if len(os.Args) != 2 || commands[os.Args[1]] == nil {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	name := os.Args[1]
	log := slog.New(slog.NewTextHandler(os.Stderr, nil)).With("cmd", name)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := commands[name](ctx, log); err != nil {
		log.Error("failed", "err", err)
		stop()
		os.Exit(1)
	}
}

func openStore(ctx context.Context) (*store.Store, error) {
	url, err := requireEnv("DATABASE_URL")
	if err != nil {
		return nil, err
	}
	return store.Open(ctx, url)
}

func newTelegram() (*telegram.Client, error) {
	token, err := requireEnv("TELEGRAM_BOT_TOKEN")
	if err != nil {
		return nil, err
	}
	var opts telegram.Options
	if opts.SendTimeout, err = envDuration("TELEGRAM_SEND_TIMEOUT", telegram.DefaultSendTimeout); err != nil {
		return nil, err
	}
	if opts.PollTimeout, err = envDuration("TELEGRAM_POLL_TIMEOUT", telegram.DefaultPollTimeout); err != nil {
		return nil, err
	}
	if opts.PollMaxTime, err = envDuration("TELEGRAM_POLL_MAX_TIME", telegram.DefaultPollMaxTime); err != nil {
		return nil, err
	}
	// Telegram receives the long-poll timeout in whole seconds.
	if opts.PollTimeout%time.Second != 0 {
		return nil, errors.New("TELEGRAM_POLL_TIMEOUT must be a whole number of seconds")
	}
	if opts.PollMaxTime <= opts.PollTimeout {
		return nil, errors.New("TELEGRAM_POLL_MAX_TIME must exceed TELEGRAM_POLL_TIMEOUT")
	}
	return telegram.New(token, opts), nil
}

func openBotClients(ctx context.Context) (*telegram.Client, *store.Store, error) {
	tg, err := newTelegram()
	if err != nil {
		return nil, nil, err
	}
	st, err := openStore(ctx)
	return tg, st, err
}

func runBot(ctx context.Context, log *slog.Logger) error {
	tg, st, err := openBotClients(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	b := bot.New(tg, st, log)
	if b.Backoff, err = envDuration("TELEGRAM_BOT_BACKOFF", 5*time.Second); err != nil {
		return err
	}
	b.Once = os.Getenv("BOT_ONCE") == "1"
	return b.Run(ctx)
}

func runNotify(ctx context.Context, log *slog.Logger) error {
	url, err := requireEnv("SCHEDULE_API_URL")
	if err != nil {
		return err
	}
	timeout, err := envDuration("SCHEDULE_FETCH_TIMEOUT", 20*time.Second)
	if err != nil {
		return err
	}
	tg, st, err := openBotClients(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	source := schedule.HTTPSource{URL: url, Client: &http.Client{Timeout: timeout}}
	n := notify.New(source, tg, st, log)

	// SCHEDULE_NOW fixes local time for replaying a saved schedule.
	if now := os.Getenv("SCHEDULE_NOW"); now != "" {
		day, err := schedule.ParseDate(now)
		if err != nil {
			return fmt.Errorf("invalid SCHEDULE_NOW: %w", err)
		}
		n.Now = func() time.Time { return time.Date(day.Year, day.Month, day.Day, 0, 0, 0, 0, time.Local) }
	}
	return n.Run(ctx)
}

func outageClient() (*http.Client, string, error) {
	url, err := requireEnv("OUTAGE_API_URL")
	if err != nil {
		return nil, "", err
	}
	timeout, err := envDuration("OUTAGE_FETCH_TIMEOUT", 20*time.Second)
	if err != nil {
		return nil, "", err
	}
	return &http.Client{Timeout: timeout}, url, nil
}

func runOutages(ctx context.Context, log *slog.Logger) error {
	client, url, err := outageClient()
	if err != nil {
		return err
	}
	list, err := outages.Fetch(ctx, client, url)
	if err != nil {
		return fmt.Errorf("failed to fetch outages: %w", err)
	}
	return outages.Report(os.Stdout, list, log)
}

func runUsers(ctx context.Context, log *slog.Logger) error {
	tg, st, err := openBotClients(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	err = users.Report(ctx, os.Stdout, tg, st, log)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
