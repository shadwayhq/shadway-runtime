package mailout

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/providers/email"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// maxFileBytes bounds one attached file, the most a mailbox takes in one
// message.
const maxFileBytes = 25 << 20

// ArtifactOpener reads a stored file of a job.
type ArtifactOpener interface {
	Get(ctx context.Context, scope artifact.Scope, id string) (artifact.Artifact, error)
	Open(ctx context.Context, scope artifact.Scope, id string) (io.ReadCloser, artifact.Artifact, error)
}

// JobFiles opens the files an email attaches: the job's own stored files,
// named by artifact id, and only that job's. The artifact store is built
// after the providers, so it is set once it exists.
type JobFiles struct {
	store *storage.Store

	mu        sync.RWMutex
	artifacts ArtifactOpener
}

var _ mailbox.FileSource = (*JobFiles)(nil)

// NewJobFiles builds the file source; SetArtifacts completes it.
func NewJobFiles(store *storage.Store) *JobFiles { return &JobFiles{store: store} }

// SetArtifacts names the store files are read from. Nil leaves attachments
// unavailable, as on a deployment with no object store.
func (f *JobFiles) SetArtifacts(a ArtifactOpener) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.artifacts = a
}

func (f *JobFiles) opener() ArtifactOpener {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.artifacts
}

// Open reads one file of the task the send's key names.
func (f *JobFiles) Open(ctx context.Context, key, ref string) (mailbox.OutgoingFile, error) {
	scope, err := f.scope(ctx, key)
	if err != nil {
		return mailbox.OutgoingFile{}, err
	}
	a := f.opener()
	if a == nil {
		return mailbox.OutgoingFile{}, errors.New("this deployment stores no files")
	}
	rc, art, err := a.Open(ctx, scope, ref)
	if err != nil {
		return mailbox.OutgoingFile{}, fmt.Errorf("open %s: %w", ref, err)
	}
	defer rc.Close()
	body, err := io.ReadAll(io.LimitReader(rc, maxFileBytes+1))
	if err != nil {
		return mailbox.OutgoingFile{}, fmt.Errorf("read %s: %w", ref, err)
	}
	if len(body) > maxFileBytes {
		return mailbox.OutgoingFile{}, fmt.Errorf("%s is over 25 MB", ref)
	}
	return mailbox.OutgoingFile{Name: nameOf(art), MediaType: art.MediaType, Content: body}, nil
}

// describe names the files an email attaches for its record, without reading
// them. A file it can't read is left out: the send itself refuses it.
func (f *JobFiles) describe(ctx context.Context, key string, refs []string) []storage.EmailAttachment {
	a := f.opener()
	if a == nil || len(refs) == 0 {
		return nil
	}
	scope, err := f.scope(ctx, key)
	if err != nil {
		return nil
	}
	out := make([]storage.EmailAttachment, 0, len(refs))
	for _, ref := range refs {
		art, err := a.Get(ctx, scope, ref)
		if err != nil {
			continue
		}
		out = append(out, storage.EmailAttachment{Name: nameOf(art), MediaType: art.MediaType, SizeBytes: art.SizeBytes})
	}
	return out
}

func (f *JobFiles) scope(ctx context.Context, key string) (artifact.Scope, error) {
	taskID := recipebind.TaskIDFromKey(key)
	if taskID == "" {
		return artifact.Scope{}, errors.New("attachments need a job's send")
	}
	tm, err := f.store.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return artifact.Scope{}, err
	}
	return artifact.Scope{OrgID: tm.OrgID, Mode: tm.Mode, MandateID: tm.MandateID}, nil
}

func nameOf(a artifact.Artifact) string {
	if a.Filename != "" {
		return a.Filename
	}
	return a.ID
}

// ForEmail is the same file source in the shape Shadway-address sends take.
func (f *JobFiles) ForEmail() email.FileSource { return emailFiles{f} }

type emailFiles struct{ f *JobFiles }

func (e emailFiles) Open(ctx context.Context, key, ref string) (email.File, error) {
	file, err := e.f.Open(ctx, key, ref)
	if err != nil {
		return email.File{}, err
	}
	return email.File{Name: file.Name, MediaType: file.MediaType, Content: file.Content}, nil
}
