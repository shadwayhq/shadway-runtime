package discovery

import "strings"

// personalDomains are public mail services. An address on one of them says
// nothing about where the person works, so the run never reads it as a
// company website and never offers a domain-wide workspace for it.
var personalDomains = map[string]bool{
	"gmail.com": true, "googlemail.com": true, "outlook.com": true, "hotmail.com": true, "hotmail.co.uk": true,
	"live.com": true, "msn.com": true, "yahoo.com": true, "yahoo.co.uk": true, "ymail.com": true, "rocketmail.com": true,
	"icloud.com": true, "me.com": true, "mac.com": true, "aol.com": true, "proton.me": true, "protonmail.com": true,
	"pm.me": true, "gmx.com": true, "gmx.de": true, "gmx.net": true, "web.de": true, "mail.com": true, "zoho.com": true,
	"yandex.com": true, "yandex.ru": true, "mail.ru": true, "qq.com": true, "163.com": true, "126.com": true,
	"fastmail.com": true, "hey.com": true, "tutanota.com": true, "comcast.net": true, "verizon.net": true,
	"att.net": true, "btinternet.com": true, "sky.com": true, "orange.fr": true, "free.fr": true, "libero.it": true,
	"t-online.de": true, "naver.com": true, "hanmail.net": true, "rediffmail.com": true, "seznam.cz": true,
}

// IsPersonalDomain reports whether domain is a public mail service.
func IsPersonalDomain(domain string) bool {
	return personalDomains[strings.ToLower(strings.TrimSpace(domain))]
}

// domainOf returns the lowercased domain of an address, or "".
func domainOf(address string) string {
	at := strings.LastIndexByte(address, '@')
	if at < 0 || at == len(address)-1 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(address[at+1:]))
}

// toolDomains send mail on behalf of services, never people. Mail from them
// is a notification even when it is addressed to the person by name.
var toolDomains = []string{
	"mailchimpapp.net", "mcsv.net", "mcdlv.net", "sendgrid.net", "amazonses.com", "mandrillapp.com",
	"hubspotemail.net", "hubspot.com", "intercom-mail.com", "intercom.io", "customer.io", "sparkpostmail.com",
	"mailgun.org", "postmarkapp.com", "klaviyomail.com", "substack.com", "beehiiv.com", "convertkit-mail.com",
	"github.com", "gitlab.com", "atlassian.net", "atlassian.com", "slack.com", "notion.so", "linear.app",
	"asana.com", "trello.com", "monday.com", "zoom.us", "calendly.com", "docusign.net", "docusign.com",
	"figma.com", "canva.com", "dropbox.com", "box.com", "stripe.com", "paypal.com", "shopify.com",
	"linkedin.com", "facebookmail.com", "twitter.com", "x.com", "medium.com", "quora.com", "youtube.com",
	"accounts.google.com", "calendar.google.com", "docs.google.com", "drive.google.com", "bounces.google.com",
	"microsoft.com", "microsoftonline.com", "apple.com", "amazon.com", "uber.com", "lyft.com", "doordash.com",
	"airbnb.com", "booking.com", "expedia.com", "newegg.com", "ebay.com", "etsy.com", "wix.com", "squarespace.com",
}

func isToolDomain(domain string) bool {
	for _, d := range toolDomains {
		if domain == d || strings.HasSuffix(domain, "."+d) {
			return true
		}
	}
	return false
}

// automatedLocalParts are mailbox names that belong to systems, not people.
var automatedLocalParts = []string{
	"noreply", "no-reply", "no_reply", "donotreply", "do-not-reply", "notifications", "notification", "notify",
	"alerts", "alert", "mailer-daemon", "postmaster", "bounce", "bounces", "newsletter", "newsletters", "news",
	"marketing", "promo", "promotions", "offers", "deals", "receipts", "receipt", "orders", "order", "billing",
	"invoice", "invoices", "automated", "auto", "system", "updates", "digest", "calendar-notification", "account",
	"accounts", "security", "verify", "verification", "reminders", "feedback", "survey", "comments", "drive-shares",
}

func isAutomatedAddress(address string) bool {
	at := strings.LastIndexByte(address, '@')
	if at <= 0 {
		return true
	}
	local := strings.ToLower(address[:at])
	for _, p := range automatedLocalParts {
		if local == p || strings.HasPrefix(local, p+"+") || strings.HasPrefix(local, p+".") || strings.HasPrefix(local, p+"-") {
			return true
		}
	}
	return isToolDomain(domainOf(address))
}
