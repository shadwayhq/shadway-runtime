package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"slices"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mailout"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Errors the email service returns for a person's request.
var (
	// ErrEmailNotWaiting: the email already started sending, so it can't be
	// edited or stopped.
	ErrEmailNotWaiting = errors.New("email is not waiting to leave")
	// ErrEmailSettingsInvalid: a setting is out of range.
	ErrEmailSettingsInvalid = errors.New("invalid email settings")
	// ErrEmailAddressInvalid: an address the request named is not one.
	ErrEmailAddressInvalid = errors.New("invalid email address")
	// ErrEmailDomainsUnavailable: this deployment cannot set up domains.
	ErrEmailDomainsUnavailable = errors.New("email domains unavailable")
)

const (
	inboxResourceType  = "email_inbox"
	senderResourceType = "email_sender"
	// statsWindow is the span the settings page and sending addresses count.
	statsWindow = 30 * 24 * time.Hour
)

// EmailCipher seals and opens email bodies.
type EmailCipher interface {
	SealFor(purpose string, plaintext []byte) ([]byte, error)
	OpenFor(purpose string, blob []byte) ([]byte, error)
}

// EmailProvisioner sets up and re-checks sending domains.
type EmailProvisioner interface {
	Provision(ctx context.Context, orgID, mode string, spec provisioning.ProvisionSpec) (storage.ManagedResource, error)
	Repair(ctx context.Context, id, orgID, mode string) (storage.ManagedResource, error)
}

// Emails is the email surface people use: a job's emails, batches, the
// workspace's settings, sending addresses, domains, the do-not-email list,
// and signatures.
type Emails struct {
	store       *storage.Store
	cipher      EmailCipher
	out         *mailout.Outbox
	provisioner EmailProvisioner
	clock       shadway.Clock
	// lookupTXT reads a domain's TXT records; tests replace it.
	lookupTXT func(ctx context.Context, name string) ([]string, error)
}

// EmailsDeps wires the email service. Provisioner may be nil, which leaves
// domains unavailable.
type EmailsDeps struct {
	Store       *storage.Store
	Cipher      EmailCipher
	Outbox      *mailout.Outbox
	Provisioner EmailProvisioner
	Clock       shadway.Clock
}

// NewEmails builds the email service.
func NewEmails(d EmailsDeps) *Emails {
	return &Emails{
		store: d.Store, cipher: d.Cipher, out: d.Outbox, provisioner: d.Provisioner, clock: d.Clock,
		lookupTXT: net.DefaultResolver.LookupTXT,
	}
}

// EmailView is one email with its body opened, when asked for.
type EmailView struct {
	Email storage.JobEmail
	Body  *string
}

// EmailPage is one page of a job's emails.
type EmailPage struct {
	Emails     []EmailView
	HasMore    bool
	NextCursor string
}

// List pages a job's emails oldest first. Listed emails carry no body.
func (s *Emails) List(ctx context.Context, orgID, mode, mandateID string, limit int, after string) (EmailPage, error) {
	afterAt, afterID, err := decodeAfter(after)
	if err != nil {
		return EmailPage{}, err
	}
	at, id := time.Time{}, ""
	if afterAt != nil {
		at = *afterAt
	}
	if afterID != nil {
		id = *afterID
	}
	rows, err := s.store.ListMandateEmails(ctx, orgID, mode, mandateID, at, id, limit+1)
	if err != nil {
		return EmailPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(e storage.JobEmail) (time.Time, string) { return e.CreatedAt, e.ID })
	out := make([]EmailView, len(page))
	for i, e := range page {
		out[i] = EmailView{Email: e}
	}
	return EmailPage{Emails: out, HasMore: hasMore, NextCursor: next}, nil
}

// EmailDetail is an email with its conversation and the footer it carries.
type EmailDetail struct {
	Email        EmailView
	Conversation []EmailView
	Footer       []string
}

// Get reads one email with its body, its conversation, and its footer.
func (s *Emails) Get(ctx context.Context, orgID, mode, id string) (EmailDetail, error) {
	e, err := s.store.GetJobEmail(ctx, orgID, mode, id)
	if err != nil {
		return EmailDetail{}, err
	}
	return s.detail(ctx, e)
}

