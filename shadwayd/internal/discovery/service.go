package discovery

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
)

// ErrMailboxNotReady means the mailbox a start names is not an active Gmail
// or Outlook connection that this person connected.
var ErrMailboxNotReady = errors.New("discovery: mailbox is not an active gmail or outlook connection")

// Mailboxes opens a connected Gmail or Outlook for reading. A mailbox is a
// workspace resource, but reading it to suggest work is personal, so both
// calls are scoped to the person: OpenMail refuses a mailbox someone else
// connected, and Mine finds the one this person connected.
type Mailboxes interface {
	OpenMail(ctx context.Context, orgID, mode, userID, mailboxID string) (Reader, error)
	Mine(ctx context.Context, orgID, mode, userID string) (*OwnMailbox, error)
}

// OwnMailbox is the mailbox a person connected, as Home shows it.
type OwnMailbox struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Status   string `json:"status"`
	Address  string `json:"address,omitempty"`
}

// Deps are the service's collaborators. Model, Website and Mailboxes may be
// nil: a deployment without them still gives every person ready-made jobs.
type Deps struct {
	Store     *storage.Store
	Model     *Model
	Website   Website
	Mailboxes Mailboxes
	Logger    *slog.Logger
	Now       func() time.Time
}

// Service runs discoveries.
type Service struct {
	runner

	gate *workgate.Gate
	kick chan struct{}
	stop context.CancelFunc
	done chan struct{}
}

// runner holds what a run needs. It is separate from Service so tests can
// run one discovery start to finish without the background loop.
type runner struct {
	store     *storage.Store
	model     *Model
	website   Website
	mailboxes Mailboxes
	log       *slog.Logger
	now       func() time.Time
	owner     string
	readOpts  readOptions
}

const (
	leaseLength  = 60 * time.Second
	leaseRenewal = 15 * time.Second
	maxAttempts  = 3
	maxParallel  = 4
	// refreshAfter is how old a finished read may get before opening Home
	// reads the mail again.
	refreshAfter = 24 * time.Hour
)

