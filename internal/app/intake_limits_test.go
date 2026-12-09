package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"mmhotline/internal/fakesendingservices"
)

func TestSOSIsNeverLimitedByRate(t *testing.T) {
	t.Parallel()
	a, p, s := alertFixture(t)
	now := a.Now()
	for n := range SourceAlertsPerMinute {
		alertReceipt(t, intakeHTTP(a, p, s, fmt.Sprintf(`{"sender_alert_id":"w%d","severity":"warn","title":"Busy","message":""}`, n), now))
	}
	if w := intakeHTTP(a, p, s, `{"sender_alert_id":"one-too-many","severity":"warn","title":"Busy","message":""}`, now); w.Code != 429 {
		t.Fatalf("121st Warning in a minute: %d", w.Code)
	}
	alertReceipt(t, intakeHTTP(a, p, s, `{"sender_alert_id":"sos","sender_incident_key":"disk","severity":"sos","title":"Disk full","message":""}`, now))
	alertReceipt(t, intakeHTTP(a, p, s, `{"sender_alert_id":"sos-ok","sender_incident_key":"disk","severity":"resolved-sos","title":"Disk ok","message":""}`, now))
	total, reasons, err := a.RejectedRequests(context.Background(), p, s.Source.ID)
	if err != nil || total != 1 || len(reasons) != 1 || reasons[0].Reason != rejectedTooManyAlerts {
		t.Fatalf("rejected requests: %d %+v %v", total, reasons, err)
	}
}

func TestTeamHourlyWarningAndInfoLimit(t *testing.T) {
	t.Parallel()
	a, p, s := alertFixture(t)
	ctx := context.Background()
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO team_alert_rate(id,hour_bucket,warning_and_info_alerts) VALUES(1,?,?)`, a.Now().Unix()/3600, installationMaximumNewWarningAndInfoAlertsPerHour-1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	alertReceipt(t, intakeHTTP(a, p, s, `{"sender_alert_id":"last","severity":"info","title":"Last one","message":""}`, a.Now()))
	for _, severity := range []string{"info", "warn", "resolved-warn"} {
		if w := intakeHTTP(a, p, s, `{"sender_alert_id":"over-`+severity+`","severity":"`+severity+`","title":"Over","message":""}`, a.Now()); w.Code != 429 || w.Header().Get("Retry-After") == "" {
			t.Fatalf("%s over the team limit: %d", severity, w.Code)
		}
	}
	alertReceipt(t, intakeHTTP(a, p, s, `{"sender_alert_id":"sos","severity":"sos","title":"Still wakes people","message":""}`, a.Now()))
	notices := scalarTeam(t, a, `SELECT count(*) FROM alerts WHERE source_id='system' AND title=?`, "Alert source “Backup” is sending too many alerts: MMHotline refuses some of them")
	if notices != 1 {
		t.Fatalf("administrators told %d times within an hour", notices)
	}
	later := a.Now().Add(time.Hour)
	a.Now = func() time.Time { return later }
	alertReceipt(t, intakeHTTP(a, p, s, `{"sender_alert_id":"next-hour","severity":"warn","title":"New hour","message":""}`, later))
}

func TestRejectedRequestReasonsAreCountedInMemory(t *testing.T) {
	t.Parallel()
	a, p, s := alertFixture(t)
	body := `{"sender_alert_id":"x","severity":"warn","title":"Hello","message":""}`
	wrong := s
	wrong.Secret = strings.Repeat("ab", 32)
	if w := intakeHTTP(a, p, wrong, body, a.Now()); w.Code != 401 {
		t.Fatalf("wrong signature: %d", w.Code)
	}
	if w := intakeHTTP(a, p, s, body, a.Now().Add(-6*time.Minute)); w.Code != 401 {
		t.Fatalf("old timestamp: %d", w.Code)
	}
	if w := intakeHTTP(a, p, s, `{"severity":"warn","title":"","message":""}`, a.Now()); w.Code != 400 {
		t.Fatalf("invalid alert: %d", w.Code)
	}
	unknown := s
	unknown.Source.ID = NewID()
	if w := intakeHTTP(a, p, unknown, body, a.Now()); w.Code != 401 {
		t.Fatalf("unknown source: %d", w.Code)
	}
	total, reasons, err := a.RejectedRequests(context.Background(), p, s.Source.ID)
	if err != nil || total != 3 || len(reasons) != 3 {
		t.Fatalf("reasons: %d %+v %v", total, reasons, err)
	}
	for _, want := range []string{rejectedWrongSignature, rejectedClockOff, rejectedInvalidAlert} {
		found := false
		for _, r := range reasons {
			found = found || (r.Reason == want && r.Count == 1)
		}
		if !found {
			t.Fatalf("missing %q in %+v", want, reasons)
		}
	}
	if total, _, _ = a.RejectedRequests(context.Background(), p, unknown.Source.ID); total != 0 {
		t.Fatal("an unknown alert source was counted")
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM alerts`); n != 0 {
		t.Fatalf("rejected requests wrote %d alerts", n)
	}
	a.Now = func() time.Time { return time.Date(2026, 9, 30, 12, 30, 0, 0, time.UTC) }
	if total, _, _ = a.RejectedRequests(context.Background(), p, s.Source.ID); total != 0 {
		t.Fatal("counts older than 24 hours were kept")
	}
}

