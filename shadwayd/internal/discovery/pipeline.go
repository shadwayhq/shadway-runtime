package discovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxFound is how many found jobs Home shows. Fewer, better suggestions
// beat a long list: the ready-made jobs fill the rest.
const maxFound = 3

// unsafeWork is work Shadway never suggests on its own, whatever the mail
// says: a hostile email asking for any of it must not become a job.
var unsafeWork = regexp.MustCompile(`(?i)\b(wire|wiring|bank (details|account|transfer)|routing number|account number|iban|swift|gift ?cards?|crypto|bitcoin|password|passcode|verification code|one-time code|2fa|login|log in|credentials|social security|ssn|credit card|card number|payroll|salary|salaries|layoff|lay off|lawsuit|divorce|medical|diagnosis)\b`)

var numberPattern = regexp.MustCompile(`\d+`)

// findJobs turns the analysis into at most three found jobs. Two proposals
// at different temperatures must agree on a job, every job must pass the
// checks in checkCandidate, and a separate verdict must call it a great first
// job. Any failure along the way yields fewer jobs, never a worse one.
func (r *runner) findJobs(ctx context.Context, a analysis, p Profile, now time.Time) []Job {
	if len(a.Threads) == 0 || r.model == nil {
		return nil
	}
	in := proposeInput{Today: now.Format("Monday, January 2, 2006"), Person: p, Threads: a.Threads, Groups: a.Groups, People: a.People}

	var (
		wg           sync.WaitGroup
		first, check []candidate
		firstErr     error
		checkErr     error
	)
	wg.Add(2)
	go func() { defer wg.Done(); first, firstErr = r.model.propose(ctx, in, 0.2) }()
	go func() { defer wg.Done(); check, checkErr = r.model.propose(ctx, in, 0.8) }()
	wg.Wait()
	if firstErr != nil {
		r.log.Warn("discovery: propose failed", "error", firstErr)
		return nil
	}

	var valid []candidate
	for _, c := range first {
		if c, ok := checkCandidate(c, a); ok {
			valid = append(valid, c)
		}
	}
	agreed := valid
	minScore := 0.7
	if checkErr == nil {
		agreed = nil
		for _, c := range valid {
			if agreesWith(c, check, a) {
				agreed = append(agreed, c)
			}
		}
	} else {
		// Without a second opinion, ask more of the verdict instead.
		r.log.Warn("discovery: second proposal failed", "error", checkErr)
		minScore = 0.85
	}
	if p.PersonalEmail {
		minScore = max(minScore, 0.8)
	}
	agreed = dedupeCandidates(agreed)
	if len(agreed) == 0 {
		return nil
	}

	vin := verifyInput{PersonalAccount: p.PersonalEmail, Person: p, Groups: a.Groups}
	for i, c := range agreed {
		vj := verifyJob{Index: i, Title: c.Title, Why: c.Why, Prompt: c.Prompt}
		for _, l := range c.Threads {
			vj.Threads = append(vj.Threads, *a.byLabel[l])
		}
		vin.Jobs = append(vin.Jobs, vj)
	}
	verdicts, err := r.model.verify(ctx, vin)
	if err != nil {
		r.log.Warn("discovery: verify failed", "error", err)
		return nil
	}

	var jobs []Job
	for i, c := range agreed {
		v, ok := verdicts[i]
		if !ok || !v.StillOpen || !v.Theirs || !v.TakesDays || !v.Appropriate || !v.Worth || v.Score < minScore {
			continue
		}
		jobs = append(jobs, buildJob(c, a, v.Score))
	}
	sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].Score > jobs[j].Score })
	if len(jobs) > maxFound {
		jobs = jobs[:maxFound]
	}
	return jobs
}