// New builds the service. Start launches its background runner.
func New(d Deps) (*Service, error) {
	if d.Store == nil {
		return nil, errors.New("discovery: store is required")
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	host, _ := os.Hostname()
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	return &Service{
		runner: runner{
			store: d.Store, model: d.Model, website: d.Website, mailboxes: d.Mailboxes,
			log: d.Logger, now: d.Now, owner: host + "-" + hex.EncodeToString(suffix),
		},
		kick: make(chan struct{}, 1),
	}, nil
}

// StartInput is what Home sends when it opens, when Gmail connects, and when
// the person answers "Where do you work?".
type StartInput struct {
	Email       string
	DisplayName string
	TimeZone    string
	// MailboxID is the person's connected Gmail, or "" before they connect.
	MailboxID string
	// WorkHint is their answer to "Where do you work?"; nil leaves it as is.
	WorkHint *string
	// WorksForSelf records the "I work for myself" answer.
	WorksForSelf bool
}

// Person identifies whose discovery a request is about.
type Person struct {
	OrgID  string
	Mode   string
	UserID string
}

// Start queues a run when one is needed and returns the person's run. It is
// safe to call on every Home load: a run that is current is returned as is.
func (s *Service) Start(ctx context.Context, who Person, in StartInput) (View, error) {
	if in.MailboxID != "" && s.mailboxes != nil {
		if _, err := s.mailboxes.OpenMail(ctx, who.OrgID, who.Mode, who.UserID, in.MailboxID); err != nil {
			return View{}, err
		}
	} else if in.MailboxID != "" {
		return View{}, ErrMailboxNotReady
	}
	if in.WorksForSelf {
		self := "self"
		in.WorkHint = &self
	}
	for attempt := 0; attempt < 3; attempt++ {
		cur, err := s.store.GetDiscovery(ctx, who.OrgID, who.Mode, who.UserID)
		if errors.Is(err, storage.ErrNotFound) {
			d, err := s.store.StartDiscovery(ctx, startRow(who, in, cur, StageStart, false), 0)
			if errors.Is(err, storage.ErrDiscoveryStale) {
				continue
			}
			if err != nil {
				return View{}, err
			}
			s.Kick()
			return s.view(d), nil
		}
		if err != nil {
			return View{}, err
		}
		stage, keep, restart := s.plan(cur, in)
		if !restart {
			return s.view(cur), nil
		}
		d, err := s.store.StartDiscovery(ctx, startRow(who, in, cur, stage, keep), cur.Generation)
		if errors.Is(err, storage.ErrDiscoveryStale) {
			continue
		}
		if err != nil {
			return View{}, err
		}
		s.Kick()
		return s.view(d), nil
	}
	return View{}, errors.New("discovery: start kept racing another start")
}

// plan decides whether a start restarts the run, from which stage, and
// whether it keeps the previous run's results while it works.
func (s *Service) plan(cur storage.Discovery, in StartInput) (Stage, bool, bool) {
	hintChanged := in.WorkHint != nil && strings.TrimSpace(*in.WorkHint) != cur.WorkHint
	newMailbox := in.MailboxID != "" && in.MailboxID != cur.MailboxID
	settled := cur.State == string(StateDone) || cur.State == string(StateFailed)
	switch {
	case cur.State == string(StateFailed):
		return StageStart, false, true
	case hintChanged:
		// The profile changes; found jobs stay unless the mail is new.
		return StageStart, true, true
	case newMailbox:
		return StageMail, true, true
	case settled && cur.MailboxID != "" && cur.FinishedAt != nil && s.now().Sub(*cur.FinishedAt) > refreshAfter:
		return StageMail, true, true
	}
	return "", false, false
}

func startRow(who Person, in StartInput, cur storage.Discovery, stage Stage, keep bool) storage.DiscoveryStart {
	st := storage.DiscoveryStart{
		OrgID: who.OrgID, Mode: who.Mode, UserID: who.UserID, Stage: string(stage),
		Email: strings.ToLower(strings.TrimSpace(in.Email)), DisplayName: strings.TrimSpace(in.DisplayName),
		TimeZone: in.TimeZone, MailboxID: in.MailboxID, WorkHint: cur.WorkHint,
	}
	if st.Email == "" {
		st.Email = cur.Email
	}
	if st.DisplayName == "" {
		st.DisplayName = cur.DisplayName
	}
	if st.TimeZone == "" {
		st.TimeZone = cur.TimeZone
	}
	if st.MailboxID == "" {
		st.MailboxID = cur.MailboxID
	}
	if in.WorkHint != nil {
		st.WorkHint = clip(strings.TrimSpace(*in.WorkHint), 200)
	}
	if keep {
		st.Profile, st.Ready, st.Found, st.Counts = cur.Profile, cur.Ready, cur.Found, cur.Counts
		if st.MailboxID != cur.MailboxID {
			st.Found = nil
		}
		if stage == StageMail || st.MailboxID != cur.MailboxID {
			// The mail is read again: the counter starts over, and the
			// found jobs stay on Home until the new read replaces them.
			st.Counts = nil
		}
	}
	return st
}

// Get returns the person's run; State is StateNone when they have none.
//
// It also names the mailbox this person connected, so Home offers each person
// their own inbox rather than whichever one the workspace has.
func (s *Service) Get(ctx context.Context, who Person) (View, error) {
	var v View
	d, err := s.store.GetDiscovery(ctx, who.OrgID, who.Mode, who.UserID)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		v = View{State: StateNone, Found: []Job{}, Ready: []Job{}}
	case err != nil:
		return View{}, err
	default:
		v = s.view(d)
	}
	if s.mailboxes != nil {
		mine, err := s.mailboxes.Mine(ctx, who.OrgID, who.Mode, who.UserID)
		if err != nil {
			return View{}, err
		}
		v.Mailbox = mine
	}
	return v, nil
}

// Dismiss hides one suggested job for good.
func (s *Service) Dismiss(ctx context.Context, who Person, jobID string) error {
	return s.store.DismissDiscoveryJob(ctx, who.OrgID, who.Mode, who.UserID, jobID)
}

