package outages

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestReportGolden(t *testing.T) {
	for _, name := range []string{"duplicates", "list", "empty_hydra"} {
		t.Run(name, func(t *testing.T) {
			input, err := os.ReadFile("testdata/" + name + ".json")
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile("testdata/" + name + ".golden")
			if err != nil {
				t.Fatal(err)
			}
			outages, err := Decode(input)
			if err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			if err := Report(&got, outages, discard()); err != nil {
				t.Fatal(err)
			}
			if got.String() != string(want) {
				t.Errorf("got:\n%s\nwant:\n%s", got.String(), want)
			}
		})
	}
}

func TestDecode(t *testing.T) {
	tests := []struct {
		name string
		json string
		want []Outage
	}{
		{
			name: "string and decimal ids",
			json: `{"hydra:member":[{"dateEvent":"2024-01-01T01:00:00+00:00","datePlanIn":"2024-01-01T02:00:00+00:00",
				"city":{"name":"City"},"street":{"id":"456.0","name":"Street"},"buildingNames":"1"}]}`,
			want: []Outage{{Start: "2024-01-01T01:00:00+00:00", End: "2024-01-01T02:00:00+00:00",
				City: "City", StreetID: "456", Street: "Street", Buildings: []string{"1"}}},
		},
		{
			name: "bare array, building list, missing fields",
			json: `[{"street":{"id":12},"buildingNames":["3"," 4 ",""],"koment":"  a\r\n\r\nb  "}]`,
			want: []Outage{{StreetID: "12", Buildings: []string{"3", "4"}, Comment: "a b"}},
		},
		{
			name: "a later duplicate keeps the first position",
			json: `[{"street":{"id":12},"buildingNames":"1","dateEvent":"x","koment":"A"},
				{"street":{"id":12},"buildingNames":"2","dateEvent":"x","koment":"B"},
				{"street":{"id":12},"buildingNames":"1","dateEvent":"x","koment":"A wins"}]`,
			want: []Outage{
				{Start: "x", StreetID: "12", Buildings: []string{"1"}, Comment: "A wins"},
				{Start: "x", StreetID: "12", Buildings: []string{"2"}, Comment: "B"},
			},
		},
		{name: "no hydra:member", json: `{}`, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Decode([]byte(tt.json))
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
			for i := range got {
				if !reflect.DeepEqual(got[i], tt.want[i]) {
					t.Errorf("got %+v, want %+v", got[i], tt.want[i])
				}
			}
		})
	}
	if _, err := Decode([]byte(`{"hydra:member": [`)); err == nil {
		t.Error("Decode accepted malformed JSON")
	}
}

func TestReportPeriodAcrossDays(t *testing.T) {
	var out bytes.Buffer
	err := Report(&out, []Outage{{Start: "2024-01-01 22:00", End: "2024-01-02T03:00:00", StreetID: "1",
		Street: "S", Buildings: []string{"1"}}}, discard())
	if err != nil || !strings.Contains(out.String(), "01.01.2024 22:00 - 02.01.2024 03:00") {
		t.Errorf("Report = %q, %v", out.String(), err)
	}
	err = Report(&out, []Outage{{Start: "tomorrow", End: "x", StreetID: "1", Street: "S", Buildings: []string{"1"}}}, discard())
	if err == nil {
		t.Error("Report accepted a period that is not a date")
	}
}

func TestFetch(t *testing.T) {
	list, _ := os.ReadFile("testdata/list.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fail" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Write(list)
	}))
	defer srv.Close()
	client := &http.Client{Timeout: time.Second}

	outages, err := Fetch(context.Background(), client, srv.URL+"/ok")
	if err != nil || len(outages) != 1 || outages[0].Comment != "Repair" {
		t.Errorf("Fetch = %+v, %v", outages, err)
	}
	if _, err := Fetch(context.Background(), client, srv.URL+"/fail"); !errors.Is(err, ErrStatus) {
		t.Errorf("Fetch of an HTTP error = %v, want ErrStatus", err)
	}
}
