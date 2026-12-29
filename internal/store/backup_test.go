package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func restored(t *testing.T, backup []byte) *Store {
	t.Helper()
	dir, ctx := t.TempDir(), t.Context()
	s, err := Open(ctx, dir)
	must(t, err)
	must(t, s.Restore(ctx, bytes.NewReader(backup)))
	must(t, s.Close())
	must(t, TakeRestored(ctx, dir))
	must(t, TakeRestored(ctx, dir)) // does nothing any more
	s, err = Open(ctx, dir)
	must(t, err)
	t.Cleanup(func() { must(t, s.Close()) })
	return s
}

// A backup must be whole even if mail comes and goes while it is written.
func TestBackupWhileInUse(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	a := account(t, s)
	must(t, s.AddAccount(ctx, "empty@example.org"))
	for i := range 50 {
		deliver(t, a, "Subject: old", "", fmt.Sprint(i))
	}
	busy, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; busy.Err() == nil; i++ {
			_ = a.Deliver(ctx, Inbox, strings.NewReader(fmt.Sprintf("Subject: new\r\n\r\n%d", i)), time.Now())
			list, _ := a.Messages(ctx, Inbox)
			_ = a.Destroy(ctx, list[0].Mailbox, []int64{list[len(list)/2].ID})
		}
	})
	for range 5 {
		var b bytes.Buffer
		must(t, s.Backup(ctx, &b))
		r := restored(t, b.Bytes())
		id, err := r.Lookup(ctx, "ann@example.org")
		must(t, err)
		copied, release, err := r.Account(ctx, id)
		must(t, err)
		list, err := copied.Messages(ctx, Inbox)
		must(t, err)
		if len(list) < 40 {
			t.Errorf("%d messages", len(list))
		}
		must(t, copied.Deliver(ctx, Inbox, strings.NewReader("Subject: after\r\n\r\nx"), time.Now()))
		release()
		if id, err = r.Lookup(ctx, "empty@example.org"); err != nil {
			t.Fatal(err)
		}
		copied, release, err = r.Account(ctx, id)
		must(t, err)
		must(t, copied.Deliver(ctx, Inbox, strings.NewReader("Subject: first\r\n\r\nx"), time.Now()))
		release()
	}
	stop()
	wg.Wait()
}

func TestBadRestore(t *testing.T) {
	s, ctx := newStore(t), t.Context()
	a := account(t, s)
	deliver(t, a, "Subject: x", "", "find this text")
	var b bytes.Buffer
	must(t, s.Backup(ctx, &b))
	if err := s.Restore(ctx, bytes.NewReader(b.Bytes())); err == nil {
		t.Error("restored over existing accounts")
	}
	empty, err := Open(ctx, t.TempDir())
	must(t, err)
	defer func() { must(t, empty.Close()) }()
	for name, bad := range map[string][]byte{
		"cut off":  b.Bytes()[:b.Len()/2],
		"nothing":  nil,
		"changed":  bytes.Replace(b.Bytes(), []byte("find this text"), []byte("find that text"), 1),
		"escaping": bytes.ReplaceAll(b.Bytes(), []byte("accounts/1/blobs/"), []byte("accounts/../../x/")),
	} {
		if err := empty.Restore(ctx, bytes.NewReader(bad)); err == nil {
			t.Errorf("%s: restored", name)
		}
	}
	if _, err := os.Stat(filepath.Join(empty.dir, restoredDir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("something is left: %v", err)
	}
	// An account that was added meanwhile must not get lost.
	must(t, empty.Restore(ctx, bytes.NewReader(b.Bytes())))
	must(t, empty.AddDomain(ctx, "new.example"))
	if err := TakeRestored(ctx, empty.dir); err == nil {
		t.Error("the restored backup replaced a domain")
	}
}