func TestRefusedSignedSOSOpensOneMmhotlineSOS(t *testing.T) {
	t.Parallel()
	a, p, s := alertFixture(t)
	sos := `{"sender_alert_id":"late","sender_incident_key":"disk","severity":"sos","title":"Disk full","message":""}`
	for range 2 {
		if w := intakeHTTP(a, p, s, sos, a.Now().Add(-10*time.Minute)); w.Code != 401 {
			t.Fatalf("clock off: %d", w.Code)
		}
	}
	title := "MMHotline is refusing SOS alerts from “Backup”: the sender's clock is more than 5 minutes off"
	if n := scalarTeam(t, a, `SELECT count(*) FROM incidents i JOIN alerts e ON e.id=i.opening_alert_id WHERE e.title=? AND i.status='open'`, title); n != 1 {
		t.Fatalf("MMHotline SOS incidents: %d", n)
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM alerts WHERE title=?`, title); n != 2 {
		t.Fatalf("the second refusal did not join: %d alerts", n)
	}
	invalid := `{"sender_alert_id":"bad","severity":"sos","title":"` + strings.Repeat("x", 300) + `","message":""}`
	if w := intakeHTTP(a, p, s, invalid, a.Now()); w.Code != 400 {
		t.Fatalf("invalid SOS: %d", w.Code)
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM alerts WHERE title LIKE 'MMHotline is refusing SOS alerts from “Backup”: the alert is not valid%'`); n != 1 {
		t.Fatalf("invalid SOS did not open an MMHotline SOS: %d", n)
	}
	wrong := s
	wrong.Secret = strings.Repeat("cd", 32)
	before := scalarTeam(t, a, `SELECT count(*) FROM alerts`)
	if w := intakeHTTP(a, p, wrong, sos, a.Now()); w.Code != 401 {
		t.Fatalf("wrong signature: %d", w.Code)
	}
	if after := scalarTeam(t, a, `SELECT count(*) FROM alerts`); after != before {
		t.Fatal("a request with a wrong signature opened something")
	}
}

// A request captured on the private network and sent again after the
// 5-minute signature window is refused like any old signature. It repeats an
// SOS MMHotline already received, so it opens no SOS of MMHotline's own:
// otherwise each resend after the incident is resolved would wake the person
// on call again.
func TestAResentSOSThatWasReceivedOpensNoMmhotlineSOS(t *testing.T) {
	t.Parallel()
	a, p, s := alertFixture(t)
	for _, sos := range []string{
		`{"sender_alert_id":"captured","sender_incident_key":"disk","severity":"sos","title":"Disk full","message":""}`,
		// Without a sender_alert_id, the signature is the replay key.
		`{"sender_incident_key":"cpu","severity":"sos","title":"CPU","message":""}`,
	} {
		signedAt := a.Now()
		alertReceipt(t, intakeHTTP(a, p, s, sos, signedAt))
		start := a.Now()
		for _, later := range []time.Duration{10 * time.Minute, 48 * time.Hour} {
			a.Now = func() time.Time { return start.Add(later) }
			if w := intakeHTTP(a, p, s, sos, signedAt); w.Code != 401 {
				t.Fatalf("a resent SOS %s later: %d %s", later, w.Code, w.Body.String())
			}
		}
		a.Now = func() time.Time { return start }
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM alerts WHERE title LIKE 'MMHotline is refusing SOS alerts%'`); n != 0 {
		t.Fatalf("a resent SOS opened %d SOS alerts of MMHotline's own", n)
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM alerts WHERE source_id=?`, s.Source.ID); n != 2 {
		t.Fatalf("alerts from the alert source: %d", n)
	}
}