func (s *Emails) detail(ctx context.Context, e storage.JobEmail) (EmailDetail, error) {
	view, err := s.open(e)
	if err != nil {
		return EmailDetail{}, err
	}
	d := EmailDetail{Email: view, Conversation: []EmailView{view}}
	if e.ThreadID != "" {
		thread, err := s.store.ListThreadEmails(ctx, e.OrgID, e.Mode, e.MandateID, e.ThreadID)
		if err != nil {
			return EmailDetail{}, err
		}
		d.Conversation = d.Conversation[:0]
		for _, t := range thread {
			v, err := s.open(t)
			if err != nil {
				return EmailDetail{}, err
			}
			d.Conversation = append(d.Conversation, v)
		}
	}
	if s.out != nil && e.Direction == storage.EmailOut && e.TaskID != "" {
		if d.Footer, err = s.out.FooterLines(ctx, e); err != nil {
			return EmailDetail{}, err
		}
	}
	return d, nil
}

func (s *Emails) open(e storage.JobEmail) (EmailView, error) {
	if len(e.BodyCiphertext) == 0 {
		empty := ""
		return EmailView{Email: e, Body: &empty}, nil
	}
	plain, err := s.cipher.OpenFor(secrets.JobEmailBodyPurpose(e.OrgID, e.Mode, e.ID), e.BodyCiphertext)
	if err != nil {
		return EmailView{}, fmt.Errorf("service: open email body: %w", err)
	}
	body := string(plain)
	return EmailView{Email: e, Body: &body}, nil
}

// Update edits a scheduled email's subject or body.
func (s *Emails) Update(ctx context.Context, orgID, mode, id, actorID string, subject, body *string) (EmailDetail, error) {
	e, err := s.store.GetJobEmail(ctx, orgID, mode, id)
	if err != nil {
		return EmailDetail{}, err
	}
	if e.Status != storage.EmailStatusScheduled {
		return EmailDetail{}, ErrEmailNotWaiting
	}
	newSubject := e.Subject
	if subject != nil {
		newSubject = *subject
	}
	sealed := e.BodyCiphertext
	if body != nil {
		if sealed, err = s.cipher.SealFor(secrets.JobEmailBodyPurpose(orgID, mode, id), []byte(*body)); err != nil {
			return EmailDetail{}, fmt.Errorf("service: seal email body: %w", err)
		}
	}
	edited, err := s.store.EditJobEmail(ctx, orgID, mode, id, newSubject, sealed, actorID)
	if errors.Is(err, storage.ErrNotFound) {
		return EmailDetail{}, ErrEmailNotWaiting
	}
	if err != nil {
		return EmailDetail{}, err
	}
	return s.detail(ctx, edited)
}

// Stop stops a scheduled email.
func (s *Emails) Stop(ctx context.Context, orgID, mode, id, actorID string) (EmailDetail, error) {
	if _, err := s.store.GetJobEmail(ctx, orgID, mode, id); err != nil {
		return EmailDetail{}, err
	}
	stopped, err := s.store.StopJobEmail(ctx, orgID, mode, id, actorID)
	if errors.Is(err, storage.ErrNotFound) {
		return EmailDetail{}, ErrEmailNotWaiting
	}
	if err != nil {
		return EmailDetail{}, err
	}
	return s.detail(ctx, stopped)
}

// EmailBatch is a batch's emails and where they stand.
type EmailBatch struct {
	ID         string
	MandateID  string
	Subject    string
	From       string
	StartedAt  time.Time
	NextSendAt *time.Time
	Counts     map[string]int
	Total      int
	Emails     []storage.JobEmail
}

// Batch reads a batch.
func (s *Emails) Batch(ctx context.Context, orgID, mode, id string) (EmailBatch, error) {
	rows, err := s.store.ListBatchEmails(ctx, orgID, mode, id)
	if err != nil {
		return EmailBatch{}, err
	}
	if len(rows) == 0 {
		return EmailBatch{}, storage.ErrNotFound
	}
	b := EmailBatch{ID: id, Counts: map[string]int{}}
	for _, e := range rows {
		if e.Direction != storage.EmailOut {
			continue
		}
		if b.MandateID == "" {
			b.MandateID, b.Subject, b.From, b.StartedAt = e.MandateID, e.Subject, e.FromAddress, e.CreatedAt
		}
		b.Total++
		b.Counts[e.Status]++
		if e.Status == storage.EmailStatusScheduled && e.SendAt != nil && (b.NextSendAt == nil || e.SendAt.Before(*b.NextSendAt)) {
			b.NextSendAt = e.SendAt
		}
		b.Emails = append(b.Emails, e)
	}
	return b, nil
}

