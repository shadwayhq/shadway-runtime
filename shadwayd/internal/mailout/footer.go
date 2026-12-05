package mailout

import (
	"context"
	"errors"
	"html"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// consumerDomains are mail providers anyone can sign up to, so sharing one
// with the sender says nothing about being in the same company.
var consumerDomains = []string{
	"gmail.com", "googlemail.com", "outlook.com", "hotmail.com", "live.com", "msn.com",
	"yahoo.com", "icloud.com", "me.com", "aol.com", "proton.me", "protonmail.com",
}

// footer is what goes under every email a job sends: the job owner's
// signature, and, when anyone outside the workspace gets it and the workspace
// hasn't turned it off, a line saying an AI wrote it. It is added at send
// time so the model cannot leave it out.
type footer struct {
	name    string
	title   string
	org     string
	phone   string
	aiLine  string
	replies bool
}

// footerFor builds the footer for an email from the job owner's profile.
func (o *Outbox) footerFor(ctx context.Context, e storage.JobEmail, ownerID string) (footer, error) {
	org, err := o.store.GetOrganization(ctx, e.OrgID)
	if err != nil {
		return footer{}, err
	}
	f := footer{org: org.Name, replies: e.SenderKind == storage.EmailSenderMailbox}
	if ownerID != "" {
		actor, err := o.store.GetActor(ctx, ownerID, e.OrgID, e.Mode)
		if err != nil && !errors.Is(err, storage.ErrNotFound) {
			return footer{}, err
		}
		// Actors made before names were read from sign-in carry the sign-in
		// provider's user id; that is no name to sign with.
		if !strings.HasPrefix(actor.DisplayName, "user_") {
			f.name = actor.DisplayName
		}
		sig, err := o.store.GetPersonSignature(ctx, ownerID)
		if err != nil {
			return footer{}, err
		}
		f.title, f.phone = sig.Title, sig.Phone
	}
	set, err := o.store.GetEmailSettings(ctx, e.OrgID, e.Mode)
	if err != nil {
		return footer{}, err
	}
	if !set.AILine {
		return f, nil
	}
	outside, err := o.anyOutside(ctx, e)
	if err != nil {
		return footer{}, err
	}
	if outside {
		f.aiLine = aiLine(f)
	}
	return f, nil
}

// aiLine says who wrote the email, so the other person always knows they are
// writing to an AI.
func aiLine(f footer) string {
	who := "Shadway, an AI assistant,"
	if f.org != "" {
		who = "Shadway, " + f.org + "’s AI assistant,"
	}
	first := firstName(f.name)
	if first == "" {
		return "Written and sent by " + strings.TrimSuffix(who, ",") + "."
	}
	line := "Written and sent by " + who + " for " + first + "."
	if f.replies {
		line += " Replies go to " + first + "."
	}
	return line
}

// lines are the footer's lines, top to bottom.
func (f footer) lines() []string {
	var out []string
	if f.name != "" {
		out = append(out, f.name)
	}
	switch {
	case f.title != "" && f.org != "":
		out = append(out, f.title+", "+f.org)
	case f.title != "":
		out = append(out, f.title)
	}
	if f.phone != "" {
		out = append(out, f.phone)
	}
	if f.aiLine != "" {
		if len(out) > 0 {
			out = append(out, "")
		}
		out = append(out, f.aiLine)
	}
	return out
}

// apply adds the footer under a body, in the body's own format.
func (f footer) apply(body string, isHTML bool) string {
	lines := f.lines()
	if len(lines) == 0 {
		return body
	}
	if !isHTML {
		return strings.TrimRight(body, "\n") + "\n\n" + strings.Join(lines, "\n")
	}
	escaped := make([]string, len(lines))
	for i, l := range lines {
		escaped[i] = html.EscapeString(l)
	}
	return body + `<br><br><div style="color:#555">` + strings.Join(escaped, "<br>") + `</div>`
}

// anyOutside reports whether any recipient is outside the workspace: not at
// a domain it sends from or claims.
func (o *Outbox) anyOutside(ctx context.Context, e storage.JobEmail) (bool, error) {
	domains, err := o.store.ClaimedEmailDomains(ctx, e.OrgID, e.Mode)
	if err != nil {
		return false, err
	}
	if d := domainOf(e.FromAddress); d != "" && !slices.Contains(consumerDomains, d) && e.SenderKind == storage.EmailSenderMailbox {
		domains = append(domains, d)
	}
	for _, list := range [][]string{e.Recipients, e.Cc} {
		for _, r := range list {
			if !slices.Contains(domains, domainOf(bareAddress(r))) {
				return true, nil
			}
		}
	}
	return false, nil
}

func domainOf(addr string) string {
	_, d, ok := strings.Cut(strings.ToLower(addr), "@")
	if !ok {
		return ""
	}
	return d
}

func firstName(name string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(name), " ")
	return first
}

// FooterLines are the lines added under an email's body when it leaves.
func (o *Outbox) FooterLines(ctx context.Context, e storage.JobEmail) ([]string, error) {
	if e.Direction != storage.EmailOut {
		return nil, nil
	}
	tm, err := o.store.LoadMandateForTask(ctx, e.TaskID)
	if err != nil {
		return nil, err
	}
	f, err := o.footerFor(ctx, e, tm.CreatedBy)
	if err != nil {
		return nil, err
	}
	return f.lines(), nil
}

// SignatureLines are the lines a person's signature adds, without the AI
// line, for their profile's preview.
func SignatureLines(name, title, org, phone string) []string {
	return footer{name: name, title: title, org: org, phone: phone}.lines()
}
