package text

import (
	"strings"
	"testing"
)

func TestMessage(t *testing.T) {
	if got := Message("bot.group_set", "2.1"); !strings.HasPrefix(got, "Тепер ви отримуватимете графік для групи 2.1.") {
		t.Errorf("Message = %q", got)
	}
	if got := Message("schedule.today"); got != "сьогодні" {
		t.Errorf("Message = %q", got)
	}
	for name, call := range map[string]func(){
		"unknown key":   func() { Message("no.such.key") },
		"missing arg":   func() { Message("bot.group_set") },
		"too many args": func() { Message("schedule.today", "x") },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("no panic")
				}
			}()
			call()
		})
	}
}

func TestTSV(t *testing.T) {
	for _, s := range []string{"", "plain", "a\tb\nc\rd\\e", `\t literal`} {
		if got := UnescapeTSV(EscapeTSV(s)); got != s {
			t.Errorf("round trip of %q = %q", s, got)
		}
	}
	if got := UnescapeTSV(`a\qb\`); got != `aqb\` {
		t.Errorf("UnescapeTSV = %q", got)
	}
}

func TestWriteTable(t *testing.T) {
	var b strings.Builder
	err := WriteTable(&b, []string{"ID", "Name"}, [][]string{{"1", "Київ"}, {"20", "A"}})
	want := "ID  Name\n--  ----\n1   Київ\n20  A   \n"
	if err != nil || b.String() != want {
		t.Errorf("got %q, %v; want %q", b.String(), err, want)
	}
	if got := CleanCell(" a\tb\x7f "); got != "a b" {
		t.Errorf("CleanCell = %q", got)
	}
}
