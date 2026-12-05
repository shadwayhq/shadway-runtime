package handlers

import (
	"context"
	"errors"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) ListEmails(ctx context.Context, req gen.ListEmailsRequestObject) (gen.ListEmailsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	page, err := s.emails.List(ctx, p.OrgID, p.Mode, req.Params.Mandate, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		return nil, emailError(err)
	}
	data := make([]gen.Email, len(page.Emails))
	for i, e := range page.Emails {
		data[i] = emailView(e, p.Mode)
	}
	return gen.ListEmails200JSONResponse{EmailListResponseJSONResponse: gen.EmailListResponseJSONResponse{
		Body: gen.EmailList{Object: gen.EmailListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

func (s *Server) GetEmail(ctx context.Context, req gen.GetEmailRequestObject) (gen.GetEmailResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	d, err := s.emails.Get(ctx, p.OrgID, p.Mode, req.EmailId)
	if err != nil {
		return nil, emailError(err)
	}
	return gen.GetEmail200JSONResponse{EmailDetailResponseJSONResponse: gen.EmailDetailResponseJSONResponse{Body: emailDetailView(d, p.Mode)}}, nil
}

func (s *Server) UpdateEmail(ctx context.Context, req gen.UpdateEmailRequestObject) (gen.UpdateEmailResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil || (req.Body.Subject == nil && req.Body.Body == nil) {
		return nil, apierror.New(apierror.CodeInvalidParameter, "Send a new subject or body.")
	}
	d, err := s.emails.Update(ctx, p.OrgID, p.Mode, req.EmailId, p.ActorID, req.Body.Subject, req.Body.Body)
	if err != nil {
		return nil, emailError(err)
	}
	return gen.UpdateEmail200JSONResponse{EmailDetailResponseJSONResponse: gen.EmailDetailResponseJSONResponse{Body: emailDetailView(d, p.Mode)}}, nil
}

func (s *Server) StopEmail(ctx context.Context, req gen.StopEmailRequestObject) (gen.StopEmailResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	d, err := s.emails.Stop(ctx, p.OrgID, p.Mode, req.EmailId, p.ActorID)
	if err != nil {
		return nil, emailError(err)
	}
	return gen.StopEmail200JSONResponse{EmailDetailResponseJSONResponse: gen.EmailDetailResponseJSONResponse{Body: emailDetailView(d, p.Mode)}}, nil
}

func (s *Server) GetEmailBatch(ctx context.Context, req gen.GetEmailBatchRequestObject) (gen.GetEmailBatchResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	b, err := s.emails.Batch(ctx, p.OrgID, p.Mode, req.BatchId)
	if err != nil {
		return nil, emailError(err)
	}
	return gen.GetEmailBatch200JSONResponse{EmailBatchResponseJSONResponse: gen.EmailBatchResponseJSONResponse{Body: emailBatchView(b, p.Mode)}}, nil
}

func (s *Server) StopEmailBatch(ctx context.Context, req gen.StopEmailBatchRequestObject) (gen.StopEmailBatchResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	b, err := s.emails.StopBatch(ctx, p.OrgID, p.Mode, req.BatchId, p.ActorID)
	if err != nil {
		return nil, emailError(err)
	}
	return gen.StopEmailBatch200JSONResponse{EmailBatchResponseJSONResponse: gen.EmailBatchResponseJSONResponse{Body: emailBatchView(b, p.Mode)}}, nil
}

func (s *Server) GetEmailSettings(ctx context.Context, _ gen.GetEmailSettingsRequestObject) (gen.GetEmailSettingsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	v, err := s.emails.Settings(ctx, p.OrgID, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetEmailSettings200JSONResponse{EmailSettingsResponseJSONResponse: gen.EmailSettingsResponseJSONResponse{Body: emailSettingsView(v, p.Mode)}}, nil
}

func (s *Server) UpdateEmailSettings(ctx context.Context, req gen.UpdateEmailSettingsRequestObject) (gen.UpdateEmailSettingsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "change how email works"); err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeInvalidParameter, "Send at least one setting to change.")
	}
	change := service.EmailSettingsChange{HoldSeconds: req.Body.HoldSeconds, DailyLimit: req.Body.DailyLimit, AILine: req.Body.AiLine}
	if a := req.Body.Audience; a != nil {
		v := string(*a)
		change.Audience = &v
	}
	if h := req.Body.SendingHours; h != nil {
		start, err := clockMinutes(h.Start)
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidParameter, "Use HH:MM for the start time.").WithParam("sending_hours.start")
		}
		end, err := clockMinutes(h.End)
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidParameter, "Use HH:MM for the end time.").WithParam("sending_hours.end")
		}
		mask := 0
		for _, d := range h.Days {
			for i, w := range weekdays {
				if d == w {
					mask |= 1 << i
				}
			}
		}
		change.HoursStart, change.HoursEnd, change.Weekdays = &start, &end, &mask
	}
	v, err := s.emails.UpdateSettings(ctx, p.OrgID, p.Mode, p.ActorID, change)
	if err != nil {
		return nil, emailError(err)
	}
	return gen.UpdateEmailSettings200JSONResponse{EmailSettingsResponseJSONResponse: gen.EmailSettingsResponseJSONResponse{Body: emailSettingsView(v, p.Mode)}}, nil
}