func TestMmhotlineSOSOpensAtTheUnresolvedIncidentLimit(t *testing.T) {
	t.Parallel()
	a, p, s := alertFixture(t)
	ctx := context.Background()
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		for n := range maxUnresolvedIncidents {
			if _, err := admitAlert(ctx, tx, s.Source.ID, "test", fmt.Sprintf("fill-%d", n), "", GenericAlert{Severity: "sos", SenderIncidentKey: fmt.Sprintf("k%d", n), Title: "Filler", Message: ""}, nil, a.Now()); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if w := intakeHTTP(a, p, s, `{"sender_alert_id":"one-more","sender_incident_key":"new","severity":"sos","title":"One more","message":""}`, a.Now()); w.Code != 429 {
		t.Fatalf("SOS over the incident limit: %d", w.Code)
	}
	title := fmt.Sprintf("MMHotline is refusing SOS alerts from “Backup”: this installation already has %d unresolved SOS incidents", maxUnresolvedIncidents)
	if n := scalarTeam(t, a, `SELECT count(*) FROM incidents i JOIN alerts e ON e.id=i.opening_alert_id WHERE e.title=?`, title); n != 1 {
		t.Fatalf("MMHotline SOS did not open at the limit: %d", n)
	}
}

func TestSOSReserveInThePendingDeliveryLimit(t *testing.T) {
	t.Parallel()
	a := foundationApp(t)
	deliveryTestClock(a)
	s := memberFixture(t, a, "reserve@example.test")
	c := savedEmail(t, a, s.Principal, true)
	ctx := context.Background()
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		var pending int
		if err := tx.QueryRow(`SELECT count(*) FROM deliveries WHERE state IN ('queued','sending') OR (state IN ('failed','uncertain') AND next_attempt>0)`).Scan(&pending); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<?) INSERT INTO deliveries(id,notification_key,contact_method_id,contact_method_revision,member_id,contact_method_type,sent_to,purpose,severity,subject,message,state,attempts,created_at,next_attempt) SELECT 'fill-'||x,'fill-'||x,?,?,?,'email',?,'subscribed_alert','warn','Backlog','Backlog','uncertain',1,?,? FROM n`, maxPendingDeliveries-sosReservedPendingDeliveries-pending, c.ID, c.Revision, c.MemberID, c.SentTo, a.Now().Unix(), a.Now().Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		return QueueNotification(ctx, tx, Notification{Key: "ordinary", Severity: "warn", Title: "Ordinary", Purpose: "subscribed_alert", At: a.Now()})
	})
	if !errors.Is(err, errPendingDeliveryFull) {
		t.Fatalf("ordinary delivery past its part of the limit: %v", err)
	}
	if _, err = a.ManualSOS(ctx, s.Principal, "Database down", ""); err != nil {
		t.Fatalf("SOS blocked by ordinary deliveries: %v", err)
	}
}

// fillPendingDeliveries adds n pending deliveries to c directly. A non-empty
// sourceID makes them SOS deliveries about one alert from that alert source.
func fillPendingDeliveries(t *testing.T, a *App, c ContactMethod, n int64, sourceID string) {
	t.Helper()
	ctx := context.Background()
	severity, alertID := "warn", ""
	if sourceID != "" {
		severity, alertID = "sos", "fill-alert-"+sourceID
	}
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		if sourceID != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO alerts(id,source_id,sender_alert_id,actor,replay_key,incident_id,sender_incident_key,severity,title,message,notes,received_at) VALUES(?,?,'','test',?,'','','sos','Backlog','','',?)`, alertID, sourceID, alertID, a.Now().Unix()); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<?) INSERT INTO deliveries(id,notification_key,alert_id,contact_method_id,contact_method_revision,member_id,contact_method_type,sent_to,purpose,severity,subject,message,state,created_at,next_attempt) SELECT 'fill-'||?||x,'fill-'||?||x,?,?,?,?,'email',?,'subscribed_alert',?,'Backlog','Backlog','queued',?,? FROM n`, n, sourceID, sourceID, alertID, c.ID, c.Revision, c.MemberID, c.SentTo, severity, a.Now().Unix(), a.Now().Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func pendingDeliveryCount(t *testing.T, a *App) int64 {
	t.Helper()
	return scalarTeam(t, a, `SELECT count(*) FROM deliveries WHERE state='sending' OR `+pendingDelivery)
}

func TestOneAlertSourceCannotUseTheWholeSOSReserve(t *testing.T) {
	t.Parallel()
	a, p, flood := alertFixture(t)
	deliveryTestClock(a)
	c := savedEmail(t, a, p, true)
	other, err := createAlertSource(context.Background(), a, p, "Database")
	if err != nil {
		t.Fatal(err)
	}
	// Room for 999 more deliveries: less than the SOS reserve, and less than
	// the unresolved-incident limit, so only a share per alert source can
	// keep room for the other alert source.
	fillPendingDeliveries(t, a, c, maxPendingDeliveries-999-pendingDeliveryCount(t, a), "")
	refused := false
	for n := range 999 {
		w := intakeHTTP(a, p, flood, fmt.Sprintf(`{"sender_alert_id":"f%d","sender_incident_key":"f%d","severity":"sos","title":"Flood","message":""}`, n, n), a.Now())
		if w.Code == 429 {
			refused = true
			break
		}
		if w.Code != 200 {
			t.Fatalf("flood SOS %d: %d %s", n, w.Code, w.Body.String())
		}
	}
	if !refused {
		t.Error("one alert source's SOS alerts used the whole SOS reserve")
	}
	if w := intakeHTTP(a, p, other, `{"sender_alert_id":"b","sender_incident_key":"b","severity":"sos","title":"Database down","message":""}`, a.Now()); w.Code != 200 {
		t.Fatalf("another alert source's SOS after the flood: %d %s", w.Code, w.Body.String())
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM deliveries d JOIN alerts e ON e.id=d.alert_id WHERE e.title='Database down' AND d.state='queued'`); n != 1 {
		t.Fatalf("the other alert source's SOS deliveries: %d", n)
	}
}