// StopBatch stops every email in a batch that has not left.
func (s *Emails) StopBatch(ctx context.Context, orgID, mode, id, actorID string) (EmailBatch, error) {
	if _, err := s.store.StopBatchEmails(ctx, orgID, mode, id, actorID); err != nil {
		return EmailBatch{}, err
	}
	return s.Batch(ctx, orgID, mode, id)
}

// EmailSettingsView is the workspace's email settings with what the settings
// page shows beside them.
type EmailSettingsView struct {
	Settings      storage.EmailSettings
	WithSignature int
	People        int
	Delivery      storage.DeliveryStat
}

// EmailSettingsChange is a partial update; nil fields keep their value.
type EmailSettingsChange struct {
	HoldSeconds *int
	HoursStart  *int
	HoursEnd    *int
	Weekdays    *int
	DailyLimit  *int
	Audience    *string
	AILine      *bool
}

// Settings reads the workspace's email settings.
func (s *Emails) Settings(ctx context.Context, orgID, mode string) (EmailSettingsView, error) {
	set, err := s.store.GetEmailSettings(ctx, orgID, mode)
	if err != nil {
		return EmailSettingsView{}, err
	}
	with, err := s.store.CountPersonSignatures(ctx, orgID)
	if err != nil {
		return EmailSettingsView{}, err
	}
	people, err := s.store.CountWorkspacePeople(ctx, orgID, mode)
	if err != nil {
		return EmailSettingsView{}, err
	}
	delivery, err := s.store.DeliveryStats(ctx, orgID, mode, s.clock.Now().Add(-statsWindow))
	if err != nil {
		return EmailSettingsView{}, err
	}
	return EmailSettingsView{Settings: set, WithSignature: with, People: people, Delivery: delivery}, nil
}

// UpdateSettings changes the workspace's email settings.
func (s *Emails) UpdateSettings(ctx context.Context, orgID, mode, actorID string, c EmailSettingsChange) (EmailSettingsView, error) {
	set, err := s.store.GetEmailSettings(ctx, orgID, mode)
	if err != nil {
		return EmailSettingsView{}, err
	}
	apply := func(dst *int, v *int) {
		if v != nil {
			*dst = *v
		}
	}
	apply(&set.HoldSeconds, c.HoldSeconds)
	apply(&set.HoursStart, c.HoursStart)
	apply(&set.HoursEnd, c.HoursEnd)
	apply(&set.Weekdays, c.Weekdays)
	apply(&set.DailyLimit, c.DailyLimit)
	if c.Audience != nil {
		set.Audience = *c.Audience
	}
	if c.AILine != nil {
		set.AILine = *c.AILine
	}
	switch {
	case set.HoldSeconds < 0 || set.HoldSeconds > 600:
		return EmailSettingsView{}, fmt.Errorf("%w: hold between 0 and 600 seconds", ErrEmailSettingsInvalid)
	case set.HoursEnd <= set.HoursStart:
		return EmailSettingsView{}, fmt.Errorf("%w: sending hours must end after they start", ErrEmailSettingsInvalid)
	case set.Weekdays == 0:
		return EmailSettingsView{}, fmt.Errorf("%w: pick at least one day", ErrEmailSettingsInvalid)
	case set.DailyLimit < 1 || set.DailyLimit > 10000:
		return EmailSettingsView{}, fmt.Errorf("%w: daily limit between 1 and 10,000", ErrEmailSettingsInvalid)
	case set.Audience != storage.EmailAudienceAnyone && set.Audience != storage.EmailAudienceKnown:
		return EmailSettingsView{}, fmt.Errorf("%w: unknown audience", ErrEmailSettingsInvalid)
	}
	if _, err := s.store.PutEmailSettings(ctx, orgID, mode, actorID, set); err != nil {
		return EmailSettingsView{}, err
	}
	return s.Settings(ctx, orgID, mode)
}

// DomainChecks says which anti-spoofing records a domain publishes.
type DomainChecks struct {
	Domain string
	SPF    bool
	DKIM   bool
	DMARC  bool
}

// DNSRecord is one record a domain being set up needs.
type DNSRecord struct {
	Type  string
	Name  string
	Value string
	Found bool
}

