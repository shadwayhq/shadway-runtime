package discovery

import (
	"context"
	"encoding/base64"
	"net/url"
	"strings"
)

// FullMessage is one received email as a person reads it: its plain text
// and, when the sender wrote HTML, that HTML with its inline images (a
// signature's logo, a pasted screenshot) embedded as data URIs, so it
// renders without another call to the mailbox.
type FullMessage struct {
	Text string
	HTML string
}

// Inline images are embedded only up to these sizes. A signature logo is a
// few kilobytes; anything past the caps keeps its cid: reference and simply
// doesn't show, rather than bloating every stored email.
const (
	inlineImageMax = 512 << 10
	inlineTotalMax = 2 << 20
	inlineCountMax = 10
)

type inlineImage struct {
	contentID string
	mediaType string
	data      []byte
}

// Full returns one message's text and HTML with its inline images.
func (g *ComposioGmail) Full(ctx context.Context, id string) (FullMessage, error) {
	var gm gmailMessage
	endpoint := "/messages/" + url.PathEscape(id)
	if err := g.get(ctx, endpoint, map[string]string{"format": "full"}, &gm); err != nil {
		return FullMessage{}, err
	}
	var out FullMessage
	var images []inlineImage
	total := 0
	var walk func(p gmailPart)
	walk = func(p gmailPart) {
		switch {
		case strings.HasPrefix(p.MimeType, "multipart/"):
			for _, c := range p.Parts {
				walk(c)
			}
		case strings.HasPrefix(p.MimeType, "text/plain") && out.Text == "":
			out.Text = decodeGmail(p.Body.Data)
		case strings.HasPrefix(p.MimeType, "text/html") && out.HTML == "":
			out.HTML = decodeGmail(p.Body.Data)
		case strings.HasPrefix(p.MimeType, "image/"):
			cid := contentID(p)
			if cid == "" || len(images) >= inlineCountMax || p.Body.Size > inlineImageMax || total+p.Body.Size > inlineTotalMax {
				return
			}
			data := p.Body.Data
			if data == "" && p.Body.AttachmentID != "" {
				var att struct {
					Data string `json:"data"`
				}
				// One image that won't load leaves the rest of the email intact.
				if err := g.get(ctx, endpoint+"/attachments/"+url.PathEscape(p.Body.AttachmentID), nil, &att); err != nil {
					return
				}
				data = att.Data
			}
			b, err := base64.URLEncoding.DecodeString(padBase64(data))
			if err != nil || len(b) == 0 || len(b) > inlineImageMax {
				return
			}
			total += len(b)
			images = append(images, inlineImage{contentID: cid, mediaType: p.MimeType, data: b})
		}
	}
	walk(gm.Payload)
	out.HTML = embedInline(out.HTML, images)
	return out, nil
}

// Full returns one message's body and its inline images. Graph gives the
// body in one type, HTML for nearly all mail people write.
func (o *ComposioOutlook) Full(ctx context.Context, id string) (FullMessage, error) {
	endpoint := graphAPI + "/messages/" + url.PathEscape(id)
	var msg struct {
		Body struct {
			ContentType string `json:"contentType"`
			Content     string `json:"content"`
		} `json:"body"`
		HasAttachments bool `json:"hasAttachments"`
	}
	if err := o.proxy().get(ctx, endpoint, map[string]string{"$select": "body,hasAttachments"}, nil, &msg); err != nil {
		return FullMessage{}, err
	}
	if !strings.EqualFold(msg.Body.ContentType, "html") {
		return FullMessage{Text: msg.Body.Content}, nil
	}
	out := FullMessage{HTML: msg.Body.Content}
	if !msg.HasAttachments && !strings.Contains(out.HTML, "cid:") {
		return out, nil
	}
	var atts struct {
		Value []struct {
			ContentID    string `json:"contentId"`
			ContentType  string `json:"contentType"`
			ContentBytes string `json:"contentBytes"`
			Size         int    `json:"size"`
			IsInline     bool   `json:"isInline"`
		} `json:"value"`
	}
	// A failed attachment read leaves the HTML without its images, which is
	// still the email.
	if err := o.proxy().get(ctx, endpoint+"/attachments", nil, nil, &atts); err != nil {
		return out, nil
	}
	var images []inlineImage
	total := 0
	for _, a := range atts.Value {
		cid := strings.Trim(a.ContentID, "<> ")
		if !a.IsInline || cid == "" || !strings.HasPrefix(a.ContentType, "image/") || len(images) >= inlineCountMax {
			continue
		}
		b, err := base64.StdEncoding.DecodeString(a.ContentBytes)
		if err != nil || len(b) == 0 || len(b) > inlineImageMax || total+len(b) > inlineTotalMax {
			continue
		}
		total += len(b)
		images = append(images, inlineImage{contentID: cid, mediaType: a.ContentType, data: b})
	}
	out.HTML = embedInline(out.HTML, images)
	return out, nil
}

func decodeGmail(data string) string {
	b, err := base64.URLEncoding.DecodeString(padBase64(data))
	if err != nil {
		return ""
	}
	return string(b)
}

func contentID(p gmailPart) string {
	for _, h := range p.Headers {
		if strings.EqualFold(h.Name, "Content-ID") || strings.EqualFold(h.Name, "X-Attachment-Id") {
			return strings.Trim(h.Value, "<> ")
		}
	}
	return ""
}

// embedInline points each cid: reference at its image's bytes.
func embedInline(html string, images []inlineImage) string {
	if html == "" || len(images) == 0 {
		return html
	}
	pairs := make([]string, 0, 2*len(images))
	for _, img := range images {
		uri := "data:" + strings.SplitN(img.mediaType, ";", 2)[0] + ";base64," + base64.StdEncoding.EncodeToString(img.data)
		pairs = append(pairs, "cid:"+img.contentID, uri)
	}
	return strings.NewReplacer(pairs...).Replace(html)
}