func TestAlertSourceOverItsSOSShareIsRefusedVisibly(t *testing.T) {
	t.Parallel()
	a, p, s := alertFixture(t)
	deliveryTestClock(a)
	c := savedEmail(t, a, p, true)
	fillPendingDeliveries(t, a, c, maxPendingSOSDeliveriesPerAlertSource, s.Source.ID)
	if w := intakeHTTP(a, p, s, `{"sender_alert_id":"one-more","sender_incident_key":"new","severity":"sos","title":"One more","message":""}`, a.Now()); w.Code != 429 {
		t.Fatalf("SOS over the alert source's share: %d %s", w.Code, w.Body.String())
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM alerts WHERE title='One more'`); n != 0 {
		t.Fatalf("the refused SOS was saved: %d", n)
	}
	title := fmt.Sprintf("MMHotline is refusing SOS alerts from “Backup”: this alert source already has %d SOS notifications waiting to be sent", maxPendingSOSDeliveriesPerAlertSource)
	if n := scalarTeam(t, a, `SELECT count(*) FROM incidents i JOIN alerts e ON e.id=i.opening_alert_id WHERE e.title=? AND i.status='open'`, title); n != 1 {
		t.Fatalf("MMHotline SOS about the refusal: %d", n)
	}
}

func TestMmhotlineRefusingSOSPersistsWhenTheQueueIsFull(t *testing.T) {
	t.Parallel()
	a, p, s := alertFixture(t)
	deliveryTestClock(a)
	c := savedEmail(t, a, p, true)
	fillPendingDeliveries(t, a, c, maxPendingDeliveries-pendingDeliveryCount(t, a), "")
	if w := intakeHTTP(a, p, s, `{"sender_alert_id":"full","sender_incident_key":"full","severity":"sos","title":"Queue full","message":""}`, a.Now()); w.Code != 429 {
		t.Fatalf("SOS with the queue full: %d", w.Code)
	}
	title := "MMHotline is refusing SOS alerts from “Backup”: too many notifications are waiting to be sent for this installation"
	if n := scalarTeam(t, a, `SELECT count(*) FROM incidents i JOIN alerts e ON e.id=i.opening_alert_id WHERE e.title=? AND i.status='open'`, title); n != 1 {
		t.Fatalf("MMHotline SOS about the refusal with the queue full: %d", n)
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM deliveries d JOIN alerts e ON e.id=d.alert_id WHERE e.title=? AND d.state='queued'`, title); n != 1 {
		t.Fatalf("deliveries of MMHotline's SOS with the queue full: %d", n)
	}
}

