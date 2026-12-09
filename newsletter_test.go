package newsletter_test

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/eventtest"
	"go.laravel.com/httpclienttest"
	"go.laravel.com/laraveltest"
	"go.laravel.com/mail"
	"go.laravel.com/mailtest"
	"go.laravel.com/model"
	"go.laravel.com/queue"

	newsletter "github.com/jeffersongoncalves/laravel-go-newsletter"
)

func newApp(t *testing.T, env map[string]string) *laraveltest.Client {
	t.Helper()
	vars := map[string]string{"DATABASE_URL": "sqlite::memory:", "APP_URL": "https://example.com"}
	for k, v := range env {
		vars[k] = v
	}
	return laraveltest.New(t, laravel.Options{
		Drivers:  []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{newsletter.New()},
		// The queue's batch tables, which the app owns.
		Migrations: []db.Migration{{Name: "0001_01_01_000002_create_jobs_table", Run: queue.CreateTables}},
	}, laraveltest.Env(vars), laraveltest.RefreshDatabase)
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func ptr[T any](v T) *T { return &v }

func issue(t *testing.T, client *laraveltest.Client, subject string) newsletter.Newsletter {
	t.Helper()
	n := newsletter.Newsletter{
		Subject:     subject,
		SenderName:  ptr("Acme"),
		SenderEmail: "news@example.com",
		Content:     `<p>Hello <a href="https://acme.test/post?id=1">read</a></p>`,
		ContentType: newsletter.ContentHTML,
		Route:       ptr(strings.ReplaceAll(strings.ToLower(subject), " ", "-")),
		UTMCampaign: ptr("weekly"),
	}
	must(t, model.Create(client.Context(), &n))
	return n
}

func group(t *testing.T, client *laraveltest.Client, title string) newsletter.EmailGroup {
	t.Helper()
	g := newsletter.EmailGroup{Title: title}
	must(t, model.Create(client.Context(), &g))
	return g
}

func member(t *testing.T, client *laraveltest.Client, g newsletter.EmailGroup, email string, confirmed, unsubscribed bool) newsletter.EmailGroupMember {
	t.Helper()
	m := newsletter.EmailGroupMember{EmailGroupID: g.ID, Email: email, Unsubscribed: unsubscribed}
	now := client.Now()
	if confirmed {
		m.ConfirmedAt = &now
	}
	if unsubscribed {
		m.UnsubscribedAt = &now
	}
	must(t, model.Create(client.Context(), &m))
	return m
}

func TestSendsToEveryConfirmedSubscriberAndMarksItSent(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	emails := mailtest.New(client)
	events := eventtest.New(client)
	n := issue(t, client, "Weekly")
	g := group(t, client, "Weekly Digest")
	must(t, n.AttachEmailGroup(ctx, g))
	must(t, n.AttachEmailGroup(ctx, g))
	recipients := []string{"a@example.com", "b@example.com", "c@example.com"}
	for _, email := range recipients {
		member(t, client, g, email, true, false)
	}

	must(t, newsletter.Send(ctx, &n))

	if n.Status != newsletter.StatusSent || !n.IsFullySent() || n.TotalRecipients != 3 {
		t.Fatalf("got status %s, sent_at %v, total %d", n.Status, n.SentAt, n.TotalRecipients)
	}
	log, err := n.SentRecipients(ctx)
	must(t, err)
	if len(log) != 3 {
		t.Fatalf("got %d log rows", len(log))
	}
	for _, r := range log {
		if r.Status != newsletter.RecipientSent || r.SentAt == nil {
			t.Errorf("got %+v", r)
		}
	}
	for _, email := range recipients {
		emails.AssertSent(func(m newsletter.NewsletterMail, e *mail.Email) bool {
			return e.HasTo(email) && e.Subject == "Weekly" && e.From.Email == "news@example.com" &&
				strings.Contains(e.HTML, "utm_source=newsletter&amp;utm_medium=email&amp;utm_campaign=weekly") &&
				strings.Contains(e.HTML, "/newsletter/unsubscribe/") && strings.Contains(e.HTML, "signature=")
		})
	}
	events.AssertDispatchedTimes[newsletter.NewsletterSent](1)
	pending, err := newsletter.ResolveRecipients(ctx, n)
	must(t, err)
	if len(pending) != 0 {
		t.Errorf("still pending: %v", pending)
	}

	if err := newsletter.Send(ctx, &n); !errors.Is(err, newsletter.ErrAlreadySent) {
		t.Errorf("got %v", err)
	}
}

func TestIgnoresUnsubscribedAndUnconfirmedMembers(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	mailtest.New(client)
	n := issue(t, client, "Filters")
	g, other := group(t, client, "List"), group(t, client, "Other")
	must(t, n.AttachEmailGroup(ctx, g))
	must(t, n.AttachEmailGroup(ctx, other))
	member(t, client, g, "ok@example.com", true, false)
	member(t, client, other, "ok@example.com", true, false)
	member(t, client, g, "pending@example.com", false, false)
	member(t, client, g, "gone@example.com", true, true)

	recipients, err := newsletter.ResolveRecipients(ctx, n)
	must(t, err)
	if !slices.Equal(recipients, []string{"ok@example.com"}) {
		t.Fatalf("got %v", recipients)
	}
	must(t, newsletter.Send(ctx, &n))
	log, err := n.SentRecipients(ctx)
	must(t, err)
	count, err := g.SubscribersCount(ctx)
	must(t, err)
	if len(log) != 1 || count != 1 {
		t.Errorf("got %d log rows, %d subscribers", len(log), count)
	}
}

func TestRefusesToSendWithoutRecipientsOrAValidSender(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	n := issue(t, client, "Empty")
	if err := newsletter.Send(ctx, &n); !errors.Is(err, newsletter.ErrNoRecipients) {
		t.Errorf("got %v", err)
	}
	if n.Status != newsletter.StatusDraft {
		t.Errorf("got %s", n.Status)
	}
	must(t, model.Update(ctx, &n, db.Values{"sender_email": "not-an-email"}))
	if err := newsletter.Send(ctx, &n); !errors.Is(err, newsletter.ErrInvalidSender) {
		t.Errorf("got %v", err)
	}
}

func TestSendsOnlyScheduledNewslettersThatAreDue(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	mailtest.New(client)
	events := eventtest.New(client)
	g := group(t, client, "Everyone")
	member(t, client, g, "a@example.com", true, false)
	due, later := issue(t, client, "Due"), issue(t, client, "Later")
	must(t, due.AttachEmailGroup(ctx, g))
	must(t, later.AttachEmailGroup(ctx, g))
	must(t, newsletter.Schedule(ctx, &due, client.Now().Add(-time.Minute)))
	must(t, newsletter.Schedule(ctx, &later, client.Now().Add(24*time.Hour)))
	events.AssertDispatchedTimes[newsletter.NewsletterScheduled](2)

	sent, err := newsletter.SendScheduled(ctx)
	must(t, err)
	if sent != 1 {
		t.Fatalf("sent %d", sent)
	}
	due, err = model.Find[newsletter.Newsletter](ctx, due.ID)
	must(t, err)
	later, err = model.Find[newsletter.Newsletter](ctx, later.ID)
	must(t, err)
	if due.Status != newsletter.StatusSent || later.Status != newsletter.StatusScheduled {
		t.Errorf("got %s and %s", due.Status, later.Status)
	}

	client.Command("newsletter:send-scheduled").AssertSuccessful().
		AssertOutputContains("Scheduled newsletters dispatch job queued.")
}

func TestSubscribesConfirmsAndUnsubscribesThroughSignedRoutes(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	emails := mailtest.New(client)
	events := eventtest.New(client)

	m, err := newsletter.Subscribe(ctx, "subscriber@example.com", "Weekly Digest")
	must(t, err)
	again, err := newsletter.Subscribe(ctx, "subscriber@example.com", "Weekly Digest")
	must(t, err)
	if again.ID != m.ID || m.ConfirmedAt != nil {
		t.Fatalf("got %+v and %+v", m, again)
	}
	groups, err := model.Query[newsletter.EmailGroup]().Count(ctx)
	must(t, err)
	if groups != 1 {
		t.Errorf("got %d groups", groups)
	}
	emails.AssertQueued(func(c newsletter.ConfirmSubscriptionMail, e mail.QueuedEmail) bool {
		return e.HasTo("subscriber@example.com") && e.Subject == "Confirm your subscription" &&
			strings.Contains(e.HTML, "/newsletter/confirm/")
	})
	events.AssertDispatchedTimes[newsletter.EmailGroupMemberSubscribed](2)

	confirm, err := newsletter.NewConfirmSubscriptionMail(ctx, m)
	must(t, err)
	client.Get(confirm.ConfirmURL + "&tampered=1").AssertForbidden()
	client.Get(confirm.ConfirmURL).AssertOK().AssertSee("Subscription Confirmed")
	m, err = model.Find[newsletter.EmailGroupMember](ctx, m.ID)
	must(t, err)
	if m.ConfirmedAt == nil {
		t.Fatal("not confirmed")
	}

	mm, err := newsletter.NewNewsletterMail(ctx, issue(t, client, "Links"), &m.ID)
	must(t, err)
	client.Get(mm.UnsubscribeURL).AssertOK().AssertSee("Unsubscribed")
	m, err = model.Find[newsletter.EmailGroupMember](ctx, m.ID)
	must(t, err)
	if !m.Unsubscribed || m.UnsubscribedAt == nil {
		t.Errorf("got %+v", m)
	}
}

func TestRejectsAnExpiredConfirmationLinkAndFiresEvents(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	m := member(t, client, group(t, client, "List"), "late@example.com", false, false)
	confirm, err := newsletter.NewConfirmSubscriptionMail(ctx, m)
	must(t, err)
	// The confirm link lasts 7 days.
	client.Travel(8 * 24 * time.Hour)
	client.Get(confirm.ConfirmURL).AssertForbidden()
	client.TravelBack()
	client.Get(fmt.Sprintf("/newsletter/confirm/%d", m.ID)).AssertForbidden()

	events := eventtest.New(client)
	must(t, newsletter.Confirm(ctx, &m))
	must(t, newsletter.Unsubscribe(ctx, &m))
	events.AssertDispatchedTimes[newsletter.EmailGroupMemberConfirmed](1)
	events.AssertDispatchedTimes[newsletter.EmailGroupMemberUnsubscribed](1)
}

func TestSubscribeFormValidatesAndSubscribes(t *testing.T) {
	client := newApp(t, map[string]string{"APP_LOCALE": "pt_BR"})
	ctx := client.Context()
	mailtest.New(client)
	client.Get("/newsletter/subscribe").AssertOK().AssertSee("Inscreva-se em nossa newsletter").AssertSee("_token")
	client.From("/newsletter/subscribe").Post("/newsletter/subscribe", url.Values{"email": {"not-an-email"}}).
		AssertRedirectBackWithErrors("email")
	client.From("/newsletter/subscribe").Post("/newsletter/subscribe", url.Values{"email": {"form@example.com"}}).
		AssertRedirectBackWithoutErrors().
		AssertSessionHas("status", "Obrigado! Verifique sua caixa de entrada para confirmar sua inscrição.")
	g, err := model.Query[newsletter.EmailGroup]().First(ctx)
	must(t, err)
	members, err := g.Members(ctx)
	must(t, err)
	if g.Title != "Website" || len(members) != 1 || members[0].Email != "form@example.com" {
		t.Errorf("got %+v, %+v", g, members)
	}

	off := newApp(t, map[string]string{"NEWSLETTER_SUBSCRIBE_FORM_ENABLED": "false"})
	// The webview route answers: no newsletter is published as "subscribe".
	off.Get("/newsletter/subscribe").AssertNotFound()
}

func TestTrackingPixelCountsOpens(t *testing.T) {
	client := newApp(t, nil)
	n := issue(t, client, "Pixel")
	for range 2 {
		client.Get(fmt.Sprintf("/newsletter/track/%d/open.gif", n.ID)).AssertOK().
			AssertHeader("Content-Type", "image/gif").
			AssertHeader("Cache-Control", "no-store, no-cache, must-revalidate, max-age=0")
	}
	client.Get("/newsletter/track/999/open.gif").AssertNotFound()
	n, err := model.Find[newsletter.Newsletter](client.Context(), n.ID)
	must(t, err)
	if n.TotalViews != 2 {
		t.Errorf("got %d views", n.TotalViews)
	}
}

func TestWebviewShowsPublishedNewslettersOnly(t *testing.T) {
	client := newApp(t, map[string]string{"NEWSLETTER_ROUTE_PREFIX": "/news/"})
	n := issue(t, client, "Public Issue")
	must(t, model.Update(client.Context(), &n, db.Values{"published": true}))
	issue(t, client, "Hidden Issue")
	client.Get("/news/public-issue").AssertOK().AssertSee("<title>Public Issue</title>").
		AssertSeeHTML(`<a href="https://acme.test/post?id=1">read</a>`)
	client.Get("/news/hidden-issue").AssertNotFound()
}

func TestTrackingMarkdownAndTestSends(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	emails := mailtest.New(client)
	n := issue(t, client, "Mail")
	must(t, model.Update(ctx, &n, db.Values{"send_webview_link": true, "content_type": newsletter.ContentMarkdown,
		"content": "# Big news\n\n[Read](https://acme.test/a#top) or [mail](mailto:x@y.z)"}))

	tracked := newsletter.InjectTracking(ctx, n.Content, n)
	if !strings.Contains(tracked, fmt.Sprintf(`<img src="https://example.com/newsletter/track/%d/open.gif" width="1" height="1"`, n.ID)) {
		t.Errorf("no pixel: %s", tracked)
	}
	if got := newsletter.InjectTracking(ctx, "  ", n); got != "  " {
		t.Errorf("got %q", got)
	}

	must(t, newsletter.SendTest(ctx, n, "me@example.com"))
	emails.AssertSent(func(m newsletter.NewsletterMail, e *mail.Email) bool {
		return e.HasTo("me@example.com") && strings.Contains(e.HTML, "<h1>Big news</h1>") &&
			strings.Contains(e.HTML, `href="https://acme.test/a?utm_source=newsletter&amp;utm_medium=email&amp;utm_campaign=weekly#top"`) &&
			strings.Contains(e.HTML, `href="mailto:x@y.z"`) && m.UnsubscribeURL == "" && !strings.Contains(e.HTML, "/unsubscribe/")
	})
	attachments, err := n.AttachmentURLs(ctx)
	must(t, err)
	if len(attachments) != 0 || newsletter.StatusSending.Label(newsletter.Translate("pt_BR")) != "Enviando" {
		t.Errorf("got %v", attachments)
	}

	plain := newApp(t, map[string]string{"NEWSLETTER_TRACKING_ENABLED": "false"})
	p := issue(t, plain, "Plain")
	if got := newsletter.InjectTracking(plain.Context(), p.Content, p); got != p.Content {
		t.Errorf("got %s", got)
	}
}

func TestFindsBrokenLinks(t *testing.T) {
	client := newApp(t, nil)
	ctx := client.Context()
	http := httpclienttest.New(client).
		Respond("https://ok.example.com/*", httpclienttest.Status(200)).
		Respond("https://moved.example.com/*", httpclienttest.Status(405)).
		Respond("https://broken.example.com/*", httpclienttest.Status(404)).
		Respond("https://timeout.example.com/*", httpclienttest.FailedConnection())
	n := issue(t, client, "Links")
	must(t, model.Update(ctx, &n, db.Values{"content": `
		<a href="https://ok.example.com/page">ok</a>
		<a href="https://broken.example.com/page">broken</a>
		<a href="https://moved.example.com/page">405</a>
		<a href="/relative">relative</a>
		<img src="https://timeout.example.com/image.png">`}))

	broken := newsletter.FindBrokenLinks(ctx, n)
	var got []string
	for _, b := range broken {
		got = append(got, b.URL)
	}
	want := []string{"https://broken.example.com/page", "https://moved.example.com/page", "https://timeout.example.com/image.png"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
	if broken[0].Status != 404 || broken[2].Status != 0 || broken[2].Error == "" {
		t.Errorf("got %+v", broken)
	}
	// HEAD x4, then GET for the 405.
	http.AssertSentCount(5)
}

func TestHTMLHelpers(t *testing.T) {
	html := `<p><a href="https://a.test/x?a=1&amp;b=2">a</a> <a href='mailto:x@y'>m</a>
		<a class="btn" href="https://a.test/x?a=1&amp;b=2">dup</a> <img alt="" src="HTTP://img.test/i.png"></p>`
	if got := newsletter.ExtractURLs(html); !slices.Equal(got, []string{"https://a.test/x?a=1&b=2", "HTTP://img.test/i.png"}) {
		t.Errorf("got %v", got)
	}
	if got := newsletter.AppendUTM("https://a.test/p?x=1&utm_source=old#top", "spring sale"); got !=
		"https://a.test/p?x=1&utm_source=newsletter&utm_medium=email&utm_campaign=spring+sale#top" {
		t.Errorf("got %s", got)
	}
	if got := newsletter.AppendUTM("https://a.test", ""); got != "https://a.test?utm_source=newsletter&utm_medium=email" {
		t.Errorf("got %s", got)
	}
	links := `<a href="https://a.test/?q=1" class="x">go</a> <a href="#anchor">in</a>`
	if got := newsletter.AppendUTMToLinks(links, "c"); got !=
		`<a href="https://a.test/?q=1&amp;utm_source=newsletter&amp;utm_medium=email&amp;utm_campaign=c" class="x">go</a> <a href="#anchor">in</a>` {
		t.Errorf("got %s", got)
	}
	if newsletter.Translate("pt-BR").Unsubscribe != "Cancelar inscrição" || newsletter.Translate("fr").Unsubscribe != "Unsubscribe" {
		t.Error("translations")
	}
}
