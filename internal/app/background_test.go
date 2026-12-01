package app

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

type progressEmailSender struct {
	EmailContactMethodType
	sent chan ContactMethodSend
}

func (s *progressEmailSender) Send(_ context.Context, m ContactMethodSend) DeliveryResult {
	select {
	case s.sent <- m:
	default:
	}
	return DeliveryResult{State: "accepted", IDFromSendingService: "fixture-acceptance"}
}

func TestFullQueueDrainsWhenMuteExpiryCannotEnqueue(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	advance := deliveryTestClock(a)
	s := memberFixture(t, a, "queue-drain@example.test")
	c := savedEmail(t, a, s.Principal, true)
	ctx := context.Background()
	if _, err := a.SetTeamMute(ctx, s.Principal, a.Now().Add(time.Minute), 0); err != nil {
		t.Fatal(err)
	}
	// The mute notice occupies one slot. Fill the rest of the ordinary part of
	// the pending limit (the remainder is reserved for SOS) with the durable
	// backlog a sending service outage can leave; suppressed/finished work is excluded.
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		// The outage left the mute notice retrying too, so the expiry notice
		// cannot join it as a combined message.
		if _, err := tx.ExecContext(ctx, `UPDATE deliveries SET state='uncertain',attempts=1 WHERE state='queued'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<?) INSERT INTO deliveries(id,notification_key,contact_method_id,contact_method_revision,member_id,contact_method_type,sent_to,purpose,severity,subject,message,state,attempts,created_at,next_attempt) SELECT 'drain-'||x,'drain-'||x,?,?,?,'email',?,'subscribed_alert','warn','Outage backlog','Work remains actionable','uncertain',1,?,? FROM n`, maxPendingDeliveries-sosReservedPendingDeliveries-1, c.ID, c.Revision, c.MemberID, c.SentTo, a.Now().Unix(), a.Now().Unix())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	advance(2 * time.Minute)
	sender := &progressEmailSender{sent: make(chan ContactMethodSend, 1)}
	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	reported := make(chan error, 2)
	a.WebURL = "https://mmhotline.example.com"
	a.ContactMethodTypes = map[string]ContactMethodType{"email": sender}
	go func() {
		defer close(done)
		a.RunBackground(workerCtx, func(err error) {
			select {
			case reported <- err:
			default:
			}
		})
	}()
	defer func() { cancel(); <-done }()
	// The wait is far above the 0.1 seconds of an ordinary run: with the race
	// detector, SQLite over the 9,000 queued deliveries takes seconds for one
	// round, and the first round is the one that sends.
	// Mute expiry commits without failing when the ordinary queue is full (its
	// resolved-warn notice is best-effort), and the backlog still drains.
	select {
	case <-sender.sent:
	case err := <-reported:
		t.Fatalf("unexpected background error: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("full pending queue did not drain when mute expiry could not enqueue its notice")
	}
	cancel()
	<-done
	select {
	case err := <-reported:
		t.Fatalf("unexpected background error: %v", err)
	default:
	}
	// Mute expiry committed despite the full ordinary queue.
	var muteExpired bool
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		mute, err := ReadTeamMute(ctx, tx, a.Now())
		muteExpired = mute.Expired
		return err
	}); err != nil || !muteExpired {
		t.Fatalf("mute expiry did not commit at full ordinary queue: expired=%v err=%v", muteExpired, err)
	}
	if err := a.ReconcileIncidents(ctx); err != nil {
		t.Fatalf("reconciliation did not stay clean: %v", err)
	}
}

// The real loop: a team with nothing due costs nothing, and an alert that
// arrives is sent in the next round.
func TestBackgroundSchedulerSendsAnAlertThatArrivesWhileItsTeamIsIdle(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	deliveryTestClock(a)
	s := memberFixture(t, a, "idle@example.test")
	savedEmail(t, a, s.Principal, true)
	source, err := createAlertSource(context.Background(), a, s.Principal, "Backup")
	if err != nil {
		t.Fatal(err)
	}
	sender := &progressEmailSender{sent: make(chan ContactMethodSend, 1)}
	a.WebURL = "https://mmhotline.example.com"
	a.ContactMethodTypes = map[string]ContactMethodType{"email": sender}
	workerCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.RunBackground(workerCtx, func(err error) { t.Errorf("background work: %v", err) })
	}()
	defer func() { cancel(); <-done }()
	// Long enough for the first visits and for the team to become idle.
	time.Sleep(2500 * time.Millisecond)
	select {
	case m := <-sender.sent:
		t.Fatalf("sent %q with no alert", m.Subject)
	default:
	}
	alertReceipt(t, intakeHTTP(a, s.Principal, source, `{"sender_alert_id":"disk","severity":"warn","title":"Disk pressure","message":""}`, a.Now()))
	select {
	case <-sender.sent:
	case <-time.After(5 * time.Second):
		t.Fatal("the alert was not sent")
	}
}

// hangingEmailSender waits in Send, as a mail server that answers after 30
// seconds does, until released or MMHotline stops.
type hangingEmailSender struct {
	EmailContactMethodType
	sending chan struct{}
	release chan struct{}
}

func (s *hangingEmailSender) Send(ctx context.Context, _ ContactMethodSend) DeliveryResult {
	select {
	case s.sending <- struct{}{}:
	default:
	}
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return DeliveryResult{State: "accepted", IDFromSendingService: "fixture-acceptance"}
}

// The lock-out file has its own watch: while a visit waits for a slow mail
// server, a lock-out still takes effect within a second or so, and the
// watch ends with the background loop.
func TestALockOutIsSeenWhileAVisitWaitsForAMailServer(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	deliveryTestClock(a)
	lockOut := lockOutFileForTest(t, a)
	s := memberFixture(t, a, "slow-mail@example.test")
	savedEmail(t, a, s.Principal, true)
	source, err := createAlertSource(context.Background(), a, s.Principal, "Backup")
	if err != nil {
		t.Fatal(err)
	}
	sender := &hangingEmailSender{sending: make(chan struct{}, 1), release: make(chan struct{})}
	a.WebURL = "https://mmhotline.example.com"
	a.ContactMethodTypes = map[string]ContactMethodType{"email": sender}
	workerCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.RunBackground(workerCtx, func(err error) { t.Errorf("background work: %v", err) })
	}()
	defer func() { cancel(); <-done }()
	alertReceipt(t, intakeHTTP(a, s.Principal, source, `{"sender_alert_id":"disk","severity":"warn","title":"Disk pressure","message":""}`, a.Now()))
	select {
	case <-sender.sending:
	case <-time.After(10 * time.Second):
		t.Fatal("the alert's email was not sent")
	}
	lockEveryoneOut(t, lockOut)
	for deadline := time.Now().Add(3 * time.Second); !a.lockOut.lockedOutAtTheLastLook(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the lock-out waited for the visit's send")
		}
	}
	select {
	case <-sender.release:
		t.Fatal("the send ended early")
	default:
	}
	close(sender.release)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the background loop, with its lock-out watch, did not end with its context")
	}
}
