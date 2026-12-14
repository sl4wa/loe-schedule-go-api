// Command loe-schedule is the LOE outage schedule Telegram bot.
//
//	loe-schedule bot       long-poll Telegram and answer subscription commands
//	loe-schedule notify    one schedule broadcast pass (run by a timer)
//	loe-schedule outages   print the provider's current outages
//	loe-schedule users     print the subscribers with their profiles
//	loe-schedule api       serve the REST API over the same data
//	loe-schedule migrate   create or update the database tables
//
// Configuration comes from the environment and a .env file in the working
// directory.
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
  api       serve the REST API (API_ADDR, API_TOKEN; PPROF_ADDR for profiles)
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

	// SIGINT and SIGTERM cancel ctx; every request and wait below is bound
	// to it, so the command winds down instead of being killed mid-write.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := loadDotEnv(".env"); err != nil {
		log.Error("load .env", "err", err)
		os.Exit(1)
	}
	if err := commands[name](ctx, log); err != nil {
		log.Error("failed", "err", err)
		stop()
		os.Exit(1)
	}
}

// openStore connects to DATABASE_URL.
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
	if opts.SendTimeout, err = seconds("TELEGRAM_SEND_TIMEOUT", 20); err != nil {
		return nil, err
	}
	if opts.PollTimeout, err = seconds("TELEGRAM_POLL_TIMEOUT", 60); err != nil {
		return nil, err
	}
	if opts.PollMaxTime, err = seconds("TELEGRAM_POLL_MAX_TIME", 75); err != nil {
		return nil, err
	}
	return telegram.New(token, opts), nil
}

func runBot(ctx context.Context, log *slog.Logger) error {
	tg, err := newTelegram()
	if err != nil {
		return err
	}
	st, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	b := bot.New(tg, st, log)
	if b.Backoff, err = seconds("TELEGRAM_BOT_BACKOFF", 5); err != nil {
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
	timeout, err := seconds("SCHEDULE_FETCH_TIMEOUT", 20)
	if err != nil {
		return err
	}
	tg, err := newTelegram()
	if err != nil {
		return err
	}
	st, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer st.Close()
	source := schedule.HTTPSource{URL: url, Client: &http.Client{Timeout: timeout}}
	n := notify.New(source, tg, st, log)

	// SCHEDULE_NOW ("2026-02-13" or "2026-02-13T09:30:00") fixes the day
	// for tests and replays; otherwise today is the local date (the
	// service runs with TZ=Europe/Kyiv).
	if now := os.Getenv("SCHEDULE_NOW"); now != "" {
		day, err := schedule.ParseDate(now)
		if err != nil {
			return fmt.Errorf("invalid SCHEDULE_NOW: %w", err)
		}
		n.Now = func() time.Time { return time.Date(day.Year, day.Month, day.Day, 0, 0, 0, 0, time.Local) }
	}
	return n.Run(ctx)
}

func runOutages(ctx context.Context, log *slog.Logger) error {
	url, err := requireEnv("OUTAGE_API_URL")
	if err != nil {
		return err
	}
	timeout, err := seconds("OUTAGE_FETCH_TIMEOUT", 20)
	if err != nil {
		return err
	}
	list, err := outages.Fetch(ctx, &http.Client{Timeout: timeout}, url)
	if err != nil {
		return fmt.Errorf("failed to fetch outages: %w", err)
	}
	return outages.Report(os.Stdout, list, log)
}

func runUsers(ctx context.Context, log *slog.Logger) error {
	tg, err := newTelegram()
	if err != nil {
		return err
	}
	st, err := openStore(ctx)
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
