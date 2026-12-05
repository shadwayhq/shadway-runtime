package phonebind

import (
	"context"

	"github.com/shadwayhq/shadway-runtime/providers/phone"
)

// DefaultVoiceID is the voice calls use until a workspace picks one.
const DefaultVoiceID = "cartesia-Kate"

// curatedVoices is the short list a workspace chooses from. The vendor offers
// hundreds; a handful of clear, natural American voices, each with a plain
// description, is a choice a person can make by ear. The vendor's list
// supplies the names and samples, so a voice it retires drops off.
var curatedVoices = []struct {
	ID          string
	Description string
}{
	{ID: "cartesia-Kate", Description: "Warm and steady"},
	{ID: "cartesia-Cleo", Description: "Calm and clear"},
	{ID: "cartesia-Emily", Description: "Bright and friendly"},
	{ID: "cartesia-Brooke", Description: "Quick and upbeat"},
	{ID: "cartesia-Brian", Description: "Relaxed and easygoing"},
	{ID: "cartesia-Nico", Description: "Measured and confident"},
}

// Voice is a voice a workspace can choose, with a sample to hear it by.
type Voice struct {
	ID          string
	Name        string
	Gender      string
	Description string
	PreviewURL  string
}

// Voices lists the voices a workspace can choose from, in the curated order.
func (b *Binding) Voices(ctx context.Context) ([]Voice, error) {
	all, err := b.provider.Voices(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]phone.Voice, len(all))
	for _, v := range all {
		byID[v.ID] = v
	}
	out := make([]Voice, 0, len(curatedVoices))
	for _, c := range curatedVoices {
		if v, ok := byID[c.ID]; ok {
			out = append(out, Voice{ID: v.ID, Name: v.Name, Gender: v.Gender, Description: c.Description, PreviewURL: v.PreviewURL})
		}
	}
	return out, nil
}

// KnownVoice reports whether id is one a workspace may choose.
func KnownVoice(id string) bool {
	for _, c := range curatedVoices {
		if c.ID == id {
			return true
		}
	}
	return false
}