// Preview describes a job while it is being typed. It returns an empty plan
// when no model is configured or the text is too short to describe.
func (s *Service) Preview(ctx context.Context, text, timeZone string) (Preview, error) {
	text = strings.TrimSpace(text)
	if s.model == nil || len([]rune(text)) < 12 {
		return Preview{}, nil
	}
	loc, err := time.LoadLocation(timeZone)
	if err != nil {
		loc = time.UTC
	}
	today := s.now().In(loc)
	p, err := s.model.preview(ctx, clip(text, 4000), today.Format("2006-01-02 (Monday)"))
	if err != nil {
		return Preview{}, err
	}
	p.Plan = strings.TrimRight(strings.TrimSpace(p.Plan), ".")
	if len([]rune(p.Plan)) > 90 {
		p.Plan = ""
	}
	if !validLength(p.Length) {
		p.Length = ""
	}
	if due, err := time.ParseInLocation("2006-01-02", p.Due, loc); err != nil || due.Before(today.AddDate(0, 0, -1)) || due.After(today.AddDate(2, 0, 0)) {
		p.Due = ""
	}
	return p, nil
}

func (s *Service) view(d storage.Discovery) View {
	v := View{State: State(d.State), Stage: Stage(d.Stage), MailboxID: d.MailboxID, Found: []Job{}, Ready: []Job{}}
	_ = json.Unmarshal(d.Counts, &v.Counts)
	_ = json.Unmarshal(d.Profile, &v.Profile)
	var found, ready []Job
	_ = json.Unmarshal(d.Found, &found)
	_ = json.Unmarshal(d.Ready, &ready)
	hidden := map[string]bool{}
	for _, id := range d.Dismissed {
		hidden[id] = true
	}
	for _, j := range found {
		if !hidden[j.ID] {
			v.Found = append(v.Found, j)
		}
	}
	for _, j := range ready {
		if !hidden[j.ID] {
			v.Ready = append(v.Ready, j)
		}
	}
	started := d.StartedAt
	v.StartedAt = &started
	v.FinishedAt = d.FinishedAt
	return v
}

// Kick wakes the runner after a start, so a run begins in milliseconds
// rather than on the next poll.
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Start launches the background runner. It claims queued runs, and runs
// abandoned by a process that died, until Stop.
func (s *Service) StartRunner() {
	ctx, cancel := context.WithCancel(context.Background())
	s.stop = cancel
	s.done = make(chan struct{})
	go s.loop(ctx)
}

// Stop ends the runner and waits for in-flight runs to stop. Their leases
// lapse and another process picks them up.
func (s *Service) Stop() {
	if s.stop == nil {
		return
	}
	s.stop()
	<-s.done
}

func (s *Service) loop(ctx context.Context) {
	defer close(s.done)
	var wg sync.WaitGroup
	defer wg.Wait()
	slots := make(chan struct{}, maxParallel)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		for {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			if !s.gate.Open() {
				<-slots
				break
			}
			d, ok, err := s.store.ClaimDiscovery(ctx, s.owner, leaseLength, maxAttempts)
			if err != nil || !ok {
				<-slots
				if err != nil && ctx.Err() == nil {
					s.log.Warn("discovery: claim failed", "error", err)
				}
				break
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-slots }()
				s.run(ctx, d)
			}()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.kick:
		}
	}
}

// run carries one claimed discovery to done. It holds the lease while it
// works and stops the moment the lease is lost, so a restarted run's results
// are never overwritten by an older one.
func (r *runner) run(parent context.Context, d storage.Discovery) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	go func() {
		t := time.NewTicker(leaseRenewal)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := r.store.RenewDiscoveryLease(ctx, d.ID, r.owner, d.Generation, leaseLength); err != nil {
					if errors.Is(err, storage.ErrDiscoveryStale) {
						cancel()
						return
					}
					r.log.Warn("discovery: renew lease", "error", err)
				}
			}
		}
	}()
	defer func() {
		if rec := recover(); rec != nil {
			msg := fmt.Sprint(rec)
			failed := string(StateFailed)
			r.log.Error("discovery: run panicked", "discovery", d.ID, "panic", msg)
			_ = r.store.SaveDiscovery(context.Background(), d.ID, r.owner, d.Generation, storage.DiscoveryPatch{State: &failed, LastError: &msg, Finished: true})
		}
	}()
	if err := r.execute(ctx, d); err != nil && !errors.Is(err, storage.ErrDiscoveryStale) && ctx.Err() == nil {
		r.log.Error("discovery: run failed", "discovery", d.ID, "error", err)
		msg := err.Error()
		// The run is retried by the next claim until it uses its attempts;
		// leave it unsettled with its lease lapsing.
		_ = r.store.SaveDiscovery(context.Background(), d.ID, r.owner, d.Generation, storage.DiscoveryPatch{LastError: &msg})
	}
}

