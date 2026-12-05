package discovery

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// readOptions bound one mail read. The defaults keep a first read to a couple
// of minutes on any mailbox: what is read by then is enough to find the work
// that is stalled, and a partial read is reported, not hidden.
type readOptions struct {
	MaxMessages int
	Budget      time.Duration
	Concurrency int
	// Progress receives the running count of messages read. It is called
	// from the reading goroutines, at most once per message.
	Progress func(read int)
}

func (o readOptions) withDefaults() readOptions {
	if o.MaxMessages == 0 {
		o.MaxMessages = 1500
	}
	if o.Budget == 0 {
		o.Budget = 150 * time.Second
	}
	if o.Concurrency == 0 {
		o.Concurrency = 8
	}
	return o
}

// inboxQuery leaves out what Gmail itself already knows is not a person
// writing: chats, spam, and the promotions, social, updates and forums tabs.
// Sent mail has no category, so it is always included.
const inboxQuery = "newer_than:30d -in:chats -in:spam -in:trash -category:promotions -category:social -category:updates -category:forums"

type readResult struct {
	Address    string
	Self       map[string]bool
	Messages   []Message
	Signatures []string
	Partial    bool
}

func readMail(ctx context.Context, r Reader, opt readOptions) (readResult, error) {
	opt = opt.withDefaults()
	ctx, cancel := context.WithTimeout(ctx, opt.Budget)
	defer cancel()
	switch m := r.(type) {
	case PagedMail:
		return readPaged(ctx, m, opt)
	case Mail:
		return readByID(ctx, m, opt)
	default:
		return readResult{}, fmt.Errorf("discovery: mailbox %T cannot be read", r)
	}
}

// readPaged reads a mailbox that lists whole messages, a page at a time,
// until the window, the message cap or the time budget runs out.
func readPaged(ctx context.Context, m PagedMail, opt readOptions) (readResult, error) {
	address, err := m.Address(ctx)
	if err != nil {
		return readResult{}, err
	}
	res := readResult{Address: address, Self: map[string]bool{address: true}}
	if texts, err := m.SentTexts(ctx, 5); err == nil {
		for _, t := range texts {
			if s := signatureOf(t); s != "" {
				res.Signatures = append(res.Signatures, s)
			}
		}
	}
	since := time.Now().AddDate(0, 0, -30)
	cursor := ""
	for len(res.Messages) < opt.MaxMessages {
		page, next, err := m.Page(ctx, since, cursor)
		if err != nil {
			if len(res.Messages) == 0 {
				return readResult{}, err
			}
			res.Partial = true
			break
		}
		res.Messages = append(res.Messages, page...)
		if opt.Progress != nil {
			opt.Progress(len(res.Messages))
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if len(res.Messages) > opt.MaxMessages {
		res.Messages = res.Messages[:opt.MaxMessages]
		res.Partial = true
	}
	for _, msg := range res.Messages {
		if msg.hasLabel("SENT") && msg.From.Email != "" {
			res.Self[msg.From.Email] = true
		}
	}
	return res, nil
}

// readByID reads a mailbox that lists message ids and fetches each one,
// several at a time.
func readByID(ctx context.Context, m Mail, opt readOptions) (readResult, error) {

	address, err := m.Address(ctx)
	if err != nil {
		return readResult{}, err
	}
	res := readResult{Address: address, Self: map[string]bool{address: true}}

	var ids []string
	page := ""
	for len(ids) < opt.MaxMessages {
		batch, next, err := m.List(ctx, inboxQuery, page)
		if err != nil {
			if len(ids) == 0 {
				return readResult{}, err
			}
			res.Partial = true
			break
		}
		ids = append(ids, batch...)
		if next == "" {
			break
		}
		page = next
	}
	if len(ids) > opt.MaxMessages {
		ids = ids[:opt.MaxMessages]
	}

	res.Signatures = readSignatures(ctx, m)

	var (
		mu       sync.Mutex
		read     int
		failures int
		fatal    error
	)
	jobs := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < opt.Concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for id := range jobs {
				msg, err := m.Metadata(ctx, id)
				mu.Lock()
				switch {
				case err == nil:
					res.Messages = append(res.Messages, msg)
					read++
					if opt.Progress != nil {
						opt.Progress(read)
					}
				case errors.Is(err, errMailUnavailable):
					fatal = err
				case !errors.Is(err, errMailNotFound):
					failures++
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, id := range ids {
		mu.Lock()
		stop := fatal != nil
		mu.Unlock()
		if stop {
			break
		}
		select {
		case jobs <- id:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()

	if fatal != nil && len(res.Messages) == 0 {
		return readResult{}, fatal
	}
	if len(res.Messages) == 0 && failures > 0 {
		return readResult{}, errMailTransient
	}
	res.Partial = res.Partial || len(res.Messages) < len(ids)
	for _, msg := range res.Messages {
		if msg.hasLabel("SENT") && msg.From.Email != "" {
			res.Self[msg.From.Email] = true
		}
	}
	return res, nil
}

// readSignatures reads the person's last few sent emails and keeps only the
// lines that close each one, where a signature lives.
func readSignatures(ctx context.Context, m Mail) []string {
	ids, _, err := m.List(ctx, "in:sent newer_than:60d", "")
	if err != nil {
		return nil
	}
	var sigs []string
	for _, id := range ids {
		if len(sigs) == 5 {
			break
		}
		text, err := m.Text(ctx, id)
		if err != nil {
			continue
		}
		if s := signatureOf(text); s != "" {
			sigs = append(sigs, s)
		}
	}
	return sigs
}

var quoteStart = regexp.MustCompile(`(?m)^(On .{4,200} wrote:|-{2,}\s*Original Message\s*-{2,}|From: .+|Le .{4,200} a écrit :|Am .{4,200} schrieb .+:)\s*$`)

// signatureOf returns the last lines of the reply the person typed, before
// any quoted message, capped short: enough for a name, title and company.
func signatureOf(text string) string {
	if loc := quoteStart.FindStringIndex(text); loc != nil {
		text = text[:loc[0]]
	}
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, ">") {
			continue
		}
		lines = append(lines, l)
	}
	if len(lines) > 8 {
		lines = lines[len(lines)-8:]
	}
	s := strings.Join(lines, "\n")
	if len(s) > 500 {
		s = s[len(s)-500:]
	}
	return s
}
