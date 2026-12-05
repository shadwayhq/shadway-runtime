package discovery

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PagedMail is a mailbox whose list call returns whole messages a page at a
// time, as Microsoft Graph does, so the reader needs no per-message fetch.
type PagedMail interface {
	Reader
	// Page returns messages received since the given time, newest first, and
	// the cursor for the next page ("" at the end). It leaves out junk and
	// deleted mail.
	Page(ctx context.Context, since time.Time, cursor string) ([]Message, string, error)
	// SentTexts returns the plain-text bodies of the person's last few sent
	// emails, which is only where their signature is read from.
	SentTexts(ctx context.Context, n int) ([]string, error)
}

// ComposioOutlook reads an Outlook mailbox connected through Composio, by
// calling Microsoft Graph through Composio's proxy.
type ComposioOutlook struct {
	APIKey             string
	BaseURL            string
	ConnectedAccountID string
	HTTP               *http.Client

	once    sync.Once
	folders map[string]string
	headers bool
}

const graphAPI = "https://graph.microsoft.com/v1.0/me"

// graphFields are what the reader asks for. internetMessageHeaders carries
// the List-Unsubscribe and Auto-Submitted markers that tell a system's mail
// from a person's; it is dropped if a tenant refuses it.
const graphFields = "id,conversationId,subject,from,toRecipients,ccRecipients,receivedDateTime,sentDateTime,bodyPreview,parentFolderId"

func (o *ComposioOutlook) proxy() composioProxy {
	return composioProxy{APIKey: o.APIKey, BaseURL: o.BaseURL, ConnectedAccountID: o.ConnectedAccountID, HTTP: o.HTTP}
}

func (o *ComposioOutlook) Address(ctx context.Context) (string, error) {
	var me struct {
		Mail              string `json:"mail"`
		UserPrincipalName string `json:"userPrincipalName"`
	}
	if err := o.proxy().get(ctx, graphAPI, map[string]string{"$select": "mail,userPrincipalName"}, nil, &me); err != nil {
		return "", err
	}
	address := me.Mail
	if address == "" {
		address = me.UserPrincipalName
	}
	return strings.ToLower(address), nil
}

// wellKnownFolders resolves the folders the reader treats specially. A
// folder that cannot be resolved is simply not treated specially.
func (o *ComposioOutlook) wellKnownFolders(ctx context.Context) map[string]string {
	o.once.Do(func() {
		o.folders = map[string]string{}
		o.headers = true
		for _, name := range []string{"sentitems", "junkemail", "deleteditems"} {
			var folder struct {
				ID string `json:"id"`
			}
			if err := o.proxy().get(ctx, graphAPI+"/mailFolders/"+name, map[string]string{"$select": "id"}, nil, &folder); err == nil && folder.ID != "" {
				o.folders[folder.ID] = name
			}
		}
	})
	return o.folders
}

type graphRecipient struct {
	EmailAddress struct {
		Name    string `json:"name"`
		Address string `json:"address"`
	} `json:"emailAddress"`
}

func (r graphRecipient) address() Address {
	return Address{Name: strings.TrimSpace(r.EmailAddress.Name), Email: strings.ToLower(strings.TrimSpace(r.EmailAddress.Address))}
}

type graphMessage struct {
	ID               string           `json:"id"`
	ConversationID   string           `json:"conversationId"`
	Subject          string           `json:"subject"`
	From             *graphRecipient  `json:"from"`
	To               []graphRecipient `json:"toRecipients"`
	Cc               []graphRecipient `json:"ccRecipients"`
	ReceivedDateTime time.Time        `json:"receivedDateTime"`
	SentDateTime     time.Time        `json:"sentDateTime"`
	BodyPreview      string           `json:"bodyPreview"`
	ParentFolderID   string           `json:"parentFolderId"`
	Headers          []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"internetMessageHeaders"`
}

func (o *ComposioOutlook) Page(ctx context.Context, since time.Time, cursor string) ([]Message, string, error) {
	folders := o.wellKnownFolders(ctx)
	var page struct {
		Value    []graphMessage `json:"value"`
		NextLink string         `json:"@odata.nextLink"`
	}
	var err error
	if cursor != "" {
		// Graph's next link carries the whole query.
		err = o.proxy().get(ctx, cursor, nil, nil, &page)
	} else {
		query := func(withHeaders bool) map[string]string {
			fields := graphFields
			if withHeaders {
				fields += ",internetMessageHeaders"
			}
			return map[string]string{
				"$select":  fields,
				"$filter":  "receivedDateTime ge " + since.UTC().Format(time.RFC3339),
				"$orderby": "receivedDateTime desc",
				"$top":     "100",
			}
		}
		err = o.proxy().get(ctx, graphAPI+"/messages", query(o.headers), nil, &page)
		if errors.Is(err, errMailBadRequest) && o.headers {
			o.headers = false
			err = o.proxy().get(ctx, graphAPI+"/messages", query(false), nil, &page)
		}
	}
	if err != nil {
		return nil, "", err
	}
	out := make([]Message, 0, len(page.Value))
	for _, gm := range page.Value {
		folder := folders[gm.ParentFolderID]
		if folder == "junkemail" || folder == "deleteditems" {
			continue
		}
		m := Message{ID: gm.ID, ThreadID: gm.ConversationID, Subject: strings.TrimSpace(gm.Subject), Snippet: gm.BodyPreview, Date: gm.ReceivedDateTime}
		if gm.From != nil {
			m.From = gm.From.address()
		}
		for _, r := range gm.To {
			m.To = append(m.To, r.address())
		}
		for _, r := range gm.Cc {
			m.Cc = append(m.Cc, r.address())
		}
		if folder == "sentitems" {
			m.Labels = []string{"SENT"}
			if !gm.SentDateTime.IsZero() {
				m.Date = gm.SentDateTime
			}
		}
		for _, h := range gm.Headers {
			switch strings.ToLower(h.Name) {
			case "list-unsubscribe":
				m.ListUnsubscribe = true
			case "list-id":
				m.ListID = true
			case "precedence":
				m.Precedence = strings.ToLower(strings.TrimSpace(h.Value))
			case "auto-submitted":
				m.AutoSubmitted = strings.ToLower(strings.TrimSpace(h.Value))
			}
		}
		out = append(out, m)
	}
	return out, page.NextLink, nil
}

func (o *ComposioOutlook) SentTexts(ctx context.Context, n int) ([]string, error) {
	var page struct {
		Value []struct {
			Body struct {
				Content string `json:"content"`
			} `json:"body"`
		} `json:"value"`
	}
	query := map[string]string{"$select": "body", "$top": strconv.Itoa(n), "$orderby": "sentDateTime desc"}
	headers := map[string]string{"Prefer": `outlook.body-content-type="text"`}
	if err := o.proxy().get(ctx, graphAPI+"/mailFolders/sentitems/messages", query, headers, &page); err != nil {
		return nil, err
	}
	texts := make([]string, 0, len(page.Value))
	for _, m := range page.Value {
		texts = append(texts, m.Body.Content)
	}
	return texts, nil
}