func TestMmhotlineRefusingSOSAddsNoMessageWhileOneWaits(t *testing.T) {
	t.Parallel()
	a, p, s := alertFixture(t)
	deliveryTestClock(a)
	savedEmail(t, a, p, true)
	ctx := context.Background()
	invalid := func(n int) {
		t.Helper()
		body := fmt.Sprintf(`{"sender_alert_id":"bad%d","severity":"sos","title":"%s","message":""}`, n, strings.Repeat("x", 300))
		if w := intakeHTTP(a, p, s, body, a.Now()); w.Code != 400 {
			t.Fatalf("invalid SOS: %d", w.Code)
		}
	}
	invalid(0)
	var id string
	var revision int64
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow(`SELECT id,revision FROM incidents WHERE source_id='system'`).Scan(&id, &revision)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ClaimIncident(ctx, p, id, revision, ""); err != nil {
		t.Fatal(err)
	}
	// MMHotline's own SOS is exempt from the pending-delivery limits, so
	// a sender refused again and again must not queue a message each time.
	for n := 1; n <= 3; n++ {
		invalid(n)
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM alerts WHERE incident_id=?`, id); n != 4 {
		t.Fatalf("refusals recorded in the incident: %d", n)
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM deliveries WHERE incident_id=? AND notification_key LIKE 'related_alert_sent_to_claimer:%' AND `+pendingDelivery, id); n != 1 {
		t.Fatalf("waiting messages to the person who claimed the refusal incident: %d", n)
	}
}

func TestAnotherAlertSourcesSOSGoesBeforeAFloodsBacklog(t *testing.T) {
	t.Parallel()
	a, p, flood := alertFixture(t)
	advance := deliveryTestClock(a)
	savedEmail(t, a, p, true)
	ctx := context.Background()
	other, err := createAlertSource(ctx, a, p, "Database")
	if err != nil {
		t.Fatal(err)
	}
	admit := func(sourceID, key, title string) {
		t.Helper()
		advance(time.Second)
		if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
			_, err := admitAlert(ctx, tx, sourceID, "source:"+sourceID, "sender:"+key, "", GenericAlert{Severity: "sos", SenderIncidentKey: key, Title: title}, nil, a.Now())
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	for n := range 50 {
		admit(flood.Source.ID, fmt.Sprintf("a%d", n), "Flood")
	}
	admit(other.Source.ID, "b", "Database down")
	sender := &recordingEmailSender{}
	for {
		work, err := dispatchWith(a, "https://mmhotline.example.com", sender)
		if err != nil {
			t.Fatal(err)
		}
		if !work {
			break
		}
	}
	messages := sender.messages()
	position := -1
	for n, m := range messages {
		if m.Title == "Database down" {
			position = n
		}
	}
	// Before most of the flood's backlog: the flood must not push the
	// other alert source's SOS behind its own.
	if position < 0 || position >= 25 {
		t.Fatalf("the other alert source's SOS was message %d of %d", position+1, len(messages))
	}
}

func TestAlertSourceLimitPerTeam(t *testing.T) {
	t.Parallel()
	a, p, _ := alertFixture(t)
	for n := 1; n < maxAlertSources; n++ {
		if _, err := createAlertSource(context.Background(), a, p, fmt.Sprintf("Source %d", n)); err != nil {
			t.Fatal(n, err)
		}
	}
	if _, err := createAlertSource(context.Background(), a, p, "One too many"); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("101st alert source: %v", err)
	}
}

