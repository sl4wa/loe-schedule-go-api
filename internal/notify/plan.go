package notify

import (
	"html"
	"log/slog"
	"strings"

	"github.com/sl4wa/loe-schedule-go-api/internal/render"
	"github.com/sl4wa/loe-schedule-go-api/internal/schedule"
	"github.com/sl4wa/loe-schedule-go-api/internal/store"
	"github.com/sl4wa/loe-schedule-go-api/internal/text"
)

type day struct {
	item   schedule.Item
	groups schedule.Groups // the parsed group schedule, nil for a free text
	// unchanged holds the groups that kept their saved hours: their
	// followers are not told again.
	unchanged map[string]bool
}

func newDay(item schedule.Item, previous string) day {
	d := day{item: item, unchanged: map[string]bool{}}
	d.groups, _ = schedule.ParseGroups(item.Text)
	if d.groups == nil || previous == "" {
		return d
	}
	saved, _ := schedule.ParseGroups(previous)
	for _, g := range d.groups {
		if old, ok := saved.Find(g.Name); ok && old.SameHours(g) {
			d.unchanged[g.Name] = true
		}
	}
	return d
}

// target is what a subscriber gets for a day: nothing (skip), their group's
// image (group), or the full image or text (neither).
func (d day) target(u store.User) (group string, skip bool) {
	if d.groups == nil || u.Group == "" {
		return "", false
	}
	if _, ok := d.groups.Find(u.Group); !ok {
		return "", false // a group the day does not list: they get everything
	}
	return u.Group, d.unchanged[u.Group]
}

type match struct {
	changed []day     // days whose text changed, for initialized subscribers
	current []day     // every day the provider lists, for new subscribers
	next    [2]string // the state to save
}

// Keep the saved text when the provider omits a day.
func matchDays(items []schedule.Item, saved [2]string, today schedule.Date) match {
	m := match{next: saved}
	for i := range saved {
		item, ok := schedule.Latest(items, today.AddDays(i))
		if !ok {
			continue
		}
		if item.Text != saved[i] {
			m.changed = append(m.changed, newDay(item, saved[i]))
		}
		m.current = append(m.current, newDay(item, ""))
		m.next[i] = item.Text
	}
	return m
}

// heading is the bold "schedule for today" line of a day's message and the
// caption of its image.
func heading(date, today schedule.Date) string {
	label := date.Provider()
	switch date {
	case today:
		label = text.Message("schedule.today")
	case today.AddDays(1):
		label = text.Message("schedule.tomorrow")
	}
	return text.Message("schedule.heading", label)
}

func groupCaption(date, today schedule.Date, group string) string {
	return heading(date, today) + "\n" + text.Message("schedule.group", group)
}

// textBlock is a day as HTML text: the heading, then every line but the
// provider's own heading.
func textBlock(d day, today schedule.Date) string {
	var b strings.Builder
	b.WriteString(heading(d.item.Date, today))
	for line := range strings.SplitSeq(d.item.Text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "Графік погодинних") {
			b.WriteString("\n")
			b.WriteString(html.EscapeString(line))
		}
	}
	return b.String()
}

// The planner shares rendered photos across batches for a single upload.
type planner struct {
	today  schedule.Date
	log    *slog.Logger
	images map[string]*store.Photo
}

func newPlanner(today schedule.Date, log *slog.Logger) *planner {
	return &planner{today: today, log: log, images: map[string]*store.Photo{}}
}

// image returns the named image, rendering it on first use.
func (p *planner) image(name string, draw func() ([]byte, error)) (*store.Photo, error) {
	if photo, ok := p.images[name]; ok {
		return photo, nil
	}
	data, err := draw()
	if err != nil {
		return nil, err
	}
	photo := &store.Photo{Name: name, Data: data}
	p.images[name] = photo
	return photo, nil
}

// Send separate images because Telegram crops album previews. Fall back to text if rendering fails.
func (p *planner) batches(users []store.User, days []day) []store.Batch {
	if len(users) == 0 || len(days) == 0 {
		return nil
	}
	for _, d := range days {
		if d.groups == nil {
			return p.textBatch(users, days)
		}
	}
	var batches []store.Batch
	for _, d := range days {
		dayBatches, err := p.dayBatches(users, d)
		if err != nil {
			p.log.Error("schedule image failed, sending text", "err", err)
			return p.textBatch(users, days)
		}
		batches = append(batches, dayBatches...)
	}
	return batches
}

// dayBatches is a day's full image for those who get it, then each group's
// image for its followers, in the provider's group order.
func (p *planner) dayBatches(users []store.User, d day) ([]store.Batch, error) {
	date := d.item.Date
	header := render.Header{Date: date, Today: p.today, Updated: d.item.Updated}
	byGroup := map[string][]store.Delivery{}
	for _, u := range users {
		if group, skip := d.target(u); !skip {
			byGroup[group] = append(byGroup[group], store.Delivery{ChatID: u.ChatID})
		}
	}

	var batches []store.Batch
	add := func(name, caption string, recipients []store.Delivery, draw func() ([]byte, error)) error {
		if len(recipients) == 0 {
			return nil
		}
		photo, err := p.image(name, draw)
		if err != nil {
			return err
		}
		for i := range recipients {
			recipients[i].Text = caption
		}
		batches = append(batches, store.Batch{Photo: photo, Day: date, Deliveries: recipients})
		return nil
	}
	err := add(date.String()+".png", heading(date, p.today), byGroup[""], func() ([]byte, error) {
		return render.Day(d.groups, header)
	})
	if err != nil {
		return nil, err
	}
	for _, g := range d.groups {
		err := add(date.String()+"-"+g.Name+".png", groupCaption(date, p.today, g.Name), byGroup[g.Name],
			func() ([]byte, error) { return render.Group(g, header) })
		if err != nil {
			return nil, err
		}
	}
	return batches, nil
}

// textBatch is one text message per subscriber holding the days they do not
// skip.
func (p *planner) textBatch(users []store.User, days []day) []store.Batch {
	blocks := make([]string, len(days))
	for i, d := range days {
		blocks[i] = textBlock(d, p.today)
	}
	var deliveries []store.Delivery
	for _, u := range users {
		var parts []string
		for i, d := range days {
			if _, skip := d.target(u); !skip {
				parts = append(parts, blocks[i])
			}
		}
		if len(parts) > 0 {
			deliveries = append(deliveries, store.Delivery{ChatID: u.ChatID, Text: strings.Join(parts, "\n\n")})
		}
	}
	if len(deliveries) == 0 {
		return nil
	}
	return []store.Batch{{Day: days[0].item.Date, Deliveries: deliveries}}
}
