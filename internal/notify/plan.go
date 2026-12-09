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

// day is a day of the schedule being sent.
type day struct {
	item   schedule.Item
	groups schedule.Groups // the parsed group schedule, nil for a free text
	old    schedule.Groups // the saved group schedule, when there is one
	// unchanged holds the groups that kept their saved hours: their
	// followers are not told again.
	unchanged map[string]bool
}

func newDay(item schedule.Item, previous string) day {
	d := day{item: item, unchanged: map[string]bool{}}
	d.groups, _ = schedule.ParseGroups(item.Text)
	if previous != "" {
		d.old, _ = schedule.ParseGroups(previous)
	}
	if d.groups == nil || d.old == nil {
		return d
	}
	for _, g := range d.groups {
		if old, ok := d.old.Find(g.Name); ok && old.SameHours(g) {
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

// match is the outcome of comparing the provider's schedule with the saved
// one.
type match struct {
	changed []day     // days whose text changed, for initialized subscribers
	current []day     // every day the provider lists, for new subscribers
	next    [2]string // the state to save
}

// matchDays picks the latest item for today and tomorrow. Only days whose
// text changed are sent again; a day the provider no longer lists keeps its
// saved text.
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

// planner builds batches. It keeps every image it renders, so new
// subscribers get the same *store.Photo (one row, one upload) as everyone
// else.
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

// batches sends days to users as images, or as text when a day is not a
// group schedule or an image cannot be drawn. Each day is its own message:
// Telegram crops album items into a mosaic, which makes a schedule
// unreadable.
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

// logChangedDay logs what changed on a day and what each group follower
// gets, so a broadcast can be traced back to the provider's update.
func logChangedDay(log *slog.Logger, d day, users []store.User) {
	date := d.item.Date.String()
	log.Info("match: day changed", "date", date, "source", d.item.SourceID,
		"updated", d.item.Updated.Format("2006-01-02 15:04"))
	if d.groups == nil {
		log.Info("match: not a group schedule, everyone gets the text", "date", date)
	}
	for _, g := range d.groups {
		if d.unchanged[g.Name] {
			continue
		}
		before := "none saved"
		if old, ok := d.old.Find(g.Name); ok {
			before = old.Hours()
		}
		log.Info("match: group changed", "date", date, "group", g.Name, "from", before, "to", g.Hours())
	}
	all := 0
	for _, u := range users {
		if u.Group == "" {
			all++
			continue
		}
		group, skip := d.target(u)
		what := "gets the text"
		switch {
		case skip:
			what = "skipped, hours unchanged"
		case group != "":
			what = "gets its group image"
		case d.groups != nil:
			what = "gets all groups, group not listed"
		}
		log.Info("match: follower", "date", date, "chat", u.ChatID, "group", u.Group, "outcome", what)
	}
	log.Info("match: subscribers without a group get every change", "date", date, "count", all)
}