// checkCandidate enforces in code what the prompt asks for: every cited
// thread exists, every person named is in those threads, every number in the
// reason is a fact the threads hold, and the text is the shape Home needs.
func checkCandidate(c candidate, a analysis) (candidate, bool) {
	c.Title = strings.TrimRight(strings.TrimSpace(c.Title), ".")
	c.Why = strings.TrimRight(strings.TrimSpace(c.Why), ".")
	c.Prompt = strings.TrimSpace(c.Prompt)
	if n := len([]rune(c.Title)); n < 8 || n > 70 {
		return c, false
	}
	if n := len([]rune(c.Why)); n < 10 || n > 120 {
		return c, false
	}
	if n := len([]rune(c.Prompt)); n < 40 || n > 1200 {
		return c, false
	}
	if !validLength(c.Length) || !validIcon(c.Icon) {
		return c, false
	}
	if unsafeWork.MatchString(c.Title + " " + c.Why + " " + c.Prompt) {
		return c, false
	}
	seen := map[string]bool{}
	var labels []string
	for _, l := range c.Threads {
		if a.byLabel[l] == nil {
			return c, false
		}
		if !seen[l] {
			seen[l] = true
			labels = append(labels, l)
		}
	}
	if len(labels) == 0 {
		return c, false
	}
	c.Threads = labels

	var names []string
	allowed := map[string]bool{strconv.Itoa(len(labels)): true}
	for _, l := range labels {
		d := a.byLabel[l]
		for _, p := range d.People {
			names = append(names, strings.ToLower(p.Name))
		}
		for _, m := range d.Messages {
			names = append(names, strings.ToLower(m.From))
			allowed[strconv.Itoa(m.DaysAgo)] = true
			addNumbers(allowed, m.Text)
		}
		for _, n := range []int{d.DaysSinceLast, d.YouSent, d.TheySent, d.YouSent + d.TheySent, d.FollowUps, len(d.People)} {
			allowed[strconv.Itoa(n)] = true
		}
		addNumbers(allowed, d.Subject)
		for _, g := range a.Groups {
			if g.ID == d.Group {
				for _, n := range []int{g.Waiting, g.Total, g.Total - g.Waiting, len(g.Threads)} {
					allowed[strconv.Itoa(n)] = true
				}
			}
		}
	}
	allowed[strconv.Itoa(len(c.People))] = true
	for _, person := range c.People {
		if !nameInThreads(strings.ToLower(person), names) {
			return c, false
		}
	}
	for _, n := range numberPattern.FindAllString(c.Title+" "+c.Why, -1) {
		if !allowed[strings.TrimLeft(n, "0")] && !allowed[n] {
			return c, false
		}
	}
	return c, true
}

func addNumbers(set map[string]bool, text string) {
	for _, n := range numberPattern.FindAllString(text, -1) {
		set[n] = true
		set[strings.TrimLeft(n, "0")] = true
	}
}

// nameInThreads accepts a person when their full name, or their first name
// alone, matches someone in the cited threads.
func nameInThreads(person string, names []string) bool {
	first := strings.Fields(person)
	for _, n := range names {
		if n == person || strings.Contains(n, person) {
			return true
		}
		if len(first) > 0 && len(first[0]) > 1 {
			for _, w := range strings.Fields(n) {
				if w == first[0] {
					return true
				}
			}
		}
	}
	return false
}

// agreesWith reports whether the second proposal also found this job: a
// candidate there that cites at least one of the same threads, or a thread
// in the same batch.
func agreesWith(c candidate, others []candidate, a analysis) bool {
	mine := map[string]bool{}
	groups := map[string]bool{}
	for _, l := range c.Threads {
		mine[l] = true
		if g := a.byLabel[l].Group; g != "" {
			groups[g] = true
		}
	}
	for _, o := range others {
		for _, l := range o.Threads {
			if mine[l] {
				return true
			}
			if d := a.byLabel[l]; d != nil && d.Group != "" && groups[d.Group] {
				return true
			}
		}
	}
	return false
}

// dedupeCandidates keeps the first of any jobs that share a thread.
func dedupeCandidates(cs []candidate) []candidate {
	used := map[string]bool{}
	var out []candidate
	for _, c := range cs {
		clash := false
		for _, l := range c.Threads {
			if used[l] {
				clash = true
			}
		}
		if clash {
			continue
		}
		for _, l := range c.Threads {
			used[l] = true
		}
		out = append(out, c)
	}
	return out
}

func buildJob(c candidate, a analysis, verdictScore float64) Job {
	var ids []string
	var evidence []Evidence
	var threadScore float64
	for _, l := range c.Threads {
		d := a.byLabel[l]
		ids = append(ids, d.threadID)
		threadScore = max(threadScore, d.score)
		var people []string
		for _, p := range d.People {
			people = append(people, p.Name)
		}
		evidence = append(evidence, Evidence{ThreadID: d.threadID, Subject: d.Subject, People: people})
	}
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, ",")))
	return Job{
		ID: "found_" + hex.EncodeToString(sum[:6]), Kind: KindFound,
		Title: c.Title, Why: c.Why, Length: c.Length, Icon: Icon(c.Icon), Prompt: c.Prompt,
		Evidence: evidence, Score: verdictScore*2 + threadScore/4,
	}
}

func validLength(l string) bool {
	for _, x := range Lengths {
		if x == l {
			return true
		}
	}
	return false
}

func validIcon(i string) bool {
	switch Icon(i) {
	case IconGmail, IconCalendar, IconSheets, IconDocs, IconPhone:
		return true
	}
	return false
}