func (s *Server) ListEmailSenders(ctx context.Context, _ gen.ListEmailSendersRequestObject) (gen.ListEmailSendersResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	senders, err := s.emails.Senders(ctx, p.OrgID, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	data := make([]gen.EmailSender, len(senders))
	for i, snd := range senders {
		data[i] = emailSenderView(snd)
	}
	return gen.ListEmailSenders200JSONResponse{EmailSenderListResponseJSONResponse: gen.EmailSenderListResponseJSONResponse{
		Body: gen.EmailSenderList{Object: gen.EmailSenderListObjectList, Data: data},
	}}, nil
}

func (s *Server) CreateEmailDomain(ctx context.Context, req gen.CreateEmailDomainRequestObject) (gen.CreateEmailDomainResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := requireWorkspaceAdmin(p, "add a sending domain"); err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeMissingParameter, "An address is required.").WithParam("address")
	}
	key := ""
	if req.Params.IdempotencyKey != nil {
		key = *req.Params.IdempotencyKey
	}
	if key == "" {
		key = strings.ToLower(string(req.Body.Address))
	}
	snd, err := s.emails.CreateDomain(ctx, p.OrgID, p.Mode, key, string(req.Body.Address), derefStr(req.Body.Name))
	if err != nil {
		return nil, emailError(err)
	}
	return gen.CreateEmailDomain200JSONResponse{EmailSenderResponseJSONResponse: gen.EmailSenderResponseJSONResponse{Body: emailSenderView(snd)}}, nil
}

func (s *Server) VerifyEmailDomain(ctx context.Context, req gen.VerifyEmailDomainRequestObject) (gen.VerifyEmailDomainResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	snd, err := s.emails.VerifyDomain(ctx, p.OrgID, p.Mode, req.SenderId)
	if err != nil {
		return nil, emailError(err)
	}
	return gen.VerifyEmailDomain200JSONResponse{EmailSenderResponseJSONResponse: gen.EmailSenderResponseJSONResponse{Body: emailSenderView(snd)}}, nil
}

func (s *Server) ListEmailSuppressions(ctx context.Context, _ gen.ListEmailSuppressionsRequestObject) (gen.ListEmailSuppressionsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.emails.Suppressions(ctx, p.OrgID, p.Mode)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	data := make([]gen.EmailSuppression, len(rows))
	for i, r := range rows {
		data[i] = suppressionView(r)
	}
	return gen.ListEmailSuppressions200JSONResponse{EmailSuppressionListResponseJSONResponse: gen.EmailSuppressionListResponseJSONResponse{
		Body: gen.EmailSuppressionList{Object: gen.EmailSuppressionListObjectList, Data: data},
	}}, nil
}

func (s *Server) AddEmailSuppression(ctx context.Context, req gen.AddEmailSuppressionRequestObject) (gen.AddEmailSuppressionResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeMissingParameter, "An address is required.").WithParam("address")
	}
	r, err := s.emails.Suppress(ctx, p.OrgID, p.Mode, p.ActorID, string(req.Body.Address))
	if err != nil {
		return nil, emailError(err)
	}
	return gen.AddEmailSuppression200JSONResponse{EmailSuppressionResponseJSONResponse: gen.EmailSuppressionResponseJSONResponse{
		Body: suppressionView(r),
	}}, nil
}

func (s *Server) RemoveEmailSuppression(ctx context.Context, req gen.RemoveEmailSuppressionRequestObject) (gen.RemoveEmailSuppressionResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeMissingParameter, "An address is required.").WithParam("address")
	}
	addr, err := s.emails.Unsuppress(ctx, p.OrgID, p.Mode, string(req.Body.Address))
	if err != nil {
		return nil, emailError(err)
	}
	return gen.RemoveEmailSuppression200JSONResponse{EmailSuppressionResponseJSONResponse: gen.EmailSuppressionResponseJSONResponse{
		Body: gen.EmailSuppression{Object: gen.EmailSuppressionObjectEmailSuppression, Address: addr},
	}}, nil
}

