package newsletter

import "strings"

// Messages are the package texts of one locale (the PHP package's lang files).
type Messages struct {
	Subscribed, SubscribeTitle, SubscribeEmailLabel, SubscribeButton                string
	ConfirmSubject, ConfirmHeading, ConfirmBody, ConfirmButton                      string
	ConfirmedTitle, ConfirmedBody, UnsubscribedTitle, UnsubscribedBody, Unsubscribe string
	StatusDraft, StatusScheduled, StatusSending, StatusSent                         string
	RecipientSent, RecipientFailed, ContentRichText, ContentMarkdown, ContentHTML   string
}

// Locales are the bundled texts by locale.
var Locales = map[string]Messages{
	"en": {
		Subscribed:          "Thank you! Please check your inbox to confirm your subscription.",
		SubscribeTitle:      "Subscribe to our newsletter",
		SubscribeEmailLabel: "Email address",
		SubscribeButton:     "Subscribe",
		ConfirmSubject:      "Confirm your subscription",
		ConfirmHeading:      "Confirm your subscription",
		ConfirmBody:         "Please confirm that you would like to receive emails from us by clicking the button below.",
		ConfirmButton:       "Confirm Subscription",
		ConfirmedTitle:      "Subscription Confirmed",
		ConfirmedBody:       "Your subscription has been confirmed. Thank you!",
		UnsubscribedTitle:   "Unsubscribed",
		UnsubscribedBody:    "You have been unsubscribed and will no longer receive emails from this list.",
		Unsubscribe:         "Unsubscribe",
		StatusDraft:         "Draft",
		StatusScheduled:     "Scheduled",
		StatusSending:       "Sending",
		StatusSent:          "Sent",
		RecipientSent:       "Sent",
		RecipientFailed:     "Failed",
		ContentRichText:     "Rich Text",
		ContentMarkdown:     "Markdown",
		ContentHTML:         "HTML",
	},
	"pt_BR": {
		Subscribed:          "Obrigado! Verifique sua caixa de entrada para confirmar sua inscrição.",
		SubscribeTitle:      "Inscreva-se em nossa newsletter",
		SubscribeEmailLabel: "Endereço de e-mail",
		SubscribeButton:     "Inscrever-se",
		ConfirmSubject:      "Confirme sua inscrição",
		ConfirmHeading:      "Confirme sua inscrição",
		ConfirmBody:         "Confirme que deseja receber nossos e-mails clicando no botão abaixo.",
		ConfirmButton:       "Confirmar Inscrição",
		ConfirmedTitle:      "Inscrição Confirmada",
		ConfirmedBody:       "Sua inscrição foi confirmada. Obrigado!",
		UnsubscribedTitle:   "Inscrição Cancelada",
		UnsubscribedBody:    "Você foi removido desta lista e não receberá mais nossos e-mails.",
		Unsubscribe:         "Cancelar inscrição",
		StatusDraft:         "Rascunho",
		StatusScheduled:     "Agendada",
		StatusSending:       "Enviando",
		StatusSent:          "Enviada",
		RecipientSent:       "Enviado",
		RecipientFailed:     "Falhou",
		ContentRichText:     "Texto Rico",
		ContentMarkdown:     "Markdown",
		ContentHTML:         "HTML",
	},
}

// Translate returns the texts of locale (pt-BR, pt_BR and pt_br alike), falling back to en.
func Translate(locale string) Messages {
	locale = strings.ReplaceAll(locale, "-", "_")
	for code, m := range Locales {
		if strings.EqualFold(code, locale) {
			return m
		}
	}
	return Locales["en"]
}
