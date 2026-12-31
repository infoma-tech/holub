package store

import (
	"testing"
	"time"
)

func TestTraffic(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	now := time.Now().Truncate(time.Hour)
	old := now.Add(-HistoryTime - 48*time.Hour)
	for range 2 {
		if err := s.AddTraffic(ctx, []Traffic{{old, "sent", 7}, {now, "sent", 2}, {now, "received", 1}}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.Traffic(ctx, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, e := range list {
		if !e.Hour.Equal(now) {
			t.Errorf("kept %v", e)
		}
		got[e.Event] = e.Count
	}
	if got["sent"] != 4 || got["received"] != 2 {
		t.Errorf("got %v", got)
	}
}

func TestBounces(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	now := time.Now()
	for _, b := range []Bounce{{now.Add(-HistoryTime - time.Hour), "a", "old", "x"}, {now, "a", "first", "x"}, {now, "a", "second", "x"}} {
		if err := s.AddBounce(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	list, err := s.Bounces(ctx, time.Unix(0, 0), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Recipient != "second" || list[1].Recipient != "first" {
		t.Errorf("got %v", list)
	}
}
