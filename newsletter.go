// Package newsletter is newsletters for Laravel for Go: email groups whose members subscribe
// through a double opt-in (signed confirm link) and leave through a signed unsubscribe link.
// Sending queues one job per pending recipient in a batch, logs every delivery in
// newsletter_sent_recipients, tags links with UTM parameters, counts opens with a tracking pixel
// and marks the newsletter sent when the batch finishes. Scheduled newsletters go out from the
// hourly newsletter:send-scheduled job. Also: a public webview page, a subscribe form and a
// broken-link checker.
package newsletter

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	gmhtml "github.com/yuin/goldmark/renderer/html"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/event"
	"go.laravel.com/httpclient"
	lmail "go.laravel.com/mail"
	"go.laravel.com/middleware"
	"go.laravel.com/model"
	"go.laravel.com/queue"
	"go.laravel.com/routing"
	"go.laravel.com/schedule"
	"go.laravel.com/schema"
	"go.laravel.com/storage"
	"go.laravel.com/urls"
	"go.laravel.com/validation"
	"go.laravel.com/validation/rule"
	"go.laravel.com/web"
)

// Namespace is the views namespace: newsletter::subscribe, newsletter::mail.raw...
const Namespace = "newsletter"

// Route names.
const (
	ConfirmRoute     = "newsletter.confirm"
	UnsubscribeRoute = "newsletter.unsubscribe"
)

//go:embed views
var files embed.FS

// ---- Config ----

// Config is the package config.
type Config struct {
	// RoutePrefix (NEWSLETTER_ROUTE_PREFIX), default newsletter.
	RoutePrefix string
	// DefaultEmailGroup (NEWSLETTER_DEFAULT_EMAIL_GROUP), default Website: group of form subscriptions.
	DefaultEmailGroup string
	// SubscribeFormEnabled (NEWSLETTER_SUBSCRIBE_FORM_ENABLED), default true: GET /{prefix}/subscribe.
	SubscribeFormEnabled bool
	// ScheduleEnabled (NEWSLETTER_SCHEDULE_ENABLED), default true: send scheduled newsletters hourly.
	ScheduleEnabled bool
	// TrackingEnabled (NEWSLETTER_TRACKING_ENABLED), default true: UTM tags and the open pixel.
	TrackingEnabled bool
	// Locale (NEWSLETTER_LOCALE, else APP_LOCALE), default en: texts of pages and mails.
	Locale string
	// AttachmentsDisk (NEWSLETTER_ATTACHMENTS_DISK), default public: disk of Newsletter.Attachments.
	AttachmentsDisk string
}

// DefaultConfig is the config without env vars.
func DefaultConfig() Config {
	return Config{RoutePrefix: "newsletter", DefaultEmailGroup: "Website", SubscribeFormEnabled: true,
		ScheduleEnabled: true, TrackingEnabled: true, Locale: "en", AttachmentsDisk: "public"}
}

// Messages are the texts of Locale.
func (c Config) Messages() Messages { return Translate(c.Locale) }

func (c Config) path(p string) string {
	if c.RoutePrefix == "" {
		return "/" + p
	}
	return "/" + c.RoutePrefix + "/" + p
}

// Package registers the migration, views, jobs, command, schedule and routes.
type Package struct {
	configure []func(cfg *Config)
	config    Config
}

// New returns the package. configure runs after the env vars.
func New(configure ...func(cfg *Config)) *Package {
	p := &Package{configure: configure, config: DefaultConfig()}
	for _, c := range configure {
		c(&p.config)
	}
	return p
}

