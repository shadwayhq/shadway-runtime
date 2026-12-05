package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ErrPhoneSettingsInvalid is a settings change the runtime cannot honor; the
// wrapped message says what to fix.
var ErrPhoneSettingsInvalid = errors.New("service: invalid phone settings")

// PhoneVoice is a voice a workspace can choose.
type PhoneVoice struct {
	ID          string
	Name        string
	Gender      string
	Description string
	PreviewURL  string
}

// VoiceCatalog lists the voices a workspace can choose and says whether an id
// is one of them. Nil when the deployment has no phone provider.
type VoiceCatalog interface {
	Voices(ctx context.Context) ([]PhoneVoice, error)
	Known(id string) bool
	Default() string
}

// PhoneSettings is the use-case layer behind /v1/phone_settings: how every
// call in a workspace works.
type PhoneSettings struct {
	store  *storage.Store
	voices VoiceCatalog
}

// NewPhoneSettings builds the service. voices may be nil.
func NewPhoneSettings(store *storage.Store, voices VoiceCatalog) *PhoneSettings {
	return &PhoneSettings{store: store, voices: voices}
}

// PhoneSettingsView is the settings with the voice resolved and the choices a
// page offers.
type PhoneSettingsView struct {
	Settings storage.PhoneSettings
	Voices   []PhoneVoice
}

// Get reads a workspace's call settings and the voices it can choose. A voice
// list the vendor cannot serve right now leaves the choices empty rather than
// failing the page.
func (s *PhoneSettings) Get(ctx context.Context, orgID, mode string) (PhoneSettingsView, error) {
	settings, err := s.store.GetPhoneSettings(ctx, orgID, mode)
	if err != nil {
		return PhoneSettingsView{}, err
	}
	view := PhoneSettingsView{Settings: settings}
	if s.voices != nil {
		if view.Settings.VoiceID == "" {
			view.Settings.VoiceID = s.voices.Default()
		}
		if voices, err := s.voices.Voices(ctx); err == nil {
			view.Voices = voices
		}
	}
	return view, nil
}

// PhoneSettingsChange is a partial update; nil fields keep their value.
type PhoneSettingsChange struct {
	RecordCalls   *bool
	HoursStart    *int
	HoursEnd      *int
	Weekdays      *int
	VoiceID       *string
	RetentionDays *int
}

// Update applies a change after checking it can be honored.
func (s *PhoneSettings) Update(ctx context.Context, orgID, mode, actorID string, c PhoneSettingsChange) (PhoneSettingsView, error) {
	cur, err := s.store.GetPhoneSettings(ctx, orgID, mode)
	if err != nil {
		return PhoneSettingsView{}, err
	}
	next := cur
	if c.RecordCalls != nil {
		next.RecordCalls = *c.RecordCalls
	}
	if c.HoursStart != nil {
		next.HoursStart = *c.HoursStart
	}
	if c.HoursEnd != nil {
		next.HoursEnd = *c.HoursEnd
	}
	if c.Weekdays != nil {
		next.Weekdays = *c.Weekdays
	}
	if c.RetentionDays != nil {
		next.RetentionDays = *c.RetentionDays
	}
	if c.VoiceID != nil {
		next.VoiceID = *c.VoiceID
	}
	if err := s.check(next, c.VoiceID != nil); err != nil {
		return PhoneSettingsView{}, err
	}
	if _, err := s.store.PutPhoneSettings(ctx, orgID, mode, actorID, next); err != nil {
		return PhoneSettingsView{}, err
	}
	return s.Get(ctx, orgID, mode)
}

func (s *PhoneSettings) check(p storage.PhoneSettings, voiceChanged bool) error {
	switch {
	case p.HoursStart < 0 || p.HoursStart > 1439 || p.HoursEnd < 1 || p.HoursEnd > 1440:
		return fmt.Errorf("%w: calling hours must fall within one day", ErrPhoneSettingsInvalid)
	case p.HoursEnd <= p.HoursStart:
		return fmt.Errorf("%w: calling hours must end after they start", ErrPhoneSettingsInvalid)
	case p.Weekdays < 1 || p.Weekdays > 127:
		return fmt.Errorf("%w: pick at least one day for calls", ErrPhoneSettingsInvalid)
	case p.RetentionDays != 30 && p.RetentionDays != 90 && p.RetentionDays != 365:
		return fmt.Errorf("%w: keep recordings for 30, 90 or 365 days", ErrPhoneSettingsInvalid)
	case voiceChanged && p.VoiceID != "" && (s.voices == nil || !s.voices.Known(p.VoiceID)):
		return fmt.Errorf("%w: that voice isn't available", ErrPhoneSettingsInvalid)
	}
	return nil
}