func (r *runner) execute(ctx context.Context, d storage.Discovery) error {
	var profile Profile
	var ready []Job
	var counts Counts
	_ = json.Unmarshal(d.Profile, &profile)
	_ = json.Unmarshal(d.Ready, &ready)
	_ = json.Unmarshal(d.Counts, &counts)
	save := func(p storage.DiscoveryPatch) error {
		return r.store.SaveDiscovery(ctx, d.ID, r.owner, d.Generation, p)
	}

	if d.Stage == string(StageStart) || len(ready) == 0 {
		profile = r.learnCompany(ctx, d)
		ready = r.chooseReady(ctx, profile, nil, nil)
		stage := string(StageWebsite)
		if err := save(storage.DiscoveryPatch{Stage: &stage, Profile: mustJSON(profile), Ready: mustJSON(ready)}); err != nil {
			return err
		}
	}

	if d.MailboxID == "" || r.mailboxes == nil || counts.MailboxRead == d.MailboxID {
		return r.finish(save, nil, counts, false)
	}

	mail, err := r.mailboxes.OpenMail(ctx, d.OrgID, d.Mode, d.UserID, d.MailboxID)
	if err != nil {
		counts.MailError = "unavailable"
		return r.finish(save, nil, counts, true)
	}
	stage := string(StageMail)
	counts = Counts{}
	if err := save(storage.DiscoveryPatch{Stage: &stage, Counts: mustJSON(counts)}); err != nil {
		return err
	}

	progress := newProgressWriter(func(n int) {
		c := counts
		c.Emails = n
		_ = save(storage.DiscoveryPatch{Counts: mustJSON(c)})
	})
	opts := r.readOpts
	opts.Progress = progress.update
	res, err := readMail(ctx, mail, opts)
	progress.stop()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errMailUnavailable) {
			counts.MailError = "unavailable"
			return r.finish(save, nil, counts, true)
		}
		return fmt.Errorf("read mail: %w", err)
	}
	counts.Emails = len(res.Messages)
	if res.Partial {
		counts.MailError = "partial"
	}
	stage = string(StageAnalyze)
	if err := save(storage.DiscoveryPatch{Stage: &stage, Counts: mustJSON(counts)}); err != nil {
		return err
	}

	now := r.now()
	a := analyze(res, now)
	counts.Threads = a.HumanThreads
	counts.MailboxRead = d.MailboxID

	profile = r.refineProfile(ctx, d, profile, res.Signatures, a.People)
	profile.People = nil
	for _, person := range a.People {
		if len(profile.People) == 8 {
			break
		}
		profile.People = append(profile.People, person.Name)
	}
	found := r.findJobs(ctx, a, profile, now)
	// Ready-made jobs are chosen again with what the mail taught: the
	// person's title, who they work with, and the found jobs they must not
	// repeat.
	ready = r.chooseReady(ctx, profile, a.People, found)
	if err := save(storage.DiscoveryPatch{Profile: mustJSON(profile), Ready: mustJSON(ready)}); err != nil {
		return err
	}
	return r.finish(save, found, counts, true)
}

func (r *runner) finish(save func(storage.DiscoveryPatch) error, found []Job, counts Counts, writeFound bool) error {
	state, stage := string(StateDone), string(StageDone)
	p := storage.DiscoveryPatch{State: &state, Stage: &stage, Counts: mustJSON(counts), Finished: true}
	if writeFound {
		if found == nil {
			found = []Job{}
		}
		p.Found = mustJSON(found)
	}
	return save(p)
}