// EmailSender is one address jobs send from.
type EmailSender struct {
	ID          string
	Address     string
	Kind        string // inbox, shadway, domain
	Provider    string // gmail, outlook, shadway
	Status      string
	Name        string
	ConnectedBy string
	ConnectedAt *time.Time
	UsedBy      string // owner, everyone
	Stats       storage.SenderStat
	DailyLimit  int
	DNSRecords  []DNSRecord
	Checks      *DomainChecks
}

// Senders lists every address the workspace's jobs send from.
func (s *Emails) Senders(ctx context.Context, orgID, mode string) ([]EmailSender, error) {
	rows, err := s.store.ListManagedResources(ctx, orgID, mode, storage.ManagedResourceFilter{
		ResourceTypes: []string{inboxResourceType, senderResourceType},
	}, 100, nil, nil)
	if err != nil {
		return nil, err
	}
	set, err := s.store.GetEmailSettings(ctx, orgID, mode)
	if err != nil {
		return nil, err
	}
	now := s.clock.Now()
	stats, err := s.store.SenderStats(ctx, orgID, mode, now.Add(-statsWindow), now.Truncate(24*time.Hour))
	if err != nil {
		return nil, err
	}
	byAddr := make(map[string]storage.SenderStat, len(stats))
	for _, st := range stats {
		byAddr[st.Address] = st
	}
	org, err := s.store.GetOrganization(ctx, orgID)
	if err != nil {
		return nil, err
	}
	checked := map[string]*DomainChecks{}
	var out []EmailSender
	for _, r := range rows {
		if r.Status == storage.ResourceReleased {
			continue
		}
		snd, ok := s.senderOf(ctx, r, org.Name)
		if !ok {
			continue
		}
		snd.Stats = byAddr[strings.ToLower(snd.Address)]
		snd.DailyLimit = set.DailyLimit
		if d := domainPart(snd.Address); d != "" && !slices.Contains(consumerMail, d) {
			if _, seen := checked[d]; !seen {
				checked[d] = s.checkDomain(ctx, d)
			}
			snd.Checks = checked[d]
		}
		out = append(out, snd)
	}
	return out, nil
}

// consumerMail are providers anyone signs up to; their records are not the
// workspace's to fix.
var consumerMail = []string{
	"gmail.com", "googlemail.com", "outlook.com", "hotmail.com", "live.com", "msn.com",
	"yahoo.com", "icloud.com", "me.com", "aol.com", "proton.me", "protonmail.com",
}

func (s *Emails) senderOf(ctx context.Context, r storage.ManagedResource, orgName string) (EmailSender, bool) {
	var attrs struct {
		Toolkit          string `json:"toolkit"`
		Address          string `json:"address"`
		ConnectionStatus string `json:"connection_status"`
		ConnectedBy      string `json:"connected_by"`
		FromAddress      string `json:"from_address"`
		CustomDomain     string `json:"custom_domain"`
		DomainStatus     string `json:"domain_status"`
		DNSRecords       []struct {
			Name   string `json:"Name"`
			Type   string `json:"Type"`
			Value  string `json:"Value"`
			Status string `json:"Status"`
		} `json:"dns_records"`
	}
	// Attributes only describe the address; unreadable ones leave it blank.
	_ = json.Unmarshal(r.Attributes, &attrs)
	connectedAt := r.CreatedAt
	snd := EmailSender{ID: r.ID, ConnectedAt: &connectedAt, UsedBy: "everyone"}
	if r.ResourceType == inboxResourceType {
		if attrs.Address == "" && r.Status != storage.ResourceActive {
			// A connection that never finished has no address to send from.
			return EmailSender{}, false
		}
		snd.Address, snd.Kind, snd.Provider, snd.UsedBy = attrs.Address, "inbox", attrs.Toolkit, "owner"
		snd.Status = "connected"
		if r.Status != storage.ResourceActive {
			snd.Status = "needs_reconnect"
		}
		if attrs.ConnectedBy != "" {
			if a, err := s.store.GetActor(ctx, attrs.ConnectedBy, r.OrgID, r.Mode); err == nil {
				snd.ConnectedBy = a.DisplayName
			}
		}
		return snd, true
	}
	snd.Address, snd.Provider, snd.Name = attrs.FromAddress, "shadway", orgName
	snd.Kind, snd.Status = "shadway", "ready"
	if attrs.CustomDomain != "" {
		snd.Kind = "domain"
		switch {
		case r.Status == storage.ResourceActive:
			snd.Status = "ready"
		case r.Status == storage.ResourceFailed:
			snd.Status = "failed"
		default:
			snd.Status = "verifying"
		}
		for _, rec := range attrs.DNSRecords {
			snd.DNSRecords = append(snd.DNSRecords, DNSRecord{
				Type: rec.Type, Name: rec.Name, Value: rec.Value, Found: rec.Status == "verified",
			})
		}
	} else if r.Status != storage.ResourceActive {
		snd.Status = "pending"
	}
	return snd, true
}

