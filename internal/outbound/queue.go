// Package outbound delivers the mail that users send, directly to the servers
// of the recipients.
package outbound

import (
	"context"
	"errors"
	"log/slog"
	"net/textproto"
	"sync"
	"time"

	"github.com/emersion/go-smtp"

	"github.com/infoma-tech/holub/internal/store"
)

const (
	// giveUpAfter is how long a message is tried before it bounces.
	giveUpAfter = 5 * 24 * time.Hour
	// attemptTime bounds one attempt. The lease is longer, so that no other
	// attempt starts meanwhile.
	attemptTime   = 25 * time.Minute
	lease         = 30 * time.Minute
	maxDeliveries = 20 // at once
)

// Queue sends what accounts have in their outgoing tables. In memory it only
// keeps when to look into which account.
type Queue struct {
	Store  *store.Store
	Log    *slog.Logger
	Sender *Sender

	mu   sync.Mutex
	next map[int64]time.Time // by account
	wake chan struct{}
}

func NewQueue(st *store.Store, log *slog.Logger, sender *Sender) *Queue {
	return &Queue{Store: st, Log: log, Sender: sender, next: map[int64]time.Time{}, wake: make(chan struct{}, 1)}
}

// Wake says that an account has new mail to send.
func (q *Queue) Wake(account int64) { q.schedule(account, time.Now()) }

func (q *Queue) schedule(account int64, at time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if old, ok := q.next[account]; ok && old.Before(at) {
		return
	}
	q.next[account] = at
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// Run delivers until ctx ends. Deliveries that are under way then get until
// drained ends.
func (q *Queue) Run(ctx, drained context.Context) error {
	ids, err := q.Store.AccountIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		q.reschedule(ctx, id)
	}
	var running sync.WaitGroup
	defer running.Wait()
	slots := make(chan struct{}, maxDeliveries)
	for {
		due, wait := q.due(time.Now())
		for _, id := range due {
			q.start(drained, id, slots, &running)
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-q.wake:
		case <-ctx.Done():
			timer.Stop()
			return nil
		}
		timer.Stop()
	}
}

// due takes the accounts to look into now, and returns how long to wait for
// the next one.
func (q *Queue) due(now time.Time) (ids []int64, wait time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	wait = time.Hour
	for id, at := range q.next {
		if at.After(now) {
			wait = min(wait, at.Sub(now))
			continue
		}
		ids = append(ids, id)
		delete(q.next, id)
	}
	return ids, wait
}

// reschedule reads from the database when an account is due next.
func (q *Queue) reschedule(ctx context.Context, id int64) {
	account, release, err := q.Store.Account(ctx, id)
	if err != nil {
		q.Log.Error("open account for its queue", "account", id, "err", err)
		return
	}
	defer release()
	at, ok, err := account.NextDelivery(ctx)
	if err != nil {
		q.Log.Error("read queue", "account", id, "err", err)
		at, ok = time.Now().Add(time.Minute), true
	}
	if ok {
		q.schedule(id, at)
	}
}

func (q *Queue) start(ctx context.Context, id int64, slots chan struct{}, running *sync.WaitGroup) {
	account, release, err := q.Store.Account(ctx, id)
	if err != nil {
		q.Log.Error("open account for its queue", "account", id, "err", err)
		q.schedule(id, time.Now().Add(time.Minute))
		return
	}
	defer release()
	now := time.Now()
	list, err := account.ClaimDeliveries(ctx, now, lease)
	if err != nil {
		q.Log.Error("claim deliveries", "account", id, "err", err)
		q.schedule(id, now.Add(time.Minute))
		return
	}
	defer q.reschedule(ctx, id)
	for _, d := range list {
		running.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			// Counted from the claim, because waiting for a slot uses up the lease too.
			attempt, cancel := context.WithDeadline(ctx, now.Add(attemptTime))
			defer cancel()
			q.deliver(attempt, id, d)
			// A retry can be due before the lease ends.
			q.reschedule(context.WithoutCancel(ctx), id)
		})
	}
}