// Register reads the env vars and adds the migration, the views, the jobs, the
// newsletter:send-scheduled command, its hourly schedule (unless disabled) and the web routes.
func (p *Package) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := DefaultConfig()
	cfg.RoutePrefix = strings.Trim(env.String("NEWSLETTER_ROUTE_PREFIX", cfg.RoutePrefix), "/")
	cfg.DefaultEmailGroup = env.String("NEWSLETTER_DEFAULT_EMAIL_GROUP", cfg.DefaultEmailGroup)
	cfg.SubscribeFormEnabled = env.Bool("NEWSLETTER_SUBSCRIBE_FORM_ENABLED", cfg.SubscribeFormEnabled)
	cfg.ScheduleEnabled = env.Bool("NEWSLETTER_SCHEDULE_ENABLED", cfg.ScheduleEnabled)
	cfg.TrackingEnabled = env.Bool("NEWSLETTER_TRACKING_ENABLED", cfg.TrackingEnabled)
	cfg.Locale = env.String("NEWSLETTER_LOCALE", env.String("APP_LOCALE", cfg.Locale))
	cfg.AttachmentsDisk = env.String("NEWSLETTER_ATTACHMENTS_DISK", cfg.AttachmentsDisk)
	for _, c := range p.configure {
		c(&cfg)
	}
	p.config = cfg

	views, err := fs.Sub(files, "views")
	if err != nil {
		return err
	}
	app.Services(p)
	app.Migrations(Migrations...)
	app.Views(Namespace, views)
	app.Jobs(SendNewsletterEmailJob{}, MarkNewsletterSent{}, SendScheduledNewslettersJob{})
	app.Commands(&SendScheduledNewslettersCommand{})
	if cfg.ScheduleEnabled {
		app.Schedule(func(_ context.Context, s *schedule.Schedule) {
			s.Job(SendScheduledNewslettersJob{}).Hourly()
		})
	}
	app.Web(func(route *routing.Router, _ *config.Config) {
		if cfg.SubscribeFormEnabled {
			route.Get(cfg.path("subscribe"), p.SubscribeForm).Name("newsletter.subscribe")
		}
		route.Middleware(middleware.ThrottlePerMinute(6).WithBucket("newsletter-subscribe")).
			Post(cfg.path("subscribe"), p.SubscribeSubmit).Name("newsletter.subscribe.store")
		route.Middleware(middleware.ValidateSignature{}).
			Get(cfg.path("confirm/{member}"), p.ConfirmPage).Name(ConfirmRoute)
		route.Middleware(middleware.ValidateSignature{}).
			Get(cfg.path("unsubscribe/{member}"), p.UnsubscribePage).Name(UnsubscribeRoute)
		route.Get(cfg.path("track/{newsletter}/open.gif"), TrackOpen).Name("newsletter.track.open")
		route.Get(cfg.path("{route}"), p.Webview).Name("newsletter.webview")
	})
	return nil
}

// From resolves the registered package.
func From(ctx context.Context) *Package { return laravel.ServicesOf[*Package](ctx) }

// Config returns the config in use.
func (p *Package) Config() Config { return p.config }

// ---- Enums ----

// Status is draft → scheduled → sending → sent.
type Status string

const (
	StatusDraft     Status = "draft"
	StatusScheduled Status = "scheduled"
	StatusSending   Status = "sending"
	StatusSent      Status = "sent"
)

// Label is the translated label.
func (s Status) Label(t Messages) string {
	switch s {
	case StatusScheduled:
		return t.StatusScheduled
	case StatusSending:
		return t.StatusSending
	case StatusSent:
		return t.StatusSent
	}
	return t.StatusDraft
}

// ContentType is how Content is written: HTML goes out as is, the others are rendered as Markdown.
type ContentType string

const (
	ContentRichText ContentType = "rich_text"
	ContentMarkdown ContentType = "markdown"
	ContentHTML     ContentType = "html"
)

// Label is the translated label.
func (c ContentType) Label(t Messages) string {
	switch c {
	case ContentMarkdown:
		return t.ContentMarkdown
	case ContentHTML:
		return t.ContentHTML
	}
	return t.ContentRichText
}

// RecipientStatus is the outcome of one delivery.
type RecipientStatus string

const (
	RecipientSent   RecipientStatus = "sent"
	RecipientFailed RecipientStatus = "failed"
)

// Label is the translated label.
func (s RecipientStatus) Label(t Messages) string {
	if s == RecipientFailed {
		return t.RecipientFailed
	}
	return t.RecipientSent
}

// ---- Models ----