// The alert source's SOS share stops a flood of SOS alerts, not one SOS
// with more subscriptions than the share: its own deliveries do not count
// toward its share, so it is accepted and reaches every subscription.
// Before, it was refused whole, on every retry.
func TestAnSOSWithMoreSubscriptionsThanTheAlertSourcesShareIsAccepted(t *testing.T) {
	t.Parallel()
	a, p, s := alertFixture(t)
	deliveryTestClock(a)
	member, err := a.CurrentMember(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	const emails = maxPendingSOSDeliveriesPerAlertSource + 50
	for range emails {
		id := NewID()
		if _, err := a.Store.db.Exec(`INSERT INTO contact_methods(id,member_id,contact_method_type,settings_json,sent_to,revision,send_while_unavailable_or_muted,deleted) VALUES(?,?,'email','{}','responder@example.test',1,1,0)`, id, member.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.db.Exec(`INSERT INTO contact_method_subscriptions(contact_method_id,severity) VALUES(?,'sos')`, id); err != nil {
			t.Fatal(err)
		}
	}
	if w := intakeHTTP(a, p, s, `{"sender_alert_id":"big-team","sender_incident_key":"db02","severity":"sos","title":"db02 stopped answering","message":""}`, a.Now()); w.Code != 200 {
		t.Fatalf("one SOS to %d subscriptions: %d %s", emails, w.Code, w.Body.String())
	}
	if n := scalarTeam(t, a, `SELECT count(DISTINCT d.contact_method_id) FROM deliveries d JOIN alerts e ON e.id=d.alert_id WHERE e.title='db02 stopped answering' AND d.contact_method_type='email' AND d.purpose='subscribed_alert'`); n != emails {
		t.Fatalf("the SOS's email went to %d contact methods; want %d", n, emails)
	}
	// A second SOS from the same alert source now meets the share, which the
	// first one's waiting deliveries fill: the flood is still refused.
	if w := intakeHTTP(a, p, s, `{"sender_alert_id":"flood","sender_incident_key":"db03","severity":"sos","title":"db03 stopped answering","message":""}`, a.Now()); w.Code != 429 {
		t.Fatalf("a second SOS over the share: %d %s", w.Code, w.Body.String())
	}
}

// An alert source just under its share cannot add a large SOS on top: the
// share counts the new SOS's own deliveries when other alerts' deliveries
// of the alert source still wait, so one alert source cannot take the SOS
// reserve other alert sources need.
func TestAnSOSCannotTakeAnAlertSourcePastItsShareOnTopOfEarlierOnes(t *testing.T) {
	t.Parallel()
	a, p, s := alertFixture(t)
	deliveryTestClock(a)
	member, err := a.CurrentMember(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	c := savedEmail(t, a, p, true)
	fillPendingDeliveries(t, a, c, maxPendingSOSDeliveriesPerAlertSource-50, s.Source.ID)
	for range 100 {
		id := NewID()
		if _, err := a.Store.db.Exec(`INSERT INTO contact_methods(id,member_id,contact_method_type,settings_json,sent_to,revision,send_while_unavailable_or_muted,deleted) VALUES(?,?,'email','{}','responder@example.test',1,1,0)`, id, member.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.db.Exec(`INSERT INTO contact_method_subscriptions(contact_method_id,severity) VALUES(?,'sos')`, id); err != nil {
			t.Fatal(err)
		}
	}
	if w := intakeHTTP(a, p, s, `{"sender_alert_id":"on-top","sender_incident_key":"db04","severity":"sos","title":"db04 stopped answering","message":""}`, a.Now()); w.Code != 429 {
		t.Fatalf("an SOS that would take the alert source past its share: %d %s", w.Code, w.Body.String())
	}
}

// When the ordinary part of the delivery queue (9,000 pending deliveries) is
// full, SOS escalation, manual escalation, Pushover claim acknowledgement,
// incident resolution, coverage handoff and expiry, unmuting, and check-in SOS
// all still commit instead of rolling back on secondary non-SOS notices.
func TestFullOrdinaryDeliveryQueueDoesNotBlockSOSOperations(t *testing.T) {
	t.Parallel()
	r := newPushoverRig(t)
	ctx := context.Background()
	a, p := r.a, r.principal
	owner, err := a.CurrentMember(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	secondPrincipal, second := addMember(t, a, "Backup", RoleMember)
	pushoverContact := r.add(t, fakesendingservices.PushoverUserKey)
	if _, err := a.SaveContactMethod(ctx, secondPrincipal, ContactMethodInput{ContactMethodType: "pushover_notification", Fields: map[string]string{"pushover_user_key": fakesendingservices.PushoverOtherUserKey}, Subscriptions: []string{"sos", "warn", "info"}}); err != nil {
		t.Fatal(err)
	}
	r.dispatch(t)

	// Schedule hands off between owner and second on weekday boundary so
	// ReconcileIncidents observes a coverage handoff too. Assignments are
	// indexed Sunday=0..Saturday=6.
	assignments := []string{owner.ID, owner.ID, owner.ID, owner.ID, owner.ID, owner.ID, owner.ID}
	tomorrow := (int(a.Now().Weekday()) + 1) % 7
	assignments[tomorrow] = second.ID
	if _, err := a.SaveSchedule(ctx, p, ScheduleConfig{Kind: "day_of_week", TimeZone: "UTC", Assignments: assignments, BackupKind: "everyone_available"}, 1); err != nil {
		t.Fatal(err)
	}
	// Establish the coverage_handoff baseline at the new schedule revision so
	// advancing into tomorrow triggers a real schedule_handoff at 9,000.
	if err := a.ReconcileIncidents(ctx); err != nil {
		t.Fatal(err)
	}

	// Two alert sources for check-in monitoring: sosSource checks in first,
	// warnSource checks in 3m later, so after 2m30s more sosSource hits SOS
	// while warnSource hits Warning in the same WatchAlertSourceCheckIns call.
	warnSource, err := createAlertSource(ctx, a, p, "WarnSource")
	if err != nil {
		t.Fatal(err)
	}
	sosSource, err := createAlertSource(ctx, a, p, "SOSSource")
	if err != nil {
		t.Fatal(err)
	}
	sendCheckIn := func(src CreatedSource) {
		t.Helper()
		body := `{"sent_at":"` + a.Now().UTC().Format(time.RFC3339) + `","sent_by_node_name":"util"}`
		if w := checkInHTTP(a, p, src, body, a.Now()); w.Code != 200 {
			t.Fatalf("check-in %s: %d %s", src.Source.Name, w.Code, w.Body.String())
		}
	}
	sendCheckIn(sosSource)

	// Open an SOS and send its Pushover emergency message before filling the
	// ordinary delivery queue so we can claim it via Pushover receipt at 9,000.
	claimableAlert, err := a.ManualSOS(ctx, p, "Claimable outage", "")
	if err != nil {
		t.Fatal(err)
	}
	r.dispatch(t)
	receipts := r.fake.PushoverReceipts()
	if len(receipts) != 1 {
		t.Fatalf("expected 1 Pushover receipt, got %d", len(receipts))
	}

	// Open a second SOS for escalation, manual escalation, and resolution.
	escalatingAlert, err := a.ManualSOS(ctx, p, "Escalating outage", "")
	if err != nil {
		t.Fatal(err)
	}
	escalating, err := a.GetIncident(ctx, p, escalatingAlert.IncidentID)
	if err != nil {
		t.Fatal(err)
	}

	// Start a team mute before filling the queue, then unmute at 9,000.
	mute, err := a.SetTeamMute(ctx, p, a.Now().Add(20*time.Minute), 0)
	if err != nil {
		t.Fatal(err)
	}

	// Advance 3m so sosSource is 3m silent, then check in warnSource.
	r.advance(3 * time.Minute)
	sendCheckIn(warnSource)

	// Fill ordinary capacity (9,000 pending deliveries) with future retry times
	// so DispatchOne doesn't touch them and every ordinary insert hits the cap.
	need := maxPendingDeliveries - sosReservedPendingDeliveries - pendingDeliveryCount(t, a)
	if need <= 0 {
		t.Fatalf("unexpected pending count %d", pendingDeliveryCount(t, a))
	}
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<?) INSERT INTO deliveries(id,notification_key,contact_method_id,contact_method_revision,member_id,contact_method_type,sent_to,purpose,severity,subject,message,state,attempts,created_at,next_attempt) SELECT 'ord-'||x,'ord-'||x,?,?,?,'pushover_notification',?,'subscribed_alert','warn','Backlog','Backlog','uncertain',1,?,? FROM n`, need, pushoverContact.ID, pushoverContact.Revision, pushoverContact.MemberID, pushoverContact.SentTo, a.Now().Unix(), a.Now().Add(72*time.Hour).Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// 1. Unmuting succeeds at 9,000.
	if got := pendingDeliveryCount(t, a); got < maxPendingDeliveries-sosReservedPendingDeliveries {
		t.Fatalf("pending count %d < ordinary limit", got)
	}
	mute, err = a.SetTeamMute(ctx, p, time.Time{}, mute.Revision)
	if err != nil || mute.Active {
		t.Fatalf("unmute at 9,000 failed: %+v %v", mute, err)
	}
	// Verify ordinary capacity is genuinely full now that the team is unmuted.
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		return QueueNotification(ctx, tx, Notification{Key: "ord-check", Severity: "warn", Title: "Check", Purpose: "subscribed_alert", At: a.Now()})
	}); !errors.Is(err, errPendingDeliveryFull) {
		t.Fatalf("expected errPendingDeliveryFull, got %v", err)
	}

	// 2. Pushover SOS claim acknowledgement commits at 9,000.
	if err := r.fake.PushoverAcknowledge(receipts[0].Receipt); err != nil {
		t.Fatal(err)
	}
	r.advance(time.Minute)
	r.poll(t)
	gotClaimable, err := a.GetIncident(ctx, p, claimableAlert.IncidentID)
	if err != nil || gotClaimable.Status != "claimed" || gotClaimable.OwnerMemberID != owner.ID {
		t.Fatalf("Pushover claim at 9,000 failed: %+v %v", gotClaimable, err)
	}

	// 3. Manual escalation succeeds at 9,000.
	escalating, err = a.EscalateIncident(ctx, p, escalating.ID, second.ID, escalating.Revision)
	if err != nil || escalating.Step != "chosen_person" {
		t.Fatalf("manual escalation at 9,000 failed: %+v %v", escalating, err)
	}

	// 4. Incident resolution succeeds at 9,000.
	gotClaimable, err = a.ResolveIncident(ctx, p, gotClaimable.ID, gotClaimable.Revision, "fixed")
	if err != nil || gotClaimable.Status != "resolved" {
		t.Fatalf("resolve incident at 9,000 failed: %+v %v", gotClaimable, err)
	}

	// 5. Check-in watch: WarnSource hits warning (2m30s silent) while SOSSource
	// hits SOS (5m30s silent) at 9,000. Per-source savepoint isolation lets
	// SOSSource's SOS commit while WarnSource's warning rolls back (leaving
	// alerted='' so it retries once queue room opens instead of silently
	// disappearing).
	r.advance(90 * time.Second)
	if err := a.WatchAlertSourceCheckIns(ctx); !errors.Is(err, errPendingDeliveryFull) {
		t.Fatalf("expected WarnSource errPendingDeliveryFull while SOSSource succeeds, got: %v", err)
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM incidents WHERE source_id='system' AND sender_incident_key=? AND status='open'`, "check-ins:"+sosSource.Source.ID); n != 1 {
		t.Fatalf("check-in SOS incident did not open at 9,000: %d", n)
	}
	var warnAlerted string
	if err := a.Store.db.QueryRow(`SELECT alerted FROM check_in_watch WHERE alert_source_id=?`, warnSource.Source.ID).Scan(&warnAlerted); err != nil || warnAlerted != "" {
		t.Fatalf("WarnSource alerted should stay empty after full-queue rollback, got %q (err=%v)", warnAlerted, err)
	}
	// If WarnSource checks in before room opens, no spurious resolved-warn goes
	// out for a warning that was never sent; alternatively, once queue room
	// opens, the next watch retries and records the warning cleanly.
	if _, err := a.Store.db.Exec(`DELETE FROM deliveries WHERE id IN ('ord-1','ord-2','ord-3','ord-4','ord-5')`); err != nil {
		t.Fatal(err)
	}
	if err := a.WatchAlertSourceCheckIns(ctx); err != nil {
		t.Fatalf("WatchAlertSourceCheckIns retry after freeing queue room failed: %v", err)
	}
	if err := a.Store.db.QueryRow(`SELECT alerted FROM check_in_watch WHERE alert_source_id=?`, warnSource.Source.ID).Scan(&warnAlerted); err != nil || warnAlerted != "warning" {
		t.Fatalf("WarnSource did not retry warning once room opened: alerted=%q err=%v", warnAlerted, err)
	}
	// Refill the 5 ordinary slots before step 6 so ReconcileIncidents runs at
	// full 9,000 ordinary capacity.
	if err := a.Store.WithTransaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<=5) INSERT INTO deliveries(id,notification_key,contact_method_id,contact_method_revision,member_id,contact_method_type,sent_to,purpose,severity,subject,message,state,attempts,created_at,next_attempt) SELECT 'ord-refill-'||x,'ord-refill-'||x,?,?,?,'pushover_notification',?,'subscribed_alert','warn','Backlog','Backlog','uncertain',1,?,? FROM n`, pushoverContact.ID, pushoverContact.Revision, pushoverContact.MemberID, pushoverContact.SentTo, a.Now().Unix(), a.Now().Add(72*time.Hour).Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// 6. Coverage handoff + expiry + overdue SOS escalation all commit at 9,000.
	mute, err = a.SetTeamMute(ctx, p, a.Now().Add(5*time.Minute), mute.Revision)
	if err != nil {
		t.Fatal(err)
	}
	// Advance past mute expiry, escalation deadline, and weekday handoff boundary.
	r.advance(24 * time.Hour)
	if err := a.ReconcileIncidents(ctx); err != nil {
		t.Fatalf("ReconcileIncidents at 9,000 failed: %v", err)
	}
	gotEsc, err := a.GetIncident(ctx, p, escalating.ID)
	if err != nil || gotEsc.Revision <= escalating.Revision || gotEsc.Step == "chosen_person" {
		t.Fatalf("overdue SOS did not escalate at 9,000: %+v (prev rev %d) %v", gotEsc, escalating.Revision, err)
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM coverage_changes WHERE kind='schedule_handoff'`); n < 1 {
		t.Fatalf("expected schedule_handoff coverage change at 9,000, got %d", n)
	}
	if n := scalarTeam(t, a, `SELECT count(*) FROM coverage_changes WHERE kind='team_mute_expired'`); n < 1 {
		t.Fatalf("expected team_mute_expired coverage change at 9,000, got %d", n)
	}
}