func (s *Server) GetMySignature(ctx context.Context, _ gen.GetMySignatureRequestObject) (gen.GetMySignatureResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	v, err := s.emails.Signature(ctx, p.OrgID, p.Mode, p.ActorID)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.GetMySignature200JSONResponse{SignatureResponseJSONResponse: gen.SignatureResponseJSONResponse{Body: signatureView(v)}}, nil
}

func (s *Server) UpdateMySignature(ctx context.Context, req gen.UpdateMySignatureRequestObject) (gen.UpdateMySignatureResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeMissingParameter, "Send a title and phone number.")
	}
	v, err := s.emails.UpdateSignature(ctx, p.OrgID, p.Mode, p.ActorID, req.Body.Title, req.Body.Phone)
	if err != nil {
		return nil, apierror.Internal(err)
	}
	return gen.UpdateMySignature200JSONResponse{SignatureResponseJSONResponse: gen.SignatureResponseJSONResponse{Body: signatureView(v)}}, nil
}

func emailError(err error) error {
	switch {
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such email.")
	case errors.Is(err, service.ErrInvalidCursor):
		return apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
	case errors.Is(err, service.ErrEmailNotWaiting):
		return apierror.New(apierror.CodeInvalidState, "This email already left, so it can't be changed or stopped.")
	case errors.Is(err, service.ErrEmailSettingsInvalid):
		msg := strings.TrimPrefix(err.Error(), service.ErrEmailSettingsInvalid.Error()+": ")
		return apierror.New(apierror.CodeInvalidParameter, strings.ToUpper(msg[:1])+msg[1:]+".")
	case errors.Is(err, service.ErrEmailAddressInvalid):
		return apierror.New(apierror.CodeInvalidParameter, "That isn't an email address Shadway can use.").WithParam("address")
	case errors.Is(err, service.ErrEmailDomainsUnavailable):
		return apierror.New(apierror.CodeCapabilityUnavailable, "Sending from your own domain isn't set up on this deployment.")
	}
	return apierror.Internal(err)
}

func emailView(v service.EmailView, mode string) gen.Email {
	e := v.Email
	out := gen.Email{
		Object: gen.EmailObjectEmail, Id: e.ID, Mandate: e.MandateID, Direction: gen.EmailDirection(e.Direction),
		Status: gen.EmailStatus(e.Status), Sender: gen.EmailVia(viaOf(e.SenderKind)), From: e.FromAddress,
		To: nonNil(e.Recipients), Cc: nonNil(e.Cc), Subject: e.Subject, SendAt: e.SendAt, SentAt: e.SentAt,
		DeliveredAt: e.DeliveredAt, Edited: e.EditedAt != nil, Body: v.Body, BodyHtml: e.BodyHTML,
		CreatedAt: e.CreatedAt.UTC(), Livemode: mode == "live", Attachments: []gen.EmailAttachment{},
	}
	if e.BatchID != "" {
		out.Batch = &e.BatchID
	}
	if e.FromName != "" {
		out.FromName = &e.FromName
	}
	if e.ThreadID != "" {
		out.Thread = &e.ThreadID
	}
	if e.Error != "" {
		out.Error = &e.Error
	}
	if e.ReplyToEmailID != "" {
		out.ReplyTo = &e.ReplyToEmailID
	}
	for _, a := range e.Attachments {
		out.Attachments = append(out.Attachments, gen.EmailAttachment{Name: a.Name, MediaType: a.MediaType, SizeBytes: a.SizeBytes})
	}
	return out
}

func viaOf(kind string) string {
	if kind == storage.EmailSenderShadway {
		return "shadway"
	}
	return "inbox"
}

func emailDetailView(d service.EmailDetail, mode string) gen.EmailDetail {
	conv := make([]gen.Email, len(d.Conversation))
	for i, c := range d.Conversation {
		conv[i] = emailView(c, mode)
	}
	return gen.EmailDetail{
		Object: gen.EmailDetailObjectEmailDetail, Email: emailView(d.Email, mode), Conversation: conv, Footer: nonNil(d.Footer),
	}
}