// checkDomain reads whether a domain publishes SPF, a DKIM key under a
// common selector, and DMARC. A lookup that fails reads as missing.
//
// SPF is checked on the domain and on its send. subdomain, where Resend
// puts the return path, since that is the name SPF is evaluated against for
// mail it sends. DMARC falls back to each parent domain, as receivers do: a
// subdomain like mail.acme.com inherits acme.com's policy.
func (s *Emails) checkDomain(ctx context.Context, domain string) *DomainChecks {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	has := func(name, prefix string) bool {
		recs, err := s.lookupTXT(ctx, name)
		if err != nil {
			return false
		}
		for _, r := range recs {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(r)), prefix) {
				return true
			}
		}
		return false
	}
	c := &DomainChecks{Domain: domain, SPF: has(domain, "v=spf1") || has("send."+domain, "v=spf1")}
	for d := domain; strings.Contains(d, "."); _, d, _ = strings.Cut(d, ".") {
		if has("_dmarc."+d, "v=dmarc1") {
			c.DMARC = true
			break
		}
	}
	for _, sel := range []string{"google", "selector1", "selector2", "resend", "k1", "default"} {
		recs, err := s.lookupTXT(ctx, sel+"._domainkey."+domain)
		if err == nil && slices.ContainsFunc(recs, func(r string) bool { return strings.Contains(r, "p=") }) {
			c.DKIM = true
			break
		}
	}
	return c
}

// CreateDomain starts sending from an address at the workspace's own domain.
func (s *Emails) CreateDomain(ctx context.Context, orgID, mode, key, address, name string) (EmailSender, error) {
	if s.provisioner == nil {
		return EmailSender{}, ErrEmailDomainsUnavailable
	}
	a, err := mail.ParseAddress(address)
	if err != nil || a.Name != "" {
		return EmailSender{}, ErrEmailAddressInvalid
	}
	local, domain, _ := strings.Cut(strings.ToLower(a.Address), "@")
	if slices.Contains(consumerMail, domain) {
		return EmailSender{}, fmt.Errorf("%w: use the workspace's own domain", ErrEmailAddressInvalid)
	}
	attrs, err := json.Marshal(map[string]string{"custom_domain": domain, "from_local_part": local, "from_name": name})
	if err != nil {
		return EmailSender{}, err
	}
	row, err := s.provisioner.Provision(ctx, orgID, mode, provisioning.ProvisionSpec{
		ResourceType: senderResourceType, IdempotencyKey: "api:email_domain:" + key, Attributes: attrs,
	})
	if err != nil {
		return EmailSender{}, err
	}
	return s.senderView(ctx, row)
}

// VerifyDomain re-checks a domain's DNS records now.
func (s *Emails) VerifyDomain(ctx context.Context, orgID, mode, id string) (EmailSender, error) {
	if s.provisioner == nil {
		return EmailSender{}, ErrEmailDomainsUnavailable
	}
	row, err := s.provisioner.Repair(ctx, id, orgID, mode)
	if err != nil {
		return EmailSender{}, err
	}
	return s.senderView(ctx, row)
}

func (s *Emails) senderView(ctx context.Context, r storage.ManagedResource) (EmailSender, error) {
	org, err := s.store.GetOrganization(ctx, r.OrgID)
	if err != nil {
		return EmailSender{}, err
	}
	snd, _ := s.senderOf(ctx, r, org.Name)
	set, err := s.store.GetEmailSettings(ctx, r.OrgID, r.Mode)
	if err != nil {
		return EmailSender{}, err
	}
	snd.DailyLimit = set.DailyLimit
	if d := domainPart(snd.Address); d != "" {
		snd.Checks = s.checkDomain(ctx, d)
	}
	return snd, nil
}

