package phone

import (
	"context"
	"strings"
	"sync"
	"time"
)

// voicesTTL bounds how long the vendor's voice list is reused. It changes
// rarely and is read only by settings pages.
const voicesTTL = time.Hour

// Voice is one voice a call can use, with a sample to hear it by.
type Voice struct {
	ID         string
	Name       string
	Gender     string
	Accent     string
	PreviewURL string
}

// voiceCache holds the vendor's voice list between reads.
type voiceCache struct {
	mu     sync.Mutex
	voices []Voice
	at     time.Time
}

// Voices lists the voices calls can use, cached for an hour.
func (p *Provider) Voices(ctx context.Context) ([]Voice, error) {
	p.voices.mu.Lock()
	defer p.voices.mu.Unlock()
	if p.voices.voices != nil && p.clock.Now().Sub(p.voices.at) < voicesTTL {
		return p.voices.voices, nil
	}
	raw, err := p.client.ListVoices(ctx)
	if err != nil {
		return nil, err
	}
	voices := make([]Voice, 0, len(raw))
	for _, v := range raw {
		voices = append(voices, Voice{
			ID: v.VoiceID, Name: v.VoiceName, Gender: strings.ToLower(v.Gender),
			Accent: v.Accent, PreviewURL: v.PreviewAudioURL,
		})
	}
	p.voices.voices, p.voices.at = voices, p.clock.Now()
	return voices, nil
}
