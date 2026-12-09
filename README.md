![Laravel Go Newsletter](banners/laravel-go-newsletter.png)

# Laravel Go Newsletter

[![Release](https://img.shields.io/github/v/release/jeffersongoncalves/laravel-go-newsletter?style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-newsletter/releases)
[![Tests](https://img.shields.io/github/actions/workflow/status/jeffersongoncalves/laravel-go-newsletter/tests.yml?branch=main&label=tests&style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-newsletter/actions/workflows/tests.yml)
[![License](https://img.shields.io/github/license/jeffersongoncalves/laravel-go-newsletter?style=flat-square)](LICENSE.md)

Newsletters for [Laravel for Go](https://go.laravel.com):

- email groups with double opt-in: a subscribe form and a signed (7-day) confirm link;
- a signed (30-day) unsubscribe link in every newsletter;
- sending as a queued job batch, one job per recipient, with a delivery log (`newsletter_sent_recipients`);
- UTM tags on links and an open-tracking pixel;
- scheduling, sent by an hourly job and the `newsletter:send-scheduled` command;
- a public webview page for published newsletters;
- a broken-link checker.

Go port of [jeffersongoncalves/laravel-newsletter](https://github.com/jeffersongoncalves/laravel-newsletter).

> Laravel for Go is in beta (0.x). This module follows it and may break with it until 1.0.

## Installation

```bash
go get github.com/jeffersongoncalves/laravel-go-newsletter
```

```go
import newsletter "github.com/jeffersongoncalves/laravel-go-newsletter"

laravel.Options{
	Packages: []laravel.Package{newsletter.New()},
}
```

Run the migrations: they create `newsletters`, `email_groups`, `email_group_members`, `newsletter_email_group` and `newsletter_sent_recipients`. Sending uses job batches, so the app needs the queue tables (`queue.CreateTables`, in the `create_jobs_table` migration of new apps) and a queue worker unless `QUEUE_CONNECTION=sync`.

| Env | Default | |
|---|---|---|
| `NEWSLETTER_ROUTE_PREFIX` | `newsletter` | Prefix of every route |
| `NEWSLETTER_DEFAULT_EMAIL_GROUP` | `Website` | Group of form subscriptions |
| `NEWSLETTER_SUBSCRIBE_FORM_ENABLED` | `true` | Serve `GET /{prefix}/subscribe` |
| `NEWSLETTER_SCHEDULE_ENABLED` | `true` | Send scheduled newsletters hourly |
| `NEWSLETTER_TRACKING_ENABLED` | `true` | UTM tags and the open pixel |
| `NEWSLETTER_LOCALE` | `APP_LOCALE`, else `en` | Texts of pages and mails (`en`, `pt_BR`) |
| `NEWSLETTER_ATTACHMENTS_DISK` | `public` | Disk of `Newsletter.Attachments` |

`New(func(cfg *newsletter.Config) { ... })` overrides any of them in code.

## Routes

All in the `web` group, under the prefix:

| Route | Name | |
|---|---|---|
| `GET subscribe` | `newsletter.subscribe` | The subscribe form |
| `POST subscribe` | `newsletter.subscribe.store` | `email` (+ optional `group`), 6 a minute; redirects back with a `status` flash |
| `GET confirm/{member}` | `newsletter.confirm` | Signed: confirms the subscription |
| `GET unsubscribe/{member}` | `newsletter.unsubscribe` | Signed: unsubscribes |
| `GET track/{newsletter}/open.gif` | `newsletter.track.open` | Counts an open, answers a 1x1 GIF |
| `GET {route}` | `newsletter.webview` | Webview of the published newsletter with that `Route` |

## Usage

```go
// Subscribe (queues the confirmation mail); the member confirms through the link.
member, err := newsletter.Subscribe(ctx, "ada@example.com", "Weekly Digest")

n := newsletter.Newsletter{
	Subject:     "Issue #1",
	SenderEmail: "news@acme.test",
	Content:     "# Hello\n\n[Read more](https://acme.test/post)",
	ContentType: newsletter.ContentMarkdown, // ContentRichText (default), ContentMarkdown or ContentHTML
	Route:       &route,
}
err = model.Create(ctx, &n)
group, err := newsletter.FindOrCreateGroup(ctx, "Weekly Digest")
err = n.AttachEmailGroup(ctx, group)

err = newsletter.SendTest(ctx, n, "me@acme.test") // one mail, nothing logged
err = newsletter.Send(ctx, &n)                    // or newsletter.Schedule(ctx, &n, at)
broken := newsletter.FindBrokenLinks(ctx, n)
```

`Send` queues one `SendNewsletterEmailJob` per confirmed, still subscribed member of the newsletter's groups who hasn't received it yet, and marks the newsletter `sent` when the batch finishes. A failed delivery is logged as `failed` (and retried by the next `Send`).

Where PHP throws `InvalidArgumentException`, `Send` returns `ErrAlreadySent`, `ErrInvalidSender` or `ErrNoRecipients` (same messages).

Events (for `event.Listen`): `EmailGroupMemberSubscribed`, `EmailGroupMemberConfirmed`, `EmailGroupMemberUnsubscribed`, `NewsletterScheduled`, `NewsletterSent`.

Views can be overridden in `resources/views/vendor/newsletter/` (`subscribe`, `confirmed`, `unsubscribed`, `webview`, `layout`, `mail/raw`, `mail/markdown`, `mail/confirm-subscription`). The Markdown and confirmation mails use Laravel's `mail::layout`.

## Differences from PHP

- Attachments: spatie/laravel-medialibrary is replaced by an `Attachments` JSON column of storage paths; `Newsletter.AttachmentURLs` gives their URLs on `NEWSLETTER_ATTACHMENTS_DISK`. As in PHP, they aren't attached to the mails.
- Markdown is rendered with goldmark before tracking, so Markdown links get the UTM tags too.
- `Build` has no context, so mails are made with `NewNewsletterMail` / `NewConfirmSubscriptionMail`, which render the content and sign the links.
- Link parsing (UTM, broken links) uses a regex over `<a href>`/`<img src>` instead of DOMDocument.
- The hourly schedule runs the job directly (PHP schedules the command that queues it).
- `SendScheduled` reports a newsletter it can't send and goes on with the others.
- `SendUnsubscribeLink` is a `*bool`: nil on create keeps the database default, `true`.
- With the subscribe form off, `GET /{prefix}/subscribe` falls through to the webview route (404).
- Translations are built in (`en`, `pt_BR`), chosen by `NEWSLETTER_LOCALE`.

## Testing

```bash
go test ./...
```

## License

The MIT License (MIT). See [LICENSE](LICENSE.md).