// SuppressionView is one address on the do-not-email list with the name of
// the person who added it.
type SuppressionView struct {
	storage.EmailSuppression
	AddedByName string
}

// Suppressions reads the do-not-email list.
func (s *Emails) Suppressions(ctx context.Context, orgID, mode string) ([]SuppressionView, error) {
	rows, err := s.store.ListEmailSuppressions(ctx, orgID, mode)
	if err != nil {
		return nil, err
	}
	out := make([]SuppressionView, len(rows))
	for i, r := range rows {
		out[i] = s.suppressionView(ctx, orgID, mode, r)
	}
	return out, nil
}

// Suppress adds an address to the do-not-email list.
func (s *Emails) Suppress(ctx context.Context, orgID, mode, actorID, address string) (SuppressionView, error) {
	addr, err := canonicalAddress(address)
	if err != nil {
		return SuppressionView{}, err
	}
	r, err := s.store.AddEmailSuppression(ctx, orgID, mode, storage.EmailSuppression{
		Address: addr, Reason: storage.SuppressAdded, AddedBy: actorID,
	})
	if err != nil {
		return SuppressionView{}, err
	}
	return s.suppressionView(ctx, orgID, mode, r), nil
}

func (s *Emails) suppressionView(ctx context.Context, orgID, mode string, r storage.EmailSuppression) SuppressionView {
	v := SuppressionView{EmailSuppression: r}
	if r.AddedBy != "" {
		if a, err := s.store.GetActor(ctx, r.AddedBy, orgID, mode); err == nil {
			v.AddedByName = a.DisplayName
		}
	}
	return v
}

// Unsuppress takes an address off the do-not-email list. It returns the
// address as it now stands.
func (s *Emails) Unsuppress(ctx context.Context, orgID, mode, address string) (string, error) {
	addr, err := canonicalAddress(address)
	if err != nil {
		return "", err
	}
	if err := s.store.RemoveEmailSuppression(ctx, orgID, mode, addr); err != nil && !errors.Is(err, storage.ErrNotFound) {
		return "", err
	}
	return addr, nil
}

// SignatureView is a person's signature and how it reads.
type SignatureView struct {
	Name      string
	Title     string
	Phone     string
	Lines     []string
	UpdatedAt *time.Time
}

// Signature reads a person's signature.
func (s *Emails) Signature(ctx context.Context, orgID, mode, actorID string) (SignatureView, error) {
	sig, err := s.store.GetPersonSignature(ctx, actorID)
	if err != nil {
		return SignatureView{}, err
	}
	return s.signatureView(ctx, orgID, mode, actorID, sig)
}

// UpdateSignature replaces a person's signature.
func (s *Emails) UpdateSignature(ctx context.Context, orgID, mode, actorID, title, phone string) (SignatureView, error) {
	sig, err := s.store.PutPersonSignature(ctx, orgID, storage.PersonSignature{
		ActorID: actorID, Title: strings.TrimSpace(title), Phone: strings.TrimSpace(phone),
	})
	if err != nil {
		return SignatureView{}, err
	}
	return s.signatureView(ctx, orgID, mode, actorID, sig)
}

func (s *Emails) signatureView(ctx context.Context, orgID, mode, actorID string, sig storage.PersonSignature) (SignatureView, error) {
	org, err := s.store.GetOrganization(ctx, orgID)
	if err != nil {
		return SignatureView{}, err
	}
	name := ""
	if a, err := s.store.GetActor(ctx, actorID, orgID, mode); err == nil && !strings.HasPrefix(a.DisplayName, "user_") {
		name = a.DisplayName
	}
	return SignatureView{
		Name: name, Title: sig.Title, Phone: sig.Phone, UpdatedAt: sig.UpdatedAt,
		Lines: mailout.SignatureLines(name, sig.Title, org.Name, sig.Phone),
	}, nil
}

func canonicalAddress(raw string) (string, error) {
	a, err := mail.ParseAddress(strings.TrimSpace(raw))
	if err != nil {
		return "", ErrEmailAddressInvalid
	}
	return strings.ToLower(a.Address), nil
}

func domainPart(addr string) string {
	_, d, _ := strings.Cut(strings.ToLower(addr), "@")
	return d
}