func emailBatchView(b service.EmailBatch, mode string) gen.EmailBatch {
	emails := make([]gen.Email, len(b.Emails))
	for i, e := range b.Emails {
		emails[i] = emailView(service.EmailView{Email: e}, mode)
	}
	return gen.EmailBatch{
		Object: gen.EmailBatchObjectEmailBatch, Id: b.ID, Mandate: b.MandateID, Subject: b.Subject, From: b.From,
		StartedAt: b.StartedAt.UTC(), NextSendAt: b.NextSendAt, Emails: emails, Livemode: mode == "live",
		Counts: gen.EmailBatchCounts{
			Total: b.Total, Scheduled: b.Counts[storage.EmailStatusScheduled] + b.Counts[storage.EmailStatusSending],
			Sent: b.Counts[storage.EmailStatusSent], Delivered: b.Counts[storage.EmailStatusDelivered],
			Replied: b.Counts[storage.EmailStatusReplied], Bounced: b.Counts[storage.EmailStatusBounced] + b.Counts[storage.EmailStatusComplained],
			Failed: b.Counts[storage.EmailStatusFailed], Stopped: b.Counts[storage.EmailStatusStopped],
		},
	}
}

func emailSettingsView(v service.EmailSettingsView, mode string) gen.EmailSettings {
	st := v.Settings
	days := make([]gen.CallingHoursDays, 0, 7)
	for i, w := range weekdays {
		if st.Weekdays&(1<<i) != 0 {
			days = append(days, w)
		}
	}
	return gen.EmailSettings{
		Object: gen.EmailSettingsObjectEmailSettings, HoldSeconds: st.HoldSeconds, DailyLimit: st.DailyLimit,
		Audience:     gen.EmailSettingsAudience(st.Audience),
		AiLine:       st.AILine,
		SendingHours: gen.CallingHours{Start: clockString(st.HoursStart), End: clockString(st.HoursEnd), Days: days},
		Signatures: struct {
			People        int `json:"people"`
			WithSignature int `json:"with_signature"`
		}{People: v.People, WithSignature: v.WithSignature},
		Delivery: gen.EmailDelivery{
			Sent: v.Delivery.Sent, Delivered: v.Delivery.Delivered, Bounced: v.Delivery.Bounced,
			BouncedFixed: v.Delivery.BouncedFixed, Complained: v.Delivery.Complained,
		},
		UpdatedAt: st.UpdatedAt, Livemode: mode == "live",
	}
}

func emailSenderView(snd service.EmailSender) gen.EmailSender {
	out := gen.EmailSender{
		Object: gen.EmailSenderObjectEmailSender, Id: snd.ID, Address: snd.Address,
		Kind: gen.EmailSenderKind(snd.Kind), Provider: gen.EmailSenderProvider(providerOf(snd.Provider)),
		Status: gen.EmailSenderStatus(snd.Status), ConnectedAt: snd.ConnectedAt, UsedBy: gen.EmailSenderUsedBy(snd.UsedBy),
		Sent30d: snd.Stats.Sent, Replies30d: snd.Stats.Replied, Bounced30d: snd.Stats.Bounced, Today: snd.Stats.Today,
		DailyLimit: snd.DailyLimit, DnsRecords: []gen.EmailDNSRecord{},
	}
	if snd.Name != "" {
		out.Name = &snd.Name
	}
	if snd.ConnectedBy != "" {
		out.ConnectedBy = &snd.ConnectedBy
	}
	for _, r := range snd.DNSRecords {
		status := gen.EmailDNSRecordStatus("not_found")
		if r.Found {
			status = "found"
		}
		out.DnsRecords = append(out.DnsRecords, gen.EmailDNSRecord{Type: r.Type, Name: r.Name, Value: r.Value, Status: status})
	}
	if c := snd.Checks; c != nil {
		pass := func(ok bool) string {
			if ok {
				return "pass"
			}
			return "missing"
		}
		out.Checks = &gen.EmailDomainChecks{
			Domain: c.Domain, Spf: gen.EmailDomainChecksSpf(pass(c.SPF)),
			Dkim: gen.EmailDomainChecksDkim(pass(c.DKIM)), Dmarc: gen.EmailDomainChecksDmarc(pass(c.DMARC)),
		}
	}
	return out
}

// providerOf maps a mailbox toolkit to the public provider; anything not a
// known inbox is Shadway's own sending.
func providerOf(p string) string {
	switch p {
	case "gmail", "outlook":
		return p
	}
	return "shadway"
}

func suppressionView(r service.SuppressionView) gen.EmailSuppression {
	reason := gen.EmailSuppressionReason(r.Reason)
	created := r.CreatedAt.UTC()
	out := gen.EmailSuppression{
		Object: gen.EmailSuppressionObjectEmailSuppression, Address: r.Address, Listed: true,
		Reason: &reason, CreatedAt: &created,
	}
	if r.AddedByName != "" {
		out.AddedBy = &r.AddedByName
	}
	return out
}

func signatureView(v service.SignatureView) gen.Signature {
	return gen.Signature{
		Object: gen.SignatureObjectSignature, Name: v.Name, Title: v.Title, Phone: v.Phone,
		Lines: nonNil(v.Lines), UpdatedAt: v.UpdatedAt,
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