// Newsletter is one issue.
type Newsletter struct {
	ID          int64
	Subject     string
	SenderName  *string
	SenderEmail string
	Content     string
	ContentType ContentType `db:",default"`
	Status      Status      `db:",default"`
	// Route is the webview path under the prefix.
	Route     *string
	Published bool
	// SendUnsubscribeLink: nil on create keeps the database default, true.
	SendUnsubscribeLink *bool `db:",default"`
	// SendWebviewLink also turns the open pixel on (as in PHP).
	SendWebviewLink bool
	ScheduledAt     *time.Time
	SentAt          *time.Time
	TotalRecipients int64
	TotalViews      int64
	UTMCampaign     *string `db:"utm_campaign"`
	// Attachments are storage paths on Config.AttachmentsDisk (replaces medialibrary).
	Attachments *db.JSON[[]string]
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (Newsletter) TableName() string { return "newsletters" }

// UnsubscribeLinkOn reports whether mails carry the unsubscribe link.
func (n Newsletter) UnsubscribeLinkOn() bool {
	return n.SendUnsubscribeLink == nil || *n.SendUnsubscribeLink
}

// IsFullySent reports whether the newsletter was sent.
func (n Newsletter) IsFullySent() bool { return n.Status == StatusSent && n.SentAt != nil }

// EmailGroupIDs are the ids of the newsletter's groups.
func (n Newsletter) EmailGroupIDs(ctx context.Context) ([]int64, error) {
	return db.Table("newsletter_email_group").WhereEq("newsletter_id", n.ID).Pluck[int64](ctx, "email_group_id")
}

// EmailGroups are the newsletter's groups.
func (n Newsletter) EmailGroups(ctx context.Context) ([]EmailGroup, error) {
	ids, err := n.EmailGroupIDs(ctx)
	if err != nil {
		return nil, err
	}
	return model.Query[EmailGroup]().WhereIn("id", ids).OrderBy("id").Get(ctx)
}

// AttachEmailGroup adds a group to the newsletter (no-op when already attached).
func (n Newsletter) AttachEmailGroup(ctx context.Context, g EmailGroup) error {
	_, err := db.Table("newsletter_email_group").InsertOrIgnore(ctx,
		db.Values{"newsletter_id": n.ID, "email_group_id": g.ID})
	return err
}

// DetachEmailGroup removes a group from the newsletter.
func (n Newsletter) DetachEmailGroup(ctx context.Context, g EmailGroup) error {
	_, err := db.Table("newsletter_email_group").WhereEq("newsletter_id", n.ID).
		WhereEq("email_group_id", g.ID).Delete(ctx)
	return err
}

// SentRecipients is the delivery log.
func (n Newsletter) SentRecipients(ctx context.Context) ([]NewsletterSentRecipient, error) {
	return model.Query[NewsletterSentRecipient]().WhereEq("newsletter_id", n.ID).OrderBy("id").Get(ctx)
}

// AttachmentURLs are the public URLs of Attachments on Config.AttachmentsDisk.
func (n Newsletter) AttachmentURLs(ctx context.Context) ([]string, error) {
	if n.Attachments == nil {
		return []string{}, nil
	}
	disk := storage.Use(From(ctx).config.AttachmentsDisk)
	urls := make([]string, 0, len(n.Attachments.V))
	for _, path := range n.Attachments.V {
		u, err := disk.URL(ctx, path)
		if err != nil {
			return nil, err
		}
		urls = append(urls, u)
	}
	return urls, nil
}

// FindPublished returns the published newsletter whose Route is route.
func FindPublished(ctx context.Context, route string) (Newsletter, error) {
	return model.Query[Newsletter]().WhereEq("route", route).WhereEq("published", true).First(ctx)
}

// EmailGroup is a mailing list.
type EmailGroup struct {
	ID        int64
	Title     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (EmailGroup) TableName() string { return "email_groups" }

// FindOrCreateGroup returns the group titled title, created when missing.
func FindOrCreateGroup(ctx context.Context, title string) (EmailGroup, error) {
	g, _, err := model.FirstOrCreate[EmailGroup](ctx, db.Values{"title": title}, nil)
	return g, err
}

// Members are the group's members.
func (g EmailGroup) Members(ctx context.Context) ([]EmailGroupMember, error) {
	return model.Query[EmailGroupMember]().WhereEq("email_group_id", g.ID).OrderBy("id").Get(ctx)
}

// Newsletters are the newsletters sent to the group.
func (g EmailGroup) Newsletters(ctx context.Context) ([]Newsletter, error) {
	ids, err := db.Table("newsletter_email_group").WhereEq("email_group_id", g.ID).Pluck[int64](ctx, "newsletter_id")
	if err != nil {
		return nil, err
	}
	return model.Query[Newsletter]().WhereIn("id", ids).OrderBy("id").Get(ctx)
}

// SubscribersCount counts the confirmed, still subscribed members.
func (g EmailGroup) SubscribersCount(ctx context.Context) (int, error) {
	return model.Query[EmailGroupMember]().WhereEq("email_group_id", g.ID).WhereEq("unsubscribed", false).
		WhereNotNull("confirmed_at").Count(ctx)
}

// EmailGroupMember is a subscription of an email to a group.
type EmailGroupMember struct {
	ID             int64
	EmailGroupID   int64
	Email          string
	Unsubscribed   bool
	UnsubscribedAt *time.Time
	ConfirmedAt    *time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func (EmailGroupMember) TableName() string { return "email_group_members" }

// EmailGroup is the member's group.
func (m EmailGroupMember) EmailGroup(ctx context.Context) (EmailGroup, error) {
	return model.Find[EmailGroup](ctx, m.EmailGroupID)
}

// NewsletterSentRecipient is one delivery of a newsletter.
type NewsletterSentRecipient struct {
	ID           int64
	NewsletterID int64
	Email        string
	Status       RecipientStatus
	ErrorMessage *string
	SentAt       *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

func (NewsletterSentRecipient) TableName() string { return "newsletter_sent_recipients" }

// ---- Events (dispatched with go.laravel.com/event) ----

// EmailGroupMemberSubscribed is dispatched by [Subscribe].
type EmailGroupMemberSubscribed struct{ Member EmailGroupMember }

// EmailGroupMemberConfirmed is dispatched by [Confirm].
type EmailGroupMemberConfirmed struct{ Member EmailGroupMember }

// EmailGroupMemberUnsubscribed is dispatched by [Unsubscribe].
type EmailGroupMemberUnsubscribed struct{ Member EmailGroupMember }

// NewsletterScheduled is dispatched by [Schedule].
type NewsletterScheduled struct{ Newsletter Newsletter }

// NewsletterSent is dispatched when the send batch finishes and the newsletter is marked sent.
type NewsletterSent struct{ Newsletter Newsletter }

// ---- Subscriptions ----

// Subscribe adds email to the group titled group (Config.DefaultEmailGroup when empty), both
// created when missing, queues the [ConfirmSubscriptionMail] and dispatches
// [EmailGroupMemberSubscribed]. An existing member is returned as is (and gets the mail again).
func Subscribe(ctx context.Context, email, group string) (EmailGroupMember, error) {
	if group == "" {
		group = From(ctx).config.DefaultEmailGroup
	}
	g, err := FindOrCreateGroup(ctx, group)
	if err != nil {
		return EmailGroupMember{}, err
	}
	member, _, err := model.FirstOrCreate[EmailGroupMember](ctx, db.Values{"email_group_id": g.ID, "email": email}, nil)
	if err != nil {
		return member, err
	}
	confirm, err := NewConfirmSubscriptionMail(ctx, member)
	if err != nil {
		return member, err
	}
	if err := lmail.To(lmail.Addr(member.Email)).Queue(ctx, confirm); err != nil {
		return member, err
	}
	return member, event.Dispatch(ctx, EmailGroupMemberSubscribed{Member: member})
}

// Confirm sets ConfirmedAt and dispatches [EmailGroupMemberConfirmed].
func Confirm(ctx context.Context, m *EmailGroupMember) error {
	if err := model.Update(ctx, m, db.Values{"confirmed_at": date.Now(ctx)}); err != nil {
		return err
	}
	return event.Dispatch(ctx, EmailGroupMemberConfirmed{Member: *m})
}

// Unsubscribe flags the member unsubscribed (with the time) and dispatches
// [EmailGroupMemberUnsubscribed].
func Unsubscribe(ctx context.Context, m *EmailGroupMember) error {
	if err := model.Update(ctx, m, db.Values{"unsubscribed": true, "unsubscribed_at": date.Now(ctx)}); err != nil {
		return err
	}
	return event.Dispatch(ctx, EmailGroupMemberUnsubscribed{Member: *m})
}

// ---- Sending ----

// Errors of [Send], with the PHP package's messages (it throws InvalidArgumentException).
var (
	ErrAlreadySent   = errors.New("This newsletter has already been sent.")
	ErrInvalidSender = errors.New("The newsletter sender_email is not a valid email address.")
	ErrNoRecipients  = errors.New("The newsletter has no pending recipients to send to.")
)

// Schedule marks the newsletter scheduled for at and dispatches [NewsletterScheduled].
func Schedule(ctx context.Context, n *Newsletter, at time.Time) error {
	if err := model.Update(ctx, n, db.Values{"status": StatusScheduled, "scheduled_at": at}); err != nil {
		return err
	}
	return event.Dispatch(ctx, NewsletterScheduled{Newsletter: *n})
}

// ResolveRecipients returns the distinct emails of the confirmed, still subscribed members of the
// newsletter's groups that haven't received it yet (a failed delivery is retried).
func ResolveRecipients(ctx context.Context, n Newsletter) ([]string, error) {
	groups, err := n.EmailGroupIDs(ctx)
	if err != nil {
		return nil, err
	}
	sent, err := model.Query[NewsletterSentRecipient]().WhereEq("newsletter_id", n.ID).
		WhereEq("status", RecipientSent).Pluck[string](ctx, "email")
	if err != nil {
		return nil, err
	}
	emails, err := model.Query[EmailGroupMember]().WhereIn("email_group_id", groups).WhereEq("unsubscribed", false).
		WhereNotNull("confirmed_at").OrderBy("id").Pluck[string](ctx, "email")
	if err != nil {
		return nil, err
	}
	recipients := []string{}
	for _, email := range emails {
		if !slices.Contains(sent, email) && !slices.Contains(recipients, email) {
			recipients = append(recipients, email)
		}
	}
	return recipients, nil
}

// validEmail is FILTER_VALIDATE_EMAIL-ish: a bare address with a dotted domain.
func validEmail(email string) bool {
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed.Address != email {
		return false
	}
	domain := email[strings.LastIndex(email, "@")+1:]
	return strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".")
}

// Send queues one [SendNewsletterEmailJob] per pending recipient as a batch, marks the newsletter
// sending, and marks it sent (dispatching [NewsletterSent]) when the batch finishes. n is
// reloaded afterwards. Returns [ErrAlreadySent], [ErrInvalidSender] or [ErrNoRecipients] first.
func Send(ctx context.Context, n *Newsletter) error {
	if n.Status == StatusSent {
		return ErrAlreadySent
	}
	if !validEmail(n.SenderEmail) {
		return ErrInvalidSender
	}
	recipients, err := ResolveRecipients(ctx, *n)
	if err != nil {
		return err
	}
	if len(recipients) == 0 {
		return ErrNoRecipients
	}
	if err := model.Update(ctx, n, db.Values{"status": StatusSending}); err != nil {
		return err
	}
	jobs := make([]any, len(recipients))
	for i, email := range recipients {
		jobs[i] = SendNewsletterEmailJob{NewsletterID: n.ID, Email: email}
	}
	if _, err := queue.NewBatch(jobs...).Name(fmt.Sprintf("newsletter:%d", n.ID)).AllowFailures().
		Finally(MarkNewsletterSent{NewsletterID: n.ID}).Dispatch(ctx); err != nil {
		return err
	}
	fresh, err := model.Find[Newsletter](ctx, n.ID)
	if err == nil {
		*n = fresh
	}
	return err
}

// SendTest sends the newsletter to email right away (no unsubscribe link, nothing logged).
func SendTest(ctx context.Context, n Newsletter, email string) error {
	m, err := NewNewsletterMail(ctx, n, nil)
	if err != nil {
		return err
	}
	return lmail.To(lmail.Addr(email)).Send(ctx, m)
}

// SendNewsletterEmailJob delivers a newsletter to one address and logs the outcome. A mail
// failure is logged as failed, not retried.
type SendNewsletterEmailJob struct {
	NewsletterID int64  `json:"newsletter_id"`
	Email        string `json:"email"`
}

func (SendNewsletterEmailJob) JobName() string { return "newsletter.send-email" }

// Handle sends the mail and logs it.
func (j SendNewsletterEmailJob) Handle(ctx context.Context) error {
	n, err := model.Find[Newsletter](ctx, j.NewsletterID)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	groups, err := n.EmailGroupIDs(ctx)
	if err != nil {
		return err
	}
	var memberID *int64
	member, err := model.Query[EmailGroupMember]().WhereIn("email_group_id", groups).WhereEq("email", j.Email).First(ctx)
	if err == nil {
		memberID = &member.ID
	} else if !db.IsNotFound(err) {
		return err
	}
	row := NewsletterSentRecipient{NewsletterID: j.NewsletterID, Email: j.Email, Status: RecipientSent}
	m, err := NewNewsletterMail(ctx, n, memberID)
	if err == nil {
		err = lmail.To(lmail.Addr(j.Email)).Send(ctx, m)
	}
	if err != nil {
		message := err.Error()
		row.Status, row.ErrorMessage = RecipientFailed, &message
	} else {
		now := date.Now(ctx)
		row.SentAt = &now
	}
	if err := model.Create(ctx, &row); err != nil {
		return err
	}
	_, err = model.Query[Newsletter]().WhereEq("id", j.NewsletterID).Increment(ctx, "total_recipients", 1)
	return err
}

// MarkNewsletterSent is the send batch's Finally callback: status sent, SentAt now, [NewsletterSent].
type MarkNewsletterSent struct {
	NewsletterID int64 `json:"newsletter_id"`
}

func (MarkNewsletterSent) JobName() string { return "newsletter.mark-sent" }

// Finally marks the newsletter sent.
func (c MarkNewsletterSent) Finally(ctx context.Context) error {
	n, err := model.Find[Newsletter](ctx, c.NewsletterID)
	if db.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := model.Update(ctx, &n, db.Values{"status": StatusSent, "sent_at": date.Now(ctx)}); err != nil {
		return err
	}
	return event.Dispatch(ctx, NewsletterSent{Newsletter: n})
}

// SendScheduled sends every scheduled newsletter whose ScheduledAt has passed and returns how
// many went out. One that can't be sent (no recipients...) is reported and skipped.
func SendScheduled(ctx context.Context) (int, error) {
	due, err := model.Query[Newsletter]().WhereEq("status", StatusScheduled).
		Where("scheduled_at", "<=", date.Now(ctx)).OrderBy("id").Get(ctx)
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, n := range due {
		if err := Send(ctx, &n); err != nil {
			laravel.Report(ctx, err)
			continue
		}
		sent++
	}
	return sent, nil
}

// SendScheduledNewslettersJob runs [SendScheduled]; scheduled hourly and queued by the command.
type SendScheduledNewslettersJob struct{}

func (SendScheduledNewslettersJob) JobName() string { return "newsletter.send-scheduled" }

// Handle runs [SendScheduled].
func (SendScheduledNewslettersJob) Handle(ctx context.Context) error {
	_, err := SendScheduled(ctx)
	return err
}

// SendScheduledNewslettersCommand is newsletter:send-scheduled: queue [SendScheduledNewslettersJob].
type SendScheduledNewslettersCommand struct{}

func (*SendScheduledNewslettersCommand) Name() string { return "newsletter:send-scheduled" }
func (*SendScheduledNewslettersCommand) Description() string {
	return "Dispatch the job that sends scheduled newsletters that are due"
}

// Run queues the job.
func (*SendScheduledNewslettersCommand) Run(ctx context.Context, c *console.Console) error {
	if _, err := queue.Dispatch(ctx, SendScheduledNewslettersJob{}); err != nil {
		return err
	}
	c.Line("Scheduled newsletters dispatch job queued.")
	return nil
}

// ---- Links ----

// BrokenLink is a link of the content that didn't answer with a status below 400.
type BrokenLink struct {
	URL string `json:"url"`
	// Status is 0 when the host couldn't be reached.
	Status int    `json:"status"`
	Error  string `json:"error,omitempty"`
}

// FindBrokenLinks checks every <a href> and <img src> URL of the content (HEAD, then GET on 405)
// and returns the broken ones.
func FindBrokenLinks(ctx context.Context, n Newsletter) []BrokenLink {
	broken := []BrokenLink{}
	for _, u := range ExtractURLs(n.Content) {
		res, err := httpclient.Head(ctx, u)
		if err == nil && res.Status == http.StatusMethodNotAllowed {
			res, err = httpclient.Get(ctx, u)
		}
		switch {
		case err != nil:
			broken = append(broken, BrokenLink{URL: u, Error: err.Error()})
		case res.Status >= 400:
			broken = append(broken, BrokenLink{URL: u, Status: res.Status})
		}
	}
	return broken
}

// TrackingPixelURL is the open-tracking pixel URL of a newsletter.
func TrackingPixelURL(ctx context.Context, n Newsletter) string {
	return urls.To(ctx, From(ctx).config.path(fmt.Sprintf("track/%d/open.gif", n.ID)))
}

// InjectTracking UTM-tags the http(s) links of html and, when SendWebviewLink is on (as in PHP),
// appends the tracking pixel. Untouched when blank or with tracking disabled.
func InjectTracking(ctx context.Context, html string, n Newsletter) string {
	if strings.TrimSpace(html) == "" || !From(ctx).config.TrackingEnabled {
		return html
	}
	campaign := ""
	if n.UTMCampaign != nil {
		campaign = *n.UTMCampaign
	}
	html = AppendUTMToLinks(html, campaign)
	if n.SendWebviewLink {
		html += fmt.Sprintf(`<img src="%s" width="1" height="1" alt="" style="display:none;border:0;">`,
			TrackingPixelURL(ctx, n))
	}
	return html
}

// ---- Mail ----

var markdownRenderer = goldmark.New(goldmark.WithRendererOptions(gmhtml.WithUnsafe()))

func markdown(text string) (string, error) {
	var b bytes.Buffer
	err := markdownRenderer.Convert([]byte(text), &b)
	return b.String(), err
}

// NewsletterMail is a newsletter to one address. Build it with [NewNewsletterMail], which renders
// the content and signs the unsubscribe link (Build has no context).
type NewsletterMail struct {
	Newsletter Newsletter
	// MemberID is the recipient's membership, for the unsubscribe link.
	MemberID *int64
	// Content is the rendered, tracked body.
	Content template.HTML
	// UnsubscribeURL is empty without a member or with the link turned off.
	UnsubscribeURL string
	T              Messages
}

// NewNewsletterMail renders the content (Markdown unless the type is html, then UTM tags and the
// pixel) and, for a member when SendUnsubscribeLink is on, a 30-day signed unsubscribe link.
func NewNewsletterMail(ctx context.Context, n Newsletter, memberID *int64) (NewsletterMail, error) {
	m := NewsletterMail{Newsletter: n, MemberID: memberID, T: From(ctx).config.Messages()}
	content := n.Content
	if n.ContentType != ContentHTML {
		// Markdown is rendered before tracking, so its links get the UTM tags too.
		var err error
		if content, err = markdown(content); err != nil {
			return m, err
		}
	}
	m.Content = template.HTML(InjectTracking(ctx, content, n))
	if memberID != nil && n.UnsubscribeLinkOn() {
		u, err := urls.TemporarySignedRoute(ctx, UnsubscribeRoute, 30*24*time.Hour, "member", *memberID)
		if err != nil {
			return m, err
		}
		m.UnsubscribeURL = u
	}
	return m, nil
}

// Build renders newsletter::mail.raw (html content) or newsletter::mail.markdown, from the
// sender when SenderEmail is set.
func (m NewsletterMail) Build(ctx context.Context) lmail.Message {
	view := Namespace + "::mail.markdown"
	if m.Newsletter.ContentType == ContentHTML {
		view = Namespace + "::mail.raw"
	}
	msg := lmail.Message{Subject: m.Newsletter.Subject, View: view, Data: m}
	if m.Newsletter.SenderEmail != "" {
		name := ""
		if m.Newsletter.SenderName != nil {
			name = *m.Newsletter.SenderName
		}
		msg.From = lmail.Addr(m.Newsletter.SenderEmail, name)
	}
	return msg
}

// ConfirmSubscriptionMail is the double opt-in mail with a 7-day signed confirm link. Build it
// with [NewConfirmSubscriptionMail].
type ConfirmSubscriptionMail struct {
	Member     EmailGroupMember
	ConfirmURL string
	T          Messages
}

// NewConfirmSubscriptionMail signs the confirm link of member.
func NewConfirmSubscriptionMail(ctx context.Context, member EmailGroupMember) (ConfirmSubscriptionMail, error) {
	u, err := urls.TemporarySignedRoute(ctx, ConfirmRoute, 7*24*time.Hour, "member", member.ID)
	return ConfirmSubscriptionMail{Member: member, ConfirmURL: u, T: From(ctx).config.Messages()}, err
}

// Build renders newsletter::mail.confirm-subscription.
func (m ConfirmSubscriptionMail) Build(ctx context.Context) lmail.Message {
	return lmail.Message{Subject: m.T.ConfirmSubject, View: Namespace + "::mail.confirm-subscription", Data: m}
}

// ---- Routes ----

// SubscribeInput is the form input of POST /{prefix}/subscribe.
type SubscribeInput struct {
	Email string `json:"email"`
	Group string `json:"group"`
}

// Rules requires a valid email.
func (f *SubscribeInput) Rules() validation.Rules {
	return validation.For(f, rule.Field(&f.Email, rule.Required, rule.Email))
}

func (p *Package) page(name string, data map[string]any) *web.Response {
	if data == nil {
		data = map[string]any{}
	}
	data["T"] = p.config.Messages()
	data["Lang"] = strings.ReplaceAll(p.config.Locale, "_", "-")
	data["SubscribeURL"] = p.config.path("subscribe")
	return web.View(Namespace+"::"+name, data)
}

func member(r *web.Request) (EmailGroupMember, *web.Response) {
	id, err := r.PathInt("member")
	if err != nil {
		return EmailGroupMember{}, web.Abort(http.StatusNotFound)
	}
	m, err := model.Find[EmailGroupMember](r, id)
	if db.IsNotFound(err) {
		return m, web.Abort(http.StatusNotFound)
	}
	if err != nil {
		return m, web.Fail(err)
	}
	return m, nil
}

// SubscribeForm is GET /{prefix}/subscribe: the subscribe form.
func (p *Package) SubscribeForm(_ *web.Request) *web.Response { return p.page("subscribe", nil) }

// SubscribeSubmit is POST /{prefix}/subscribe (6 a minute): validate email (and optional group),
// subscribe, redirect back with the status flash. Invalid input redirects back with errors.
func (p *Package) SubscribeSubmit(r *web.Request) *web.Response {
	form, err := r.Validate[SubscribeInput]()
	if err != nil {
		return web.Fail(err)
	}
	if _, err := Subscribe(r, form.Email, form.Group); err != nil {
		return web.Fail(err)
	}
	return web.Back().With("status", p.config.Messages().Subscribed)
}

// ConfirmPage is the signed GET /{prefix}/confirm/{member}: confirm the subscription.
func (p *Package) ConfirmPage(r *web.Request) *web.Response {
	m, res := member(r)
	if res != nil {
		return res
	}
	if err := Confirm(r, &m); err != nil {
		return web.Fail(err)
	}
	return p.page("confirmed", map[string]any{"Email": m.Email})
}

// UnsubscribePage is the signed GET /{prefix}/unsubscribe/{member}: unsubscribe.
func (p *Package) UnsubscribePage(r *web.Request) *web.Response {
	m, res := member(r)
	if res != nil {
		return res
	}
	if err := Unsubscribe(r, &m); err != nil {
		return web.Fail(err)
	}
	return p.page("unsubscribed", map[string]any{"Email": m.Email})
}

// Pixel is a 1x1 transparent GIF.
var Pixel = []byte{
	0x47, 0x49, 0x46, 0x38, 0x39, 0x61, 0x01, 0x00, 0x01, 0x00, 0x80, 0x00, 0x00, 0x00, 0x00, 0x00,
	0xff, 0xff, 0xff, 0x21, 0xf9, 0x04, 0x01, 0x00, 0x00, 0x00, 0x00, 0x2c, 0x00, 0x00, 0x00, 0x00,
	0x01, 0x00, 0x01, 0x00, 0x00, 0x02, 0x01, 0x4c, 0x00, 0x3b,
}

// TrackOpen is GET /{prefix}/track/{newsletter}/open.gif: count an open, answer the pixel; 404
// for an unknown newsletter.
func TrackOpen(r *web.Request) *web.Response {
	id, err := r.PathInt("newsletter")
	if err != nil {
		return web.Abort(http.StatusNotFound)
	}
	updated, err := model.Query[Newsletter]().WhereEq("id", id).Increment(r, "total_views", 1)
	if err != nil {
		return web.Fail(err)
	}
	if updated == 0 {
		return web.Abort(http.StatusNotFound)
	}
	return &web.Response{Status: http.StatusOK, Body: Pixel, Header: http.Header{
		"Content-Type":  {"image/gif"},
		"Cache-Control": {"no-store, no-cache, must-revalidate, max-age=0"},
	}}
}

// Webview is GET /{prefix}/{route}: the published newsletter whose Route matches; 404 otherwise.
func (p *Package) Webview(r *web.Request) *web.Response {
	n, err := FindPublished(r, r.PathValue("route"))
	if db.IsNotFound(err) {
		return web.Abort(http.StatusNotFound)
	}
	if err != nil {
		return web.Fail(err)
	}
	return p.page("webview", map[string]any{"Subject": n.Subject, "Content": template.HTML(n.Content)})
}

// ---- Migration ----

// Migrations create newsletters, email_groups, email_group_members, newsletter_email_group and
// newsletter_sent_recipients; Register adds them.
var Migrations = []db.Migration{{Name: "2026_12_09_100000_create_newsletter_tables", Run: func(ctx context.Context) error {
	if err := schema.Create(ctx, "newsletters", func(t *schema.Blueprint) {
		t.ID()
		t.String("subject")
		t.String("sender_name").Nullable()
		t.String("sender_email")
		t.LongText("content")
		t.String("content_type").Default("rich_text")
		t.String("status").Default("draft").Index()
		t.String("route").Nullable().Unique()
		t.Boolean("published").Default(false)
		t.Boolean("send_unsubscribe_link").Default(true)
		t.Boolean("send_webview_link").Default(false)
		t.Timestamp("scheduled_at").Nullable()
		t.Timestamp("sent_at").Nullable()
		t.Integer("total_recipients").Default(0)
		t.Integer("total_views").Default(0)
		t.String("utm_campaign").Nullable()
		// Replaces spatie/laravel-medialibrary's attachments collection: storage paths.
		t.JSON("attachments").Nullable()
		t.Timestamps()
	}); err != nil {
		return err
	}
	if err := schema.Create(ctx, "email_groups", func(t *schema.Blueprint) {
		t.ID()
		t.String("title").Unique()
		t.Timestamps()
	}); err != nil {
		return err
	}
	if err := schema.Create(ctx, "email_group_members", func(t *schema.Blueprint) {
		t.ID()
		t.ForeignID("email_group_id").Constrained().CascadeOnDelete()
		t.String("email")
		t.Boolean("unsubscribed").Default(false)
		t.Timestamp("unsubscribed_at").Nullable()
		t.Timestamp("confirmed_at").Nullable()
		t.Timestamps()
		t.Unique("email_group_id", "email")
	}); err != nil {
		return err
	}
	if err := schema.Create(ctx, "newsletter_email_group", func(t *schema.Blueprint) {
		t.ForeignID("newsletter_id").Constrained().CascadeOnDelete()
		t.ForeignID("email_group_id").Constrained().CascadeOnDelete()
		t.Primary("newsletter_id", "email_group_id")
	}); err != nil {
		return err
	}
	return schema.Create(ctx, "newsletter_sent_recipients", func(t *schema.Blueprint) {
		t.ID()
		t.ForeignID("newsletter_id").Constrained().CascadeOnDelete()
		t.String("email")
		t.String("status")
		t.Text("error_message").Nullable()
		t.Timestamp("sent_at").Nullable()
		t.Timestamps()
		t.Index("newsletter_id", "email")
		t.Index("newsletter_id", "status")
	})
}}}