func (q *Queue) deliver(ctx context.Context, id int64, d store.Delivery) {
	log := q.Log.With("account", id, "id", d.ID, "from", d.Sender, "domain", d.Domain, "attempt", d.Attempts)
	account, release, err := q.Store.Account(context.WithoutCancel(ctx), id)
	if err != nil {
		log.Error("open account for delivery", "err", err)
		return // the lease ends, then it is tried again
	}
	defer release()
	// Whatever happens to the attempt, its result must be saved.
	saving := context.WithoutCancel(ctx)

	var done, later []int64
	var failed []failure
	reason := ""
	started := time.Now()
	via, results := q.attempt(ctx, account, d)
	log = log.With("host", via.host, "remote", via.remote, "tls", via.tls, "mta_sts", via.sts,
		"duration_ms", time.Since(started).Milliseconds(), "age_s", int64(time.Since(d.CreatedAt).Seconds()))
	retryAt := time.Now().Add(backoff(d.Attempts))
	for i, r := range d.Recipients {
		err := results[i]
		switch {
		case err == nil:
			log.Info("message sent", "to", r.Address, "reply", via.reply)
			done = append(done, r.ID)
		case permanent(err) || time.Since(d.CreatedAt) > giveUpAfter:
			log.Info("message bounced", "to", r.Address, "err", err)
			done = append(done, r.ID)
			failed = append(failed, failure{r.Address, err})
		default:
			log.Info("message delayed", "to", r.Address, "retry_at", retryAt, "err", err)
			later = append(later, r.ID)
			reason = oneLine(err.Error())
		}
	}
	if len(failed) > 0 {
		if err := q.bounce(saving, account, d, failed); err != nil {
			log.Error("write bounce", "err", err)
			return // tried again after the lease, rather than lost in silence
		}
	}
	if len(done) > 0 {
		if err := account.FinishDelivery(saving, d, done); err != nil {
			log.Error("finish delivery", "err", err)
		}
	}
	if len(later) > 0 {
		if err := account.RetryDelivery(saving, later, retryAt, reason); err != nil {
			log.Error("put off delivery", "err", err)
		}
	}
}

// backoff is 5 minutes after the first attempt and doubles up to 8 hours.
func backoff(attempts int) time.Duration {
	return min(5*time.Minute<<min(attempts-1, 10), 8*time.Hour)
}

// route tells how a message travelled, for the log.
type route struct {
	host   string // of the last server that was tried
	remote string // its address
	tls    string // the version, or none
	sts    string // the mode of the domain's MTA-STS policy
	reply  string // to the message
}

// attempt returns one result for each recipient.
func (q *Queue) attempt(ctx context.Context, account *store.Account, d store.Delivery) (route, []error) {
	f, err := account.OpenBlob(d.Blob)
	if err != nil {
		return route{}, same(d, err)
	}
	defer func() { _ = f.Close() }()
	local, err := q.Store.Serves(ctx, d.Domain)
	if err != nil {
		return route{}, same(d, err)
	}
	if local {
		return route{host: "local"}, q.deliverHere(ctx, d, f)
	}
	return q.Sender.send(ctx, d, f)
}

func same(d store.Delivery, err error) []error {
	list := make([]error, len(d.Recipients))
	for i := range list {
		list[i] = err
	}
	return list
}

// permanentError says that trying again would not help.
type permanentError struct{ error }

func (e permanentError) Unwrap() error { return e.error }

func permanent(err error) bool {
	var p permanentError
	if errors.As(err, &p) {
		return true
	}
	var reply *smtp.SMTPError
	var greeting *textproto.Error
	return errors.As(err, &reply) && reply.Code >= 500 || errors.As(err, &greeting) && greeting.Code >= 500
}