// learnCompany works out where the person works from their address, their
// answer to "Where do you work?", and the company's website.
func (r *runner) learnCompany(ctx context.Context, d storage.Discovery) Profile {
	domain := domainOf(d.Email)
	p := Profile{PersonName: d.DisplayName, PersonalEmail: IsPersonalDomain(domain)}
	hint := strings.TrimSpace(d.WorkHint)
	if hint == "self" {
		p.WorksForSelf = true
		hint = ""
	}
	site := ""
	switch {
	case hint != "":
		site = hintDomain(hint)
		if site == "" && r.website != nil {
			found, err := r.website.Find(ctx, hint)
			if err != nil {
				r.log.Warn("discovery: find company website", "error", err)
			}
			site = found
		}
	case !p.PersonalEmail && domain != "":
		site = domain
	}
	var s Site
	if site != "" && r.website != nil {
		readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		got, err := r.website.Read(readCtx, site)
		cancel()
		if err != nil {
			r.log.Warn("discovery: read website", "domain", site, "error", err)
		} else {
			s = got
		}
	}
	if site != "" {
		p.Website = site
	}
	if r.model != nil {
		in := profileInput{Email: d.Email, DisplayName: d.DisplayName, PersonalEmail: p.PersonalEmail, WorkAnswer: hint, Website: s.Text}
		got, err := r.model.profile(ctx, in, s)
		if err != nil {
			r.log.Warn("discovery: profile", "error", err)
		} else {
			got.PersonalEmail, got.WorksForSelf, got.Website = p.PersonalEmail, p.WorksForSelf, p.Website
			if got.PersonName == "" {
				got.PersonName = p.PersonName
			}
			p = got
		}
	}
	if p.Company == "" && hint != "" && hintDomain(hint) == "" {
		// They told us the name; use it as given.
		p.Company = clip(hint, 60)
	}
	p.NeedsWork = p.PersonalEmail && p.Company == "" && !p.WorksForSelf
	return p
}

// refineProfile adds what the person's own signatures say once the mail has
// been read. The website's conclusions stay when the signatures say nothing.
func (r *runner) refineProfile(ctx context.Context, d storage.Discovery, p Profile, signatures []string, people []personDigest) Profile {
	if r.model == nil || len(signatures) == 0 {
		return p
	}
	in := profileInput{Email: d.Email, DisplayName: d.DisplayName, PersonalEmail: p.PersonalEmail, WorkAnswer: d.WorkHint, Signatures: signatures, People: people}
	got, err := r.model.profile(ctx, in, Site{})
	if err != nil {
		r.log.Warn("discovery: refine profile", "error", err)
		return p
	}
	if got.PersonName != "" {
		p.PersonName = got.PersonName
	}
	if got.Title != "" {
		p.Title = got.Title
	}
	if p.Company == "" && got.Company != "" {
		p.Company = got.Company
	}
	p.NeedsWork = p.PersonalEmail && p.Company == "" && !p.WorksForSelf
	return p
}

func (r *runner) chooseReady(ctx context.Context, p Profile, people []personDigest, found []Job) []Job {
	// Knowing nothing about someone's work, a model's pick is a guess; the
	// general jobs suit anyone.
	unknown := p.Title == "" && p.Company == "" && p.CompanySummary == "" && len(people) == 0
	if r.model == nil || unknown {
		return renderReady(nil, p)
	}
	var avoid []string
	for _, j := range found {
		avoid = append(avoid, j.Title)
	}
	ids, err := r.model.chooseReady(ctx, p, people, avoid)
	if err != nil {
		r.log.Warn("discovery: choose ready-made jobs", "error", err)
	}
	return renderReady(ids, p)
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("discovery: encode %T: %v", v, err))
	}
	return b
}

// progressWriter saves the read count at most every second and a half, so
// the counter on Home moves smoothly without a write per message.
type progressWriter struct {
	mu      sync.Mutex
	latest  int
	written int
	save    func(int)
	quit    chan struct{}
	done    chan struct{}
}

func newProgressWriter(save func(int)) *progressWriter {
	p := &progressWriter{save: save, quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(p.done)
		t := time.NewTicker(1500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-p.quit:
				return
			case <-t.C:
				p.mu.Lock()
				n := p.latest
				p.mu.Unlock()
				if n != p.written {
					p.save(n)
					p.written = n
				}
			}
		}
	}()
	return p
}

func (p *progressWriter) update(n int) {
	p.mu.Lock()
	if n > p.latest {
		p.latest = n
	}
	p.mu.Unlock()
}

func (p *progressWriter) stop() {
	close(p.quit)
	<-p.done
}

// UseGate stops discovery claiming new work once a newer version is active: it
// finishes what it holds. Nil is always open.
func (s *Service) UseGate(g *workgate.Gate) { s.gate = g }
